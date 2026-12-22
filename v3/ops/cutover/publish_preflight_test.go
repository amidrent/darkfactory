package cutover

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"df3/internal/release"
)

type publishFixture struct {
	home, scripts, input, fleet, review, replay string
}

func pubHash(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func (f publishFixture) bindings(id string) string {
	return filepath.Join(f.home, ".config/df/release-bindings", id)
}

func (f publishFixture) command(t *testing.T, code, command string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), command, args...)
	cmd.Dir = f.scripts
	cmd.Env = []string{"HOME=" + f.home, "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture"}
	out, err := cmd.CombinedOutput()
	if code == "" && err != nil || code != "" && (err == nil || strings.TrimSpace(string(out)) != "PUBLISH_PREFLIGHT: "+code) {
		t.Fatalf("%s: expected code %q, got %v: %s", command, code, err, out)
	}
	return out
}

func (f publishFixture) check(t *testing.T, code string) {
	t.Helper()
	out := f.command(t, code, "./publish-preflight.sh", "--offline", f.home, "--review-sha256", pubHash(readFile(t, f.review)))
	if code == "" {
		want := "generation=native projects=10 eligible=8 locked=2 proofs=2"
		if readObject(t, f.review)["generation"] == "rollback" {
			want = "generation=rollback projects=10 eligible=0 locked=2 proofs=2"
		}
		if string(out) != "publish_preflight=ok mode=offline "+want+"\n" {
			t.Fatalf("wrong receipt: %s", out)
		}
	}
}

func (f publishFixture) stage(t *testing.T, mode string) {
	t.Helper()
	raw := f.command(t, "", "./publish-preflight.sh", "--render", mode)
	must(t, os.WriteFile(f.input, raw, 0600))
	sites := map[string]string{}
	for _, entry := range readObject(t, f.input)["projects"].([]any) {
		p := entry.(map[string]any)
		if p["publish"] == true {
			id := p["project"].(string)
			sites[id] = pubHash(readFile(t, filepath.Join(f.bindings(id), "site.json")))
		}
	}
	image := "sha256:" + pubHash([]byte("sandbox"))
	writeJSON(t, f.review, map[string]any{"generation": mode, "input_sha256": pubHash(raw), "image": image,
		"sites": sites, "peers": []string{"peer-a", "peer-b", "peer-c"},
		"prior_proofs": map[string][]string{"P1": {"T1", "agent-catalog", strings.Repeat("a", 40)}}})
	f.command(t, "", "bash", "generate-fleet.sh", "--home", f.home, "--input", f.input, "--validate-only")
	f.command(t, "", "bash", "generate-fleet.sh", "--home", f.home, "--input", f.input, "--image", image, "--output", f.fleet)
}

// Eight real Git baselines, separate installed bytes, ELF adapters and sockets.
// Offline mode must never execute the adapters (they cannot return evidence).
func (f publishFixture) install(t *testing.T, p map[string]any, machine string) map[string]any {
	t.Helper()
	id, branch, action := p["project"].(string), p["branch"].(string), p["smoke_cmd"].(string)
	dir, repo := f.bindings(id), filepath.Join(f.home, p["repo_rel"].(string))
	must(t, os.MkdirAll(dir, 0700))
	f.command(t, "", "git", "init", "-q", "-b", branch, repo)
	f.command(t, "", "git", "-C", repo, "commit", "--allow-empty", "-qm", "baseline")
	base := strings.TrimSpace(string(f.command(t, "", "git", "-C", repo, "rev-parse", "HEAD")))
	candidate := strings.Repeat("e", 40)
	write := func(path string, raw []byte, mode os.FileMode) string {
		t.Helper()
		must(t, os.WriteFile(path, raw, mode))
		return pubHash(raw)
	}
	pins := func(names ...string) map[string]string {
		result := map[string]string{}
		for _, name := range names {
			result[name] = write(filepath.Join(dir, name), readFile(t, "/usr/bin/true"), 0700)
		}
		return result
	}
	socket := "activate.sock"
	if id == "darkfactory" {
		socket = "supervisor.sock"
	}
	listener, err := net.Listen("unix", filepath.Join(dir, socket))
	must(t, err)
	t.Cleanup(func() { listener.Close() })
	must(t, os.Chmod(filepath.Join(dir, socket), 0600))
	probe := map[string]string{}
	switch id {
	case "lh-interview-coach":
		probe["listener"] = pubHash([]byte("listener"))
	case "music-restoration":
		probe["reference"] = write(filepath.Join(dir, "reference.pcm"), make([]byte, 32000), 0600)
		fallthrough
	case "autoresearcher":
		probe["baseline"], probe["candidate"] = pubHash([]byte(base)), pubHash([]byte(candidate))
	}
	visibility := "public"
	if id == "armwrestling-world-model" {
		visibility = "private"
	}
	remote := "https://github.com/example/" + id + ".git"
	revision, primary := filepath.Join(f.home, id+".rev"), filepath.Join(f.home, id+".product")
	installed := map[string]string{revision: write(revision, []byte(base+"\n"), 0600), primary: write(primary, []byte(id), 0600)}
	binding, site := filepath.Join(dir, "binding.json"), filepath.Join(dir, "site.json")
	writeJSON(t, binding, map[string]any{"id": p["release_binding"], "project": id, "repo": repo, "owner": "example",
		"branch": branch, "machine": machine, "terminalmachine": "isolated", "remote": remote, "visibility": visibility,
		"lastverified": base, "sha256": pins("ci", "deploy", "smoke", "rollback", "askpass"), "artifacts": installed})
	bindingHash := pubHash(readFile(t, binding))
	writeJSON(t, site, map[string]any{"binding_sha256": bindingHash, "task": "T2", "attempt": "A1", "candidate": candidate,
		"l1_sha256": pubHash([]byte("checks")), "revision": revision, "primary": primary, "activation_key": pubHash([]byte("public")),
		"tools": pins("observe", "checks", action), "probe": probe, "artifacts": map[string]string{
			revision: pubHash([]byte(candidate + "\n")), primary: pubHash([]byte("new " + id))}})
	raw := readFile(t, site)
	_, err = release.ParseTarget(id, raw, candidate, bindingHash, installed)
	must(t, err)
	return map[string]any{"nonce": pubHash(raw), "full_name": "example/" + id, "clone_url": remote,
		"visibility": visibility, "private": visibility == "private", "redirects": 0, "ref": "refs/heads/" + branch, "sha": base}
}

func newPublishFixture(t *testing.T) publishFixture {
	t.Helper()
	// A short root keeps even the longest project's Unix socket under sun_path.
	home, err := os.MkdirTemp("", "publish-")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(home) })
	cfg := filepath.Join(home, ".config/df3")
	must(t, os.MkdirAll(cfg, 0700))
	f := publishFixture{home, filepath.Join(home, "scripts"), filepath.Join(cfg, "fleet-prod.json"),
		filepath.Join(cfg, "fleet-prod.yaml"), filepath.Join(cfg, "publish-review.json"), filepath.Join(cfg, "publish-offline.json")}
	must(t, os.Mkdir(f.scripts, 0700))
	for _, name := range []string{"publish-preflight.sh", "generate-fleet.sh", "fleet-prod.json"} {
		must(t, os.WriteFile(filepath.Join(f.scripts, name), readFile(t, name), 0700))
	}
	must(t, os.WriteFile(f.input, f.command(t, "", "./publish-preflight.sh", "--render", "native"), 0600))
	input := readObject(t, f.input)
	observe := map[string]any{}
	var projects []map[string]any
	for _, item := range input["projects"].([]any) {
		p := item.(map[string]any)
		projects = append(projects, map[string]any{"id": p["project"], "publish": false})
		if p["publish"] == true {
			observe[p["project"].(string)] = f.install(t, p, input["machine"].(string))
		}
	}
	units := map[string]string{}
	for _, host := range []string{"local", "peer-a", "peer-b", "peer-c"} {
		var rows []string
		for _, prefix := range []string{"df-hub-github-promote", "df-armwrestling-promote"} {
			for _, suffix := range []string{"service", "timer", "socket", "path"} {
				rows = append(rows, "Id="+prefix+"."+suffix+"\nLoadState=masked\nActiveState=inactive\nSubState=dead\nUnitFileState=masked\nTriggeredBy=")
			}
		}
		for _, name := range []string{"df-daemon.service", "df3-daemon.service"} {
			if host != "local" || name != "df3-daemon.service" {
				rows = append(rows, "Id="+name+"\nLoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=\nTriggeredBy=")
			}
		}
		units[host] = strings.Join(rows, "\n\n")
	}
	quota := map[string]int{}
	for _, item := range input["seats"].([]any) {
		s := item.(map[string]any)
		if s["enabled"] != false {
			quota[s["provider"].(string)+"/"+s["model"].(string)] = 80
		}
	}
	head, sha := pubHash([]byte("head")), strings.Repeat("a", 40)
	writeJSON(t, f.replay, map[string]any{"units": units, "observations": observe,
		"verify": map[string]any{"ok": true, "seq": 3, "head_sha256": head, "state_sha256": pubHash([]byte("state")), "proofs": 2, "green_proofs": 2},
		"status": map[string]any{"seq": 3, "head": head, "projects": projects, "quota": quota,
			"tasks": []map[string]string{{"id": "T1", "project": "agent-catalog", "sha": sha}, {"id": "T2", "project": "optimization", "sha": sha}},
			"proofs": []map[string]any{{"id": "P1", "task": "T1", "sha": sha, "accepted": true, "l2": "L2"},
				{"id": "P2", "task": "T2", "sha": sha, "accepted": true, "l2": ""}}}})
	f.stage(t, "native")
	return f
}

func pubEdit(t *testing.T, path string, edit func(map[string]any)) {
	t.Helper()
	original := readFile(t, path)
	t.Cleanup(func() { must(t, os.WriteFile(path, original, 0600)) })
	obj := readObject(t, path)
	edit(obj)
	writeJSON(t, path, obj)
}

func TestPublishPreflight(t *testing.T) {
	f := newPublishFixture(t)
	original := readFile(t, f.fleet)
	f.check(t, "")
	f.command(t, "REVIEW_PIN", "./publish-preflight.sh", "--offline", f.home, "--review-sha256", pubHash([]byte("other review")))
	f.command(t, "ARGUMENTS", "./publish-preflight.sh", "--offline", f.home)
	t.Run("missing freeze evidence", func(t *testing.T) {
		pubEdit(t, f.replay, func(m map[string]any) {
			units := m["units"].(map[string]any)
			_, units["peer-a"], _ = strings.Cut(units["peer-a"].(string), "\n\n")
		})
		f.check(t, "MISSING_UNIT")
	})
	t.Run("missing prior cohort", func(t *testing.T) {
		pubEdit(t, f.review, func(m map[string]any) { m["prior_proofs"] = map[string]any{} })
		f.check(t, "BOOK_PARITY")
	})
	for _, tc := range []struct {
		name, code string
		edit       func(map[string]any)
	}{
		{"missing project", "JSON_PARITY", func(m map[string]any) { m["projects"] = m["projects"].([]any)[:9] }},
		{"unlisted", "JSON_PARITY", func(m map[string]any) { m["projects"].([]any)[0].(map[string]any)["project"] = "unlisted" }},
		{"local merge", "JSON_PARITY", func(m map[string]any) { m["projects"].([]any)[0].(map[string]any)["local_merge"] = true }},
		{"unlock", "JSON_PARITY", func(m map[string]any) { m["projects"].([]any)[1].(map[string]any)["publish_locked"] = false }},
		{"wrong action", "JSON_PARITY", func(m map[string]any) { m["projects"].([]any)[0].(map[string]any)["smoke_cmd"] = "coach-read" }},
		{"wrong type", "JSON_PARITY", func(m map[string]any) { m["projects"].([]any)[0].(map[string]any)["publish"] = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pubEdit(t, f.input, tc.edit)
			pubEdit(t, f.review, func(m map[string]any) { m["input_sha256"] = pubHash(readFile(t, f.input)) })
			f.check(t, tc.code)
		})
	}
	t.Run("handwritten YAML", func(t *testing.T) {
		must(t, os.WriteFile(f.fleet, []byte(strings.Replace(string(original), "local_merge: false", "local_merge: true", 1)), 0600))
		t.Cleanup(func() { must(t, os.WriteFile(f.fleet, original, 0600)) })
		f.check(t, "YAML_PARITY")
	})
	for _, tc := range []struct {
		name, code string
		edit       func(map[string]any)
	}{
		{"lost Green", "PROOF_DRIFT", func(m map[string]any) { m["proofs"].([]any)[0].(map[string]any)["accepted"] = false }},
		{"L2Skipped on publisher", "L2_SKIPPED", func(m map[string]any) { m["proofs"].([]any)[0].(map[string]any)["l2"] = "" }},
		{"substituted proof", "PRIOR_PROOFS", func(m map[string]any) { m["proofs"].([]any)[0].(map[string]any)["id"] = "P3" }},
		{"stale verify", "BOOK_PARITY", func(m map[string]any) { m["seq"] = 4 }},
		{"no third family quota", "ARBITER_FAMILIES", func(m map[string]any) { m["quota"].(map[string]any)["agy/claude-opus-5.5"] = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pubEdit(t, f.replay, func(m map[string]any) { tc.edit(m["status"].(map[string]any)) })
			f.check(t, tc.code)
		})
	}
	for _, host := range []string{"local", "peer-a", "peer-b", "peer-c"} {
		t.Run("promoter "+host, func(t *testing.T) {
			pubEdit(t, f.replay, func(m map[string]any) {
				units := m["units"].(map[string]any)
				from, to := "ActiveState=inactive", "ActiveState=active"
				switch host {
				case "peer-a":
					from, to = "UnitFileState=masked", "UnitFileState=enabled"
				case "peer-b":
					from, to = "TriggeredBy=", "TriggeredBy=another.timer"
				case "peer-c":
					from, to = "df-armwrestling-promote.timer\nLoadState=masked\nActiveState=inactive", "df-armwrestling-promote.timer\nLoadState=masked\nActiveState=active"
				}
				units[host] = strings.Replace(units[host].(string), from, to, 1)
			})
			f.check(t, "PUBLISHER_FENCE")
		})
	}
	f.check(t, "")
	if !slices.Equal(original, readFile(t, f.fleet)) {
		t.Fatal("preflight mutated active YAML")
	}
}

func TestPublishPreflightPrivateFiles(t *testing.T) {
	f := newPublishFixture(t)
	dir := f.bindings("agent-catalog")
	binding, site := filepath.Join(dir, "binding.json"), filepath.Join(dir, "site.json")
	for _, path := range []string{f.input, f.fleet, f.review, binding, site} {
		for _, fault := range []string{"missing", "symlink", "permissions"} {
			t.Run(filepath.Base(path)+"/"+fault, func(t *testing.T) {
				pin := pubHash(readFile(t, f.review))
				code := "UNSAFE_FILE"
				if fault == "permissions" {
					must(t, os.Chmod(path, 0644))
					t.Cleanup(func() { must(t, os.Chmod(path, 0600)) })
				} else {
					must(t, os.Rename(path, path+".old"))
					t.Cleanup(func() { must(t, os.Rename(path+".old", path)) })
					if fault == "symlink" {
						must(t, os.Symlink(path+".old", path))
					} else {
						code = "INVALID_OR_MISSING_PREREQUISITE"
					}
				}
				if path == binding {
					code = "GENERATOR"
				}
				f.command(t, code, "./publish-preflight.sh", "--offline", f.home, "--review-sha256", pin)
			})
		}
	}
	for _, tc := range []struct {
		name, code string
		edit       func(map[string]any)
	}{
		{"twelfth key", "SITE_SCHEMA", func(m map[string]any) { m["extra"] = 1 }},
		{"missing key", "SITE_SCHEMA", func(m map[string]any) { delete(m, "task") }},
		{"binding mismatch", "SITE_SCHEMA", func(m map[string]any) { m["binding_sha256"] = pubHash(nil) }},
		{"zero digest", "SITE_SCHEMA", func(m map[string]any) { m["activation_key"] = strings.Repeat("0", 64) }},
		{"aliased primary", "REVISION", func(m map[string]any) { m["primary"] = m["revision"] }},
		{"candidate rev", "REVISION", func(m map[string]any) { m["candidate"] = strings.Repeat("f", 40) }},
		{"missing artifact", "REVISION", func(m map[string]any) { delete(m["artifacts"].(map[string]any), m["primary"].(string)) }},
		{"bad artifact pin", "TARGET", func(m map[string]any) { m["artifacts"].(map[string]any)[m["primary"].(string)] = "invalid" }},
		{"wrong probe", "PROBE", func(m map[string]any) { m["probe"] = map[string]string{"other": pubHash(nil)} }},
		{"adapter drift", "ARTIFACT_DIGEST", func(m map[string]any) { m["tools"].(map[string]any)["checks"] = pubHash(nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pubEdit(t, site, tc.edit)
			pubEdit(t, f.review, func(m map[string]any) { m["sites"].(map[string]any)["agent-catalog"] = pubHash(readFile(t, site)) })
			f.check(t, tc.code)
		})
	}
	t.Run("duplicate site key", func(t *testing.T) {
		original := readFile(t, site)
		must(t, os.WriteFile(site, append([]byte(`{"task":"T2",`), original[1:]...), 0600))
		t.Cleanup(func() { must(t, os.WriteFile(site, original, 0600)) })
		pubEdit(t, f.review, func(m map[string]any) { m["sites"].(map[string]any)["agent-catalog"] = pubHash(readFile(t, site)) })
		f.check(t, "DUPLICATE_KEY")
	})
	t.Run("unreviewed site bytes", func(t *testing.T) {
		pubEdit(t, site, func(m map[string]any) { m["attempt"] = "A2" })
		f.check(t, "SITE_PIN")
	})
	t.Run("binding schema", func(t *testing.T) {
		pubEdit(t, binding, func(m map[string]any) { m["remote"] = "other" })
		f.check(t, "GENERATOR")
	})
	t.Run("private visibility", func(t *testing.T) {
		pubEdit(t, f.replay, func(m map[string]any) {
			m["observations"].(map[string]any)["armwrestling-world-model"].(map[string]any)["private"] = false
		})
		f.check(t, "REMOTE_BASELINE")
	})
	t.Run("wrong remote head", func(t *testing.T) {
		pubEdit(t, f.replay, func(m map[string]any) {
			m["observations"].(map[string]any)["agent-catalog"].(map[string]any)["sha"] = strings.Repeat("e", 40)
		})
		f.check(t, "REMOTE_BASELINE")
	})
	t.Run("dirty checkout", func(t *testing.T) {
		path := filepath.Join(f.home, "projects/agent-catalog/untracked")
		must(t, os.WriteFile(path, nil, 0600))
		t.Cleanup(func() { must(t, os.Remove(path)) })
		f.check(t, "BASELINE")
	})
	must(t, os.WriteFile(filepath.Join(f.home, "agent-catalog.product"), []byte("drift"), 0600))
	f.check(t, "GENERATOR")
}

func TestPublishPreflightEffectiveRolesAndRollback(t *testing.T) {
	f := newPublishFixture(t)
	for _, role := range []string{"critic", "spec_critic", "arbiter"} {
		t.Run(role, func(t *testing.T) {
			pubEdit(t, filepath.Join(f.scripts, "fleet-prod.json"), func(cfg map[string]any) {
				roles := cfg["activation"].(map[string]any)["role_providers"].(map[string]any)
				if role == "arbiter" {
					roles[role] = []string{"agy/gemini-4-neon", "agy/gemini-helium"}
					return
				}
				roles[role] = []string{"agy/claude-opus-5.5"}
				for _, seat := range cfg["seats"].([]any) {
					s := seat.(map[string]any)
					if entries, ok := s["roles"].([]any); ok {
						s["roles"] = slices.DeleteFunc(entries, func(v any) bool { return v == role })
					}
				}
			})
			f.stage(t, "native")
			if role == "arbiter" {
				f.check(t, "ARBITER_FAMILIES")
			} else {
				f.check(t, "ROLE_POOL")
			}
		})
	}
	// A broken native installation must not prevent a safe no-push restart.
	must(t, os.Rename(f.bindings("darkfactory"), f.bindings("archived")))
	f.stage(t, "rollback")
	f.check(t, "")
	t.Run("rollback preserves prior proofs", func(t *testing.T) {
		pubEdit(t, f.replay, func(m map[string]any) {
			m["status"].(map[string]any)["proofs"].([]any)[0].(map[string]any)["id"] = "P3"
		})
		f.check(t, "PRIOR_PROOFS")
	})
	yaml := string(readFile(t, f.fleet))
	if strings.Count(yaml, "    publish: false\n") != 10 || strings.Count(yaml, "    local_merge: false\n") != 10 || strings.Contains(yaml, "hooks:") {
		t.Fatal("rollback still carries launch authority")
	}
	pubEdit(t, f.replay, func(m map[string]any) {
		units := m["units"].(map[string]any)
		units["local"] = strings.Replace(units["local"].(string), "inactive", "active", 1)
	})
	f.check(t, "PUBLISHER_FENCE")
}

func TestPublishPreflightUnit(t *testing.T) {
	st, err := os.Lstat("publish-preflight.sh")
	must(t, err)
	if !st.Mode().IsRegular() || st.Mode().Perm()&0111 != 0111 {
		t.Fatal("preflight must be an executable regular file")
	}
	unit := string(readFile(t, "systemd/df3-daemon.service"))
	for _, bad := range []string{"CapabilityBoundingSet=", "PrivateDevices=", "ProtectKernel", "systemctl "} {
		if strings.Contains(unit, bad) {
			t.Fatalf("unexpected privileged operation %s", bad)
		}
	}
	for _, required := range []string{"UMask=0077", "NoNewPrivileges=true", "--review-sha256 ${DF_PUBLISH_REVIEW_SHA256}", "ExecStart=/usr/bin/flock --nonblock --no-fork"} {
		if !strings.Contains(unit, required) {
			t.Fatalf("missing %s", required)
		}
	}
	pre := strings.LastIndex(unit, "ExecStartPre=")
	start := strings.Index(unit, "\nExecStart=")
	if pre < 0 || start <= pre || !strings.Contains(unit[pre:start], "publish-preflight.sh --live") || strings.Contains(unit, "--offline") {
		t.Fatal("live preflight must be the last prerequisite of the daemon")
	}
	for _, path := range []string{"--fleet %h/.config/df3/fleet-prod.yaml", "--book %h/.local/state/df3-live/book.db"} {
		if !strings.Contains(unit[pre:start], path) || !strings.Contains(unit[start:], path) {
			t.Fatalf("daemon and preflight disagree on %s", path)
		}
	}
}
