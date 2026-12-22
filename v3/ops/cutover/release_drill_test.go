package cutover

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/scheduler"
	"df3/internal/strict"
)

const drillSite = "/service/.config/df/release-bindings/agent-catalog"

func drillDir(t *testing.T) string {
	t.Helper()
	out := "/tmp/dfc-drill." + rand.Text()[:10]
	must(t, os.Mkdir(out, 0700))
	t.Cleanup(func() { must(t, os.RemoveAll(out)) })
	return out
}

func drillGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/usr/bin/git", append([]string{"--no-replace-objects", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_ALLOW_PROTOCOL=file", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=peer", "GIT_AUTHOR_EMAIL=peer@localhost", "GIT_COMMITTER_NAME=peer", "GIT_COMMITTER_EMAIL=peer@localhost"}
	out, err := cmd.Output()
	must(t, err)
	return strings.TrimSuffix(string(out), "\n")
}

// The only synchronization point is the operator's real approval prompt.
// No test-only driver flags, production enrollment or installed binaries.
func runDrill(t *testing.T, root, scenario, wantError string, before func(string, string) string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "./release-drill.sh", "--disposable", root, scenario)
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"),
		"GIT_DIR=/forbidden", "GIT_ALLOW_PROTOCOL=none", "DF_BOOK=/forbidden", "DF3_FLEET=/forbidden"}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	in, err := cmd.StdinPipe()
	must(t, err)
	stderr, err := cmd.StderrPipe()
	must(t, err)
	must(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			in.Close()
			cancel()
			cmd.Wait()
		}
	}()
	var failure string
	var approvals []string
	scan := bufio.NewScanner(stderr)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) != 4 || fields[0] != "approve" {
			failure += scan.Text()
			continue
		}
		id, sha, pin := fields[1], fields[2], fields[3]
		approvals = append(approvals, id)
		dir := root + "/run" + drillSite
		raw, binding := readFile(t, dir+"/site.json"), readFile(t, dir+"/binding.json")
		m, ok := strict.Object(raw)
		b, bound := strict.Object(binding)
		if !ok || !bound || len(m) != 11 || len(b) != 12 || pubHash(raw) != pin || string(m["task"]) != `"`+id+`"` ||
			string(m["candidate"]) != `"`+sha+`"` || string(m["l1_sha256"]) != `"`+pubHash(readFile(t, dir+"/l1.json"))+`"` {
			t.Fatal("unbound approval prompt")
		}
		var base map[string]string
		must(t, json.Unmarshal(b["artifacts"], &base))
		_, err := release.ParseTarget("agent-catalog", raw, sha, pubHash(binding), base)
		must(t, err)
		if before != nil {
			pin = before(id, pin)
		}
		_, err = fmt.Fprintln(in, pin)
		must(t, err)
	}
	must(t, scan.Err())
	err = cmd.Wait()
	if wantError != "" {
		if err == nil || failure != "RELEASE_DRILL: "+wantError || stdout.Len() != 0 || len(approvals) == 0 || approvals[0] != "T01" {
			t.Fatalf("expected refusal %s, got %v, %s, prompts %v", wantError, err, failure, approvals)
		}
		return nil
	}
	if err != nil || failure != "" || !slices.Equal(approvals, []string{"T01", "T02"}) {
		t.Fatalf("drill failed: %v, %s, prompts %v", err, failure, approvals)
	}
	return stdout.Bytes()
}

func TestReleaseDrill(t *testing.T) {
	for _, scenario := range []string{"recovery", "repeat"} {
		t.Run(scenario, func(t *testing.T) {
			root := drillDir(t)
			run := root + "/run"
			bare, archive := run+"/remote.git", run+"/root-release"
			var restored, observedR string
			out := runDrill(t, root, scenario, "", func(id, pin string) string {
				if id == "T02" {
					// Observe R and installed B independently, before the fix can push.
					observedR = drillGit(t, bare, "rev-parse", "HEAD")
					restored = strings.TrimSuffix(string(readFile(t, run+"/installed/revision")), "\n")
					show := readObject(t, archive+"/show-"+restored)
					if show["healthy"] != true || show["sha"] != restored || show["entry_sha256"] != pubHash(readFile(t, run+"/installed/team-lead-contract")) ||
						string(readFile(t, run+"/installed/team-lead-contract")) != drillGit(t, bare, "show", restored+":team-lead-contract")+"\n" {
						t.Fatal("missing separate B probe or wrong restored product")
					}
				}
				return pin
			})
			var r map[string]string
			must(t, strict.Decode(out, &r))
			for key, value := range r {
				switch key {
				case "scenario", "B", "S", "R", "child_sha", "child_id", "root_proof", "child_proof", "red_stop_id":
					// Checked against the Book and actual refs below.
				case "child_failure_sha256", "failure_sha256", "manifest_sha256", "child_manifest_sha256", "probe_sha256", "permit_sha256", "hook_sha256", "controller_sha256", "head_sha256":
					if key == "child_failure_sha256" && scenario == "recovery" && value == "" {
						continue
					}
					if digest, err := hex.DecodeString(value); err != nil || len(digest) != 32 || hex.EncodeToString(digest) != value {
						t.Fatalf("invalid digest in %s", key)
					}
				default:
					t.Fatal("unexpected receipt field")
				}
			}
			if !bytes.Equal(out, readFile(t, run+"/receipt.json")) || len(r) != 18 || r["scenario"] != scenario || r["B"] != restored || r["R"] != observedR {
				t.Fatal("receipt mismatch")
			}
			for _, path := range []string{run + "/receipt.json", run + "/private/book.db", archive + "/restore.json"} {
				st, err := os.Lstat(path)
				must(t, err)
				if st.Mode() != 0600 || st.Sys().(*syscall.Stat_t).Nlink != 1 {
					t.Fatal("exposed or linked private evidence")
				}
			}
			v, err := book.Verify(run + "/private/book.db")
			must(t, err)
			s := v.State
			first, second := s.Proofs[r["root_proof"]], s.Proofs[r["child_proof"]]
			child := s.Tasks[r["child_id"]]
			parent, ok := release.RecoveryProof(s, child)
			if !v.OK || v.HeadSHA256 != r["head_sha256"] || !ok || parent != first || !scheduler.Proven(s, child) || len(s.Tasks) != 2 || len(s.Proofs) != 2 ||
				!release.Green(s, first) || release.Verified(s, first) || !release.Green(s, second) || first.Failed != "smoke" || first.FailureDigest != r["failure_sha256"] ||
				first.Base != r["B"] || first.SHA != r["S"] || first.Rollback != first.Base || first.RollbackCommit != r["R"] || child.PinnedMain != r["R"] ||
				second.Main != r["R"] || second.Base != first.Base || second.Task != child.ID || second.SHA != r["child_sha"] || second.Deploy != second.SHA ||
				second.AttemptID == first.AttemptID || second.L1 == first.L1 || second.L2 == first.L2 || second.L2Spec == first.L2Spec || second.Rollback != "" || second.RollbackCommit != "" ||
				!child.Stage3Required || child.SpecReviewID == "" || !slices.Equal(child.AllowedPaths, []string{"team-lead-contract"}) || s.Leases[child.ID].Token != "" {
				t.Fatal("unproven B/S/R, scope, d-fix or fresh reviews")
			}
			if _, pending := release.PendingRecovery(s, child); pending {
				t.Fatal("spent d-fix is still dispatchable")
			}
			sends, err := os.ReadDir(run + "/sends")
			must(t, err)
			if len(sends) != 3 || drillGit(t, bare, "for-each-ref", "--format=%(refname) %(objectname)") != "refs/heads/main "+second.SHA ||
				drillGit(t, bare, "rev-list", "--first-parent", "HEAD") != strings.Join([]string{second.SHA, observedR, first.SHA, restored}, "\n") ||
				drillGit(t, bare, "show", "-s", "--format=%P %T", observedR) != first.SHA+" "+drillGit(t, bare, "rev-parse", restored+"^{tree}") ||
				string(readFile(t, run+"/installed/revision")) != second.SHA+"\n" {
				t.Fatal("unexpected ref, rollback or installation")
			}
			checkDrillEvidence(t, run, s, r, first, second)
			stops := 0
			for _, q := range s.Questions {
				if q.Kind == "red_stop" {
					stops++
					if q.ID != r["red_stop_id"] || q.Task != child.ID || q.SHA != second.SHA || q.Status != "open" || !strings.HasPrefix(q.Text, "RECOVERY_FAILED") {
						t.Fatal("wrong escalation")
					}
				}
			}
			if scenario == "repeat" {
				if stops != 1 || child.Status != "waiting_owner" || second.Failed != "smoke" || release.Verified(s, second) || second.FailureDigest == "" || second.FailureDigest != r["child_failure_sha256"] {
					t.Fatal("failed recovery did not freeze exactly once")
				}
			} else if stops != 0 || r["red_stop_id"] != "" || child.Status != "done" || !release.Verified(s, second) || s.Requests[child.Request].Status != "done" {
				t.Fatal("unverified recovery")
			}
			// A fresh invocation may not resume, re-seed or compensate this target.
			refuseDrill(t, "NOT_EMPTY", "--disposable", root, scenario)
		})
	}
}

func checkDrillEvidence(t *testing.T, run string, s book.State, r map[string]string, first, second book.Proof) {
	t.Helper()
	archive := run + "/root-release"
	key := book.ReleaseBinding{Project: "agent-catalog", Task: first.Task, SHA: first.SHA, AttemptID: first.AttemptID}
	probe := s.ReleaseSteps[key.ResultKey(book.ReleaseProbe)]
	permit := readObject(t, archive+"/restore.json")
	if len(permit) != 4 || permit["commit"] != r["R"] || permit["tree_equal"] != true || permit["manifest"] != r["manifest_sha256"] || permit["key"] != key.StageKey(book.ReleaseRestore) ||
		r["permit_sha256"] != pubHash(readFile(t, archive+"/restore.json")) || r["manifest_sha256"] != pubHash(readFile(t, archive+"/site.json")) ||
		r["child_manifest_sha256"] != pubHash(readFile(t, run+drillSite+"/site.json")) || r["hook_sha256"] != pubHash(readFile(t, archive+"/rollback")) ||
		probe.EvidenceSHA256 != r["probe_sha256"] || probe.Observed != (book.ReleaseHeads{Local: r["R"], Remote: r["R"], Deployed: r["B"]}) ||
		probe.At <= s.ReleaseSteps[key.ResultKey(book.ReleaseRestore)].At || s.ReleaseSteps[key.ResultKey(book.ReleaseSmoke)].LogSHA256 != pubHash(readFile(t, archive+"/search-"+first.SHA)) {
		t.Fatal("permit, hook, manifest or negative probe is not journal-bound")
	}
	compensations := 0
	for _, step := range s.ReleaseSteps {
		if step.Stage == book.ReleaseCompensate && step.Outcome == book.ReleaseIntent {
			compensations++
		}
	}
	if compensations != 1 || len(s.ReleaseSteps) != 32 {
		t.Fatal("missing stage or repeated compensation")
	}
	// Even a cold writer cannot acquire either compensation slot again.
	b, err := book.OpenExisting(run + "/private/book.db")
	must(t, err)
	defer b.Close()
	for _, p := range []book.Proof{first, second} {
		binding := book.ReleaseBinding{Project: "agent-catalog", Task: p.Task, SHA: p.SHA, AttemptID: p.AttemptID}
		root := s.ReleaseSteps[binding.StageKey(book.ReleaseAccepted)]
		err := b.Change(0, "release_step", func(x *book.Tx) error {
			_, err := release.BeginIntent(x, root.ReleaseBinding, book.ReleaseCompensate)
			return err
		})
		if root.ID == "" || !errors.Is(err, book.ErrDenied) {
			t.Fatal("second compensation not refused", err)
		}
	}
}

func refuseDrill(t *testing.T, code string, args ...string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "./release-drill.sh", args...).CombinedOutput()
	if err == nil || string(out) != "RELEASE_DRILL: "+code+"\n" {
		t.Fatalf("expected %s, got %v: %s", code, err, out)
	}
}

func TestReleaseDrillRefusesExternalAuthority(t *testing.T) {
	root := drillDir(t)
	other := t.TempDir()
	file := filepath.Join(other, "book.db")
	must(t, os.WriteFile(file, []byte("preserve"), 0600))
	for _, override := range [][]string{{"--book", file}, {"--fleet", other + "/fleet-prod.yaml"}, {"--remote", other + "/production.git"}, {"--remote", "https://github.com/other/agent-catalog.git"}} {
		refuseDrill(t, "ARGUMENTS", append([]string{"--disposable", root, "recovery"}, override...)...)
	}
	refuseDrill(t, "ARGUMENTS", "--disposable", other, "repeat")
	must(t, os.Symlink(other, root+"/run"))
	refuseDrill(t, "NOT_EMPTY", "--disposable", root, "repeat")
	alias := "/tmp/dfc-drill." + rand.Text()[:10]
	must(t, os.Symlink(other, alias))
	t.Cleanup(func() { must(t, os.Remove(alias)) })
	refuseDrill(t, "DIRECTORY", "--disposable", alias, "repeat")
	if string(readFile(t, file)) != "preserve" {
		t.Fatal("external Book touched")
	}
}

func TestReleaseDrillRefusesChangedRestorePermit(t *testing.T) {
	root := drillDir(t)
	run := root + "/run"
	runDrill(t, root, "recovery", "PREFLIGHT", func(id, pin string) string {
		if id == "T02" {
			path := run + "/root-release/restore.json"
			// Even semantically equivalent bytes are not the original permit.
			must(t, os.WriteFile(path, append(readFile(t, path), '\n'), 0600))
		}
		return pin
	})
	v, err := book.Verify(run + "/private/book.db")
	must(t, err)
	first := v.State.Proofs["P1"]
	sends, err := os.ReadDir(run + "/sends")
	must(t, err)
	if len(sends) != 2 || len(v.State.Proofs) != 1 || len(v.State.ReleaseSteps) != 21 ||
		drillGit(t, run+"/remote.git", "rev-parse", "HEAD") != first.RollbackCommit || string(readFile(t, run+"/installed/revision")) != first.Base+"\n" {
		t.Fatal("mutated rollback evidence allowed a child push or another compensation")
	}
}

func TestReleaseDrillRefusesDrift(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"binding", "BINDING"}, {"site", "MANIFEST"}, {"digest", "APPROVAL"}, {"non-FF", "PREFLIGHT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := drillDir(t)
			run := root + "/run"
			dir, bare, repo := run+drillSite, run+"/remote.git", run+"/repo"
			var base, head string
			runDrill(t, root, "recovery", tc.code, func(id, pin string) string {
				base = drillGit(t, bare, "rev-parse", "HEAD")
				head = base
				switch tc.name {
				case "binding":
					b := readObject(t, dir+"/binding.json")
					b["owner"], b["remote"] = "other", "https://github.com/other/agent-catalog.git"
					writeJSON(t, dir+"/binding.json", b)
				case "site":
					raw := readFile(t, dir+"/site.json")
					must(t, os.WriteFile(dir+"/site.json", append(raw[:len(raw)-1], `,"probe":{}}`...), 0600))
				case "digest":
					return pubHash([]byte(pin))
				case "non-FF":
					// A peer advances B normally to a sibling of S. Never rewind it.
					head = drillGit(t, repo, "commit-tree", base+"^{tree}", "-p", base, "-m", "peer advance")
					drillGit(t, repo, "push", "--no-follow-tags", "--recurse-submodules=no", bare, head+":refs/heads/main")
				}
				return pin
			})
			v, err := book.Verify(run + "/private/book.db")
			must(t, err)
			if len(v.State.Proofs) != 0 || len(v.State.ReleaseSteps) != 0 || drillGit(t, bare, "rev-parse", "HEAD") != head ||
				drillGit(t, repo, "rev-parse", "HEAD") != base || string(readFile(t, run+"/installed/revision")) != base+"\n" {
				t.Fatal("drift caused a release effect")
			}
			sends, err := os.ReadDir(run + "/sends")
			must(t, err)
			if len(sends) != 0 {
				t.Fatal("drift allowed a push")
			}
			for _, path := range []string{run + "/receipt.json", dir + "/restore.json"} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("unexpected evidence after rejection")
				}
			}
		})
	}
}
