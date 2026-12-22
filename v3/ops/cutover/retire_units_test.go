package cutover

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"df3/internal/book"
	"df3/internal/release"
)

// Only synthetic systemctl/ss transcripts and private files under TempDir.
// No systemd, SSH, network, controller, hook executable or production home.
const (
	retireDecision = "OWNER-035-UDN-20261221-L1-GRAPHITE-FOCUS"
	retireNow      = 1800000000000
	retireAudit    = "df-web-v21-audit.service"
	retirePromoter = "df-hub-github-promote.service"
)

type retireObject = map[string]any

type retireCase struct {
	root                          string
	plan, control, verify, status retireObject
	projects                      map[string]retireObject
	state                         book.State
	stages                        []retireObject
}

func retireHash(s string) string { return pubHash([]byte(s)) }

func retireUnit(host retireObject, name, file, active, extra string) {
	load, sub := "loaded", "dead"
	if file == "masked" {
		load = file
	}
	if active == "active" {
		sub = "running"
	}
	host["files"] = host["files"].(string) + name + " " + file + "\n"
	host["loaded"] = host["loaded"].(string) + name + " " + load + " " + active + " " + sub + "\n"
	row := fmt.Sprintf("Id=%s\nNames=%s\nLoadState=%s\nActiveState=%s\nSubState=%s\nUnitFileState=%s\n"+
		"FragmentPath=/units/%s\nDropInPaths=\nTriggers=\nTriggeredBy=\nNeedDaemonReload=no", name, name, load, active, sub, file, name)
	if extra != "" {
		row += "\n" + extra
	}
	host["show"] = strings.TrimSpace(host["show"].(string) + "\n\n" + row)
}

func retireHost(t *testing.T, root, role string, phase int) retireObject {
	t.Helper()
	h := retireObject{"files": "", "loaded": "", "timers": "", "failed": "", "show": "", "disk": [][]any{},
		"machine": retireHash(role), "manager": retireHash(fmt.Sprint(role, phase == 3)), "listener": "", "cron": "",
		"routes": "{}", "processes": "unrelated --read-only"}
	retireUnit(h, "unrelated.service", "enabled", "active", "")
	if phase >= 2 {
		return h
	}
	backup := func(unit, content string, promoter bool) {
		digest := retireHash(content)
		must(t, os.WriteFile(filepath.Join(root, "backups", digest), []byte(content), 0600))
		h["disk"] = append(h["disk"].([][]any), []any{unit, promoter, !promoter, digest})
	}
	switch role {
	case "hub":
		retireUnit(h, retirePromoter, "masked", "inactive", "")
		retireUnit(h, "df-hub-github-promote.timer", "masked", "inactive", "")
		h["timers"] = "- - - - df-hub-github-promote.timer df-hub-github-promote.service\n"
		h["files"] = h["files"].(string) + "legacy-alias.service alias\n"
		h["show"] = strings.Replace(h["show"].(string), "Names="+retirePromoter, "Names="+retirePromoter+" legacy-alias.service", 1)
		backup(retirePromoter, "/dev/null", true)
	case "worker":
		retireUnit(h, retireAudit, "enabled", "active", "ExecStart=preview --port 7321")
		state, active := "enabled", "active"
		if phase == 1 {
			state, active = "disabled", "inactive"
		}
		retireUnit(h, "compare.path", state, active, "")
		h["show"] = strings.Replace(h["show"].(string), "TriggeredBy=\nNeedDaemonReload=no\nExecStart=preview", "TriggeredBy=compare.path\nNeedDaemonReload=no\nExecStart=preview", 1)
		h["listener"], h["routes"] = "LISTEN *:7321", `{"Web":{"proxy":":7321"}}`
		backup(retireAudit, "[Service]\nExecStart=preview --port 7321\n", false)
	case "peer-1":
		retireUnit(h, "df-armwrestling-promote.service", "masked", "inactive", "") // service only
		backup("df-armwrestling-promote.service", "/dev/null", true)
	case "peer-2":
		retireUnit(h, "df-web-proto-preview.service", "static", "active", "")
		retireUnit(h, "df-web-v21-preview-7321.service", "static", "active", "")
		backup("df-web-proto-preview.service", "[Service]\nEnvironment=PREVIEW=yes\n", false)
	}
	return h
}

func newRetireCase(t *testing.T) *retireCase {
	t.Helper()
	root := t.TempDir()
	must(t, os.Chmod(root, 0700))
	for _, dir := range []string{"control", "sites", "backups", "installed"} {
		must(t, os.Mkdir(filepath.Join(root, dir), 0700))
	}
	c := &retireCase{root: root, projects: map[string]retireObject{}, state: book.State{Proofs: map[string]book.Proof{}, ReleaseSteps: map[string]book.ReleaseStep{}}}
	write := func(name, contents string) string {
		must(t, os.WriteFile(filepath.Join(root, name), []byte(contents), 0600))
		return retireHash(contents)
	}
	var projects, tasks, proofs []retireObject
	observations := map[string]retireObject{}
	registry := readObject(t, "fleet-prod.json")["activation"].(retireObject)["projects"].(retireObject)
	for i, project := range []string{"darkfactory", "agent-catalog", "bsu-cabinet-skill", "lh-interview-coach", "hilbert-agent", "music-restoration", "autoresearcher", "armwrestling-world-model"} {
		config := registry[project].(retireObject)
		action := config["smoke_cmd"].(string)
		id, task, attempt := fmt.Sprintf("P%d", i+1), fmt.Sprintf("T%02d", i+1), fmt.Sprintf("A%d", i+1)
		s, base := retireHash(project)[:40], retireHash(project + " prior")[:40]
		branch, visibility := "main", "public"
		probe := map[string]string{}
		switch project {
		case "music-restoration":
			branch = "master"
			probe["reference"] = retireHash("pcm")
			fallthrough
		case "autoresearcher":
			probe["baseline"], probe["candidate"] = retireHash(base), retireHash(s)
		case "lh-interview-coach":
			probe["listener"] = retireHash("listener")
		case "armwrestling-world-model":
			visibility = "private"
		}
		dir, install := filepath.Join(root, "sites", project), filepath.Join(root, "installed", project)
		must(t, os.Mkdir(dir, 0700))
		must(t, os.Mkdir(install, 0700))
		rev, primary := filepath.Join(install, "revision"), filepath.Join(install, "product")
		baseline := map[string]string{rev: retireHash(base + "\n"), primary: retireHash("previous product")}
		artifacts := map[string]string{rev: write("installed/"+project+"/revision", s+"\n"), primary: write("installed/"+project+"/product", "product "+project)}
		writeJSON(t, dir+"/binding.json", retireObject{"id": config["release_binding"], "project": project, "branch": branch, "visibility": visibility,
			"lastverified": base, "artifacts": baseline, "sha256": retireObject{"smoke": retireHash("hook")}})
		binding := pubHash(readFile(t, dir+"/binding.json"))
		writeJSON(t, dir+"/site.json", retireObject{"binding_sha256": binding, "candidate": s, "task": task, "attempt": attempt, "revision": rev, "primary": primary,
			"artifacts": artifacts, "tools": retireObject{"observe": retireHash("observer"), "checks": retireHash("checker"), action: retireHash(action)},
			"l1_sha256": retireHash("check"), "probe": probe, "activation_key": retireHash("verification")})
		target := readFile(t, dir+"/site.json")
		_, err := release.ParseTarget(project, target, s, binding, baseline)
		must(t, err)
		c.projects[project] = retireObject{"proof": id, "sha": s, "manifest": pubHash(target)}
		observations[project] = retireObject{"action": action, "output": s + "\n"}
		projects = append(projects, retireObject{"id": project, "publish": true})
		tasks = append(tasks, retireObject{"id": task, "project": project, "sha": s, "role": "release", "release": "verified_in_book", "status": "done"})
		proofs = append(proofs, retireObject{"id": id, "task": task, "sha": s, "accepted": true, "published": true, "l2": "B" + id})
		c.state.Proofs[id] = book.Proof{ID: id, Task: task, AttemptID: attempt, SHA: s, Main: base, Base: base, Branch: branch, L2: "B" + id,
			Merge: s, Push: s, CI: s, Deploy: s, Smoke: s, At: retireNow - 100 + int64(i)}
		b := book.ReleaseBinding{Project: project, Task: task, AttemptID: attempt, SHA: s, Role: "release", TargetManifestSHA256: pubHash(target)}
		step := book.ReleaseStep{ID: b.ResultKey(book.ReleaseSmoke), Stage: book.ReleaseSmoke, At: retireNow - 200 + int64(i), ReleaseBinding: b,
			ReleaseEvidence: book.ReleaseEvidence{Outcome: book.ReleaseOK, EvidenceSHA256: retireHash("journal " + project), Observed: book.ReleaseHeads{Local: s, Remote: s, Deployed: s}}}
		c.state.ReleaseSteps[step.ID] = step
	}
	for _, locked := range []string{"optimization", "personal-intel"} {
		projects = append(projects, retireObject{"id": locked, "publish": false})
	}
	head := retireHash("book head")
	c.verify = retireObject{"ok": true, "seq": 200, "format": 1, "head_sha256": head, "proofs": 8, "green_proofs": 8}
	c.status = retireObject{"seq": 200, "at_ms": retireNow - 1, "head": head, "projects": projects, "tasks": tasks, "proofs": proofs}
	nodes := retireObject{}
	for i, phase := range []string{"before", "drained", "retired", "restarted"} {
		hosts := map[string]retireObject{}
		for _, role := range []string{"worker", "hub", "peer-1", "peer-2"} {
			nodes[role] = retireObject{"machine": retireHash(role), "target": "operator@" + role + ".invalid"}
			hosts[role] = retireHost(t, root, role, i)
		}
		smoke := map[string]retireObject{}
		for k, v := range observations {
			smoke[k] = maps.Clone(v)
		}
		c.stages = append(c.stages, retireObject{"name": phase, "at_ms": retireNow + i*1000, "hosts": hosts, "smoke": smoke})
	}
	revision := c.projects["darkfactory"]["sha"]
	pins := retireObject{"host": "gateway.invalid", "ip": "fixture-address"}
	writeJSON(t, root+"/control/plan.json", retireObject{"revision": revision, "binary": retireHash("product darkfactory"),
		"before": retireObject{"hub": retireObject{"pins": pins}}, "control": "observer.invalid"})
	challenge := maps.Clone(pins)
	challenge["control"], challenge["nonce"] = "observer.invalid", retireHash("challenge")[:32]
	writeJSON(t, root+"/control/challenge.json", challenge)
	challenge["dns"], challenge["tcp"] = "nxdomain", "denied"
	writeJSON(t, root+"/control/outside.json", challenge)
	c.control = retireObject{"plan": pubHash(readFile(t, root+"/control/plan.json")), "revision": revision, "observed_at_ms": retireNow - 300,
		"steps": []string{"preflight", "worker", "relay", "mapping", "probe", "phone"}, "phone_evidence": write("control/phone.evidence", "private-phone-sentinel"),
		"outside": pubHash(readFile(t, root+"/control/outside.json"))}
	c.plan = retireObject{"decision": retireDecision, "nodes": nodes, "projects": c.projects, "known_hosts": write("known_hosts", "synthetic pins")}
	return c
}

func (c *retireCase) host(phase int, role string) retireObject {
	return c.stages[phase]["hosts"].(map[string]retireObject)[role]
}

func (c *retireCase) smoke(phase int) map[string]retireObject {
	return c.stages[phase]["smoke"].(map[string]retireObject)
}

func (c *retireCase) stage(t *testing.T) string {
	t.Helper()
	// Match the Book's length-framed projection digest, not a JSON checksum.
	state, err := json.Marshal(retireObject{"state": c.state})
	must(t, err)
	h := sha256.New()
	for _, field := range []any{1, c.status["seq"], c.status["head"], c.status["at_ms"], string(state)} {
		b := []byte(fmt.Sprint(field))
		must(t, binary.Write(h, binary.BigEndian, uint64(len(b))))
		h.Write(b)
	}
	c.verify["state_sha256"] = fmt.Sprintf("%x", h.Sum(nil))
	writeJSON(t, c.root+"/offline.json", retireObject{"verify": c.verify, "status": c.status, "state": string(state), "stages": c.stages})
	writeJSON(t, c.root+"/control/observations.json", c.control)
	c.plan["control_sha256"] = pubHash(readFile(t, c.root+"/control/observations.json"))
	writeJSON(t, c.root+"/plan.json", c.plan)
	return pubHash(readFile(t, c.root+"/plan.json"))
}

func (c *retireCase) check(t *testing.T, pin, want string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "./retire-units.sh", "--offline", c.root, pin)
	cmd.Env = []string{"HOME=" + c.root, "PATH=/nonexistent", "LC_ALL=C"}
	data, err := cmd.CombinedOutput()
	for _, phase := range []string{"before", "drained", "retired", "restarted"} {
		if _, statErr := os.Lstat(c.root + "/" + phase + ".json"); !os.IsNotExist(statErr) {
			t.Fatal("offline issued a live receipt")
		}
	}
	if want != "" {
		if err == nil || strings.TrimSpace(string(data)) != "RETIRE_UNITS: "+want+"; freeze publication; never enable legacy pushers" {
			t.Fatalf("want %s, got %v %s", want, err, data)
		}
		return
	}
	var result retireObject
	if err != nil || json.Unmarshal(data, &result) != nil || result["mode"] != "OFFLINE NOT LIVE" || result["publishers"] != float64(8) ||
		result["decision"] != retireDecision || result["control_sha256"] != c.plan["control_sha256"] || fmt.Sprint(result["phases"]) != "[before drained retired restarted]" ||
		len(fmt.Sprint(result["evidence_sha256"])) != 64 || strings.Contains(string(data), "private-phone-sentinel") || strings.Contains(string(data), c.root) {
		t.Fatalf("incomplete or unsafe result: %v %s", err, data)
	}
}

func TestRetireUnits(t *testing.T) {
	if out, err := exec.CommandContext(t.Context(), "./retire-units.sh", "--self-test").CombinedOutput(); err != nil || !strings.Contains(string(out), "NOT LIVE") {
		t.Fatalf("self-test: %v %s", err, out)
	}
	c := newRetireCase(t)
	c.check(t, c.stage(t), "")
	for project := range c.projects {
		t.Run("missing smoke/"+project, func(t *testing.T) {
			c := newRetireCase(t)
			delete(c.smoke(0), project)
			c.check(t, c.stage(t), "MISSING_SMOKE")
		})
		t.Run("missing proof/"+project, func(t *testing.T) {
			c := newRetireCase(t)
			delete(c.state.Proofs, c.projects[project]["proof"].(string))
			c.check(t, c.stage(t), "MISSING_VERIFIED")
		})
		t.Run("not Verified/"+project, func(t *testing.T) {
			c := newRetireCase(t)
			for _, row := range c.status["proofs"].([]retireObject) {
				if row["id"] == c.projects[project]["proof"] {
					row["published"] = false
				}
			}
			c.check(t, c.stage(t), "NOT_VERIFIED")
		})
	}
}

func TestRetireUnitsGates(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		change     func(*retireCase)
	}{
		{"missing enrollment", "PLAN", func(c *retireCase) { delete(c.projects, "agent-catalog") }},
		{"Book mismatch", "BOOK_PARITY", func(c *retireCase) { c.verify["seq"] = 1 }},
		{"locked publisher", "ENROLLMENT", func(c *retireCase) { c.status["projects"].([]retireObject)[9]["publish"] = true }},
		{"swapped receipt", "NOT_VERIFIED", func(c *retireCase) { c.projects["hilbert-agent"]["proof"] = "P6" }},
		{"wrong candidate", "NOT_VERIFIED", func(c *retireCase) {
			c.projects["agent-catalog"]["sha"] = strings.Repeat("a", 40)
		}},
		{"stale smoke", "STALE_RECEIPT", func(c *retireCase) {
			for id, step := range c.state.ReleaseSteps {
				step.At = retireNow - 86400000
				c.state.ReleaseSteps[id] = step
				break
			}
		}},
		{"no journal for prior project", "LATEST_SMOKE", func(c *retireCase) {
			for id, step := range c.state.ReleaseSteps {
				if step.Project == "bsu-cabinet-skill" {
					delete(c.state.ReleaseSteps, id)
				}
			}
		}},
		{"superseded smoke", "LATEST_SMOKE", func(c *retireCase) {
			c.state.ReleaseSteps["later"] = book.ReleaseStep{Stage: "push", At: retireNow - 1, ReleaseBinding: book.ReleaseBinding{Project: "agent-catalog"}}
		}},
		{"post-restart smoke", "INSTALLED_SMOKE", func(c *retireCase) { c.smoke(3)["agent-catalog"]["output"] = "healthy\n" }},
		{"wrong action", "INSTALLATION", func(c *retireCase) { c.smoke(0)["music-restoration"]["action"] = "model-read" }},
		{"wrong manifest", "LATEST_SMOKE", func(c *retireCase) { c.projects["agent-catalog"]["manifest"] = retireHash("old target") }},
		{"missing owner decision", "PLAN", func(c *retireCase) { delete(c.plan, "decision") }},
		{"wrong owner decision", "SECTION_6", func(c *retireCase) { c.plan["decision"] = retireDecision + "-other" }},
		{"stale control", "STALE_RECEIPT", func(c *retireCase) { c.control["observed_at_ms"] = retireNow - 86400000 }},
		{"future control", "STALE_RECEIPT", func(c *retireCase) { c.control["observed_at_ms"] = retireNow + 1 }},
		{"control revision", "M1_54", func(c *retireCase) { c.control["revision"] = strings.Repeat("e", 40) }},
		{"no phone step", "M1_54", func(c *retireCase) { c.control["steps"] = c.control["steps"].([]string)[:5] }},
		{"control plan", "M1_54", func(c *retireCase) { c.control["plan"] = retireHash("different plan") }},
		{"outside evidence", "M1_54", func(c *retireCase) { c.control["outside"] = retireHash("different observer") }},
		{"phone evidence", "M1_54", func(c *retireCase) { c.control["phone_evidence"] = retireHash("different phone") }},
		{"missing host", "PHASE_ORDER", func(c *retireCase) { delete(c.stages[3]["hosts"].(map[string]retireObject), "peer-1") }},
		{"duplicate host", "WRONG_HOST", func(c *retireCase) { c.host(0, "peer-2")["machine"] = retireHash("worker") }},
		{"stale restart", "RESTART", func(c *retireCase) { c.host(3, "hub")["manager"] = c.host(2, "hub")["manager"] }},
		{"skipped drain", "PHASE_ORDER", func(c *retireCase) { c.stages[1]["name"] = "retired" }},
		{"uncleared path", "TRIGGER_OR_DRIFT", func(c *retireCase) { c.stages[1]["hosts"] = c.stages[0]["hosts"] }},
		{"duplicate controller", "DUPLICATE_PUBLISHER", func(c *retireCase) {
			retireUnit(c.host(3, "hub"), "df3-daemon.service", "enabled", "active", "")
		}},
		{"duplicate behind alias", "PROMOTER_NOT_FROZEN", func(c *retireCase) {
			h := c.host(3, "hub")
			h["show"] = strings.Replace(h["show"].(string), "Names=unrelated.service", "Names=unrelated.service "+retirePromoter, 1)
		}},
		{"active promoter before", "PROMOTER_NOT_FROZEN", func(c *retireCase) {
			retireUnit(c.host(0, "worker"), "duplicate.service", "enabled", "active", "ExecStart=df-auto-promote.mjs")
		}},
		{"unaccounted timer", "INCOMPLETE_TIMER", func(c *retireCase) { c.host(3, "worker")["timers"] = "- - - - job.timer " + retirePromoter }},
		{"unmasked disabled promoter", "PROMOTER_NOT_FROZEN", func(c *retireCase) { retireUnit(c.host(0, "peer-2"), retirePromoter, "disabled", "inactive", "") }},
		{"timer after", "PROMOTER_NOT_FROZEN", func(c *retireCase) {
			retireUnit(c.host(2, "hub"), "df-hub-github-promote.timer", "enabled", "active", "")
		}},
		{"alias detached at restart", "UNIT_OR_PORT_REMAINS", func(c *retireCase) { retireUnit(c.host(3, "hub"), "legacy-alias.service", "static", "inactive", "") }},
		{"service only", "PROMOTER_NOT_FROZEN", func(c *retireCase) {
			retireUnit(c.host(3, "peer-1"), "df-armwrestling-promote.service", "static", "active", "")
		}},
		{"socket", "PROMOTER_NOT_FROZEN", func(c *retireCase) {
			retireUnit(c.host(3, "peer-2"), "df-armwrestling-promote.socket", "enabled", "active", "")
		}},
		{"drop-in reference", "PROMOTER_NOT_FROZEN", func(c *retireCase) {
			h := c.host(3, "hub")
			h["show"] = strings.Replace(h["show"].(string), "DropInPaths=", "DropInPaths=/units/"+retirePromoter+".d/action.conf", 1)
		}},
		{"orphan drop-in", "UNIT_OR_PORT_REMAINS", func(c *retireCase) {
			c.host(3, "worker")["disk"] = [][]any{{retireAudit, false, true, retireHash("residue")}}
		}},
		{"transient audit", "UNIT_OR_PORT_REMAINS", func(c *retireCase) {
			retireUnit(c.host(3, "worker"), "run-extra.service", "transient", "active", "ExecStart=preview --port 7321")
		}},
		{"failed consumer", "HOST_OR_CONSUMER_FAILURE", func(c *retireCase) { c.host(3, "peer-1")["failed"] = "consumer.service" }},
		{"missing show", "INCOMPLETE_SHOW", func(c *retireCase) {
			h := c.host(0, "hub")
			h["files"] = h["files"].(string) + "unseen.timer enabled\n"
		}},
		{"cron", "EXTERNAL_TRIGGER", func(c *retireCase) { c.host(2, "peer-1")["cron"] = "@daily df-auto-promote.mjs" }},
		{"preview route", "UNIT_OR_PORT_REMAINS", func(c *retireCase) { c.host(3, "hub")["routes"] = `{"target":":7321"}` }},
		{"listener after", "UNIT_OR_PORT_REMAINS", func(c *retireCase) { c.host(2, "worker")["listener"] = "LISTEN *:7321" }},
		{"listener after restart", "UNIT_OR_PORT_REMAINS", func(c *retireCase) { c.host(3, "peer-2")["listener"] = "LISTEN *:7321" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetireCase(t)
			tc.change(c)
			c.check(t, c.stage(t), tc.code)
		})
	}
	for _, field := range []string{"Merge", "Push", "CI", "Deploy", "Smoke", "Rollback", "Failed", "RollbackCommit", "FailureDigest", "Branch"} {
		t.Run(field, func(t *testing.T) {
			c := newRetireCase(t)
			p := c.state.Proofs["P6"]
			must(t, json.Unmarshal([]byte(fmt.Sprintf(`{"%s":"wrong"}`, field)), &p))
			c.state.Proofs["P6"] = p
			c.check(t, c.stage(t), "NOT_VERIFIED")
		})
	}
}

func TestRetireUnitsPrivateInputs(t *testing.T) {
	for _, tc := range []struct{ name, path, code string }{
		{"missing control", "control/observations.json", "INVALID_OR_MISSING_EVIDENCE"},
		{"symlink", "control/phone.evidence", "PRIVATE_FILE"},
		{"hardlink", "offline.json", "PRIVATE_FILE"},
		{"public plan", "plan.json", "PRIVATE_FILE"},
		{"public binding", "sites/agent-catalog/binding.json", "PRIVATE_FILE"},
		{"stale pin", "plan.json", "PLAN_PIN"},
		{"changed control", "control/observations.json", "M1_54"},
		{"changed product", "installed/bsu-cabinet-skill/product", "INSTALLATION"},
		{"rollback", "control/rollback.json", "M1_54"},
		{"changed archive", "backups/" + retireHash("/dev/null"), "BACKUP"},
		{"duplicate key", "offline.json", "DUPLICATE_KEY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRetireCase(t)
			pin := c.stage(t)
			path := filepath.Join(c.root, tc.path)
			switch tc.name {
			case "missing control":
				must(t, os.Remove(path))
			case "symlink":
				must(t, os.Rename(path, path+".real"))
				must(t, os.Symlink(path+".real", path))
			case "hardlink":
				must(t, os.Link(path, path+".link"))
			case "public plan", "public binding":
				must(t, os.Chmod(path, 0644))
			case "stale pin":
				pin = retireHash("different plan")
			case "changed control":
				must(t, os.WriteFile(path, append(readFile(t, path), '\n'), 0600))
			case "duplicate key":
				must(t, os.WriteFile(path, []byte(`{"stages":[],"stages":[]}`), 0600))
			default:
				must(t, os.WriteFile(path, []byte("changed"), 0600))
			}
			c.check(t, pin, tc.code)
		})
	}
}
