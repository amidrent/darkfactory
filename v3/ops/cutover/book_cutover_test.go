package cutover

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"df3/internal/book"
	"df3/internal/notify"
	"df3/internal/telemetry"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	p, err := os.ReadFile(path)
	must(t, err)
	return p
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	p, err := json.Marshal(value)
	must(t, err)
	must(t, os.WriteFile(path, p, 0600))
}

func readObject(t *testing.T, path string) map[string]any {
	t.Helper()
	var out map[string]any
	must(t, json.Unmarshal(readFile(t, path), &out))
	return out
}

// Build the candidate, not an installed controller. Only the user-manager
// and the privileged project-quota query are replaced, both inside TempDir.
func cutoverTools(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"build", "-o", filepath.Join(dir, "candidate"), "../../cmd/df3"},
		{"test", "-c", "-o", filepath.Join(dir, "probe"), "../../internal/book"},
	} {
		if out, err := exec.CommandContext(t.Context(), "go", args...).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", args[0], err, out)
		}
	}
	for _, binary := range []string{"candidate", "probe"} {
		must(t, os.Chmod(filepath.Join(dir, binary), 0700))
	}
	must(t, os.WriteFile(filepath.Join(dir, "book-cutover.sh"), readFile(t, "book-cutover.sh"), 0700))
	for name, script := range map[string]string{
		"systemctl": `#!/bin/sh
set -eu
[ "$1" = --user ]
printf '%s\n' "$*" >> "$HOME/queries"
case "$2" in
  show)
    [ "${FAULT:-}" != query ] || exit 1
    if [ "${FAULT:-}" = "$4" ]; then
      printf 'LoadState=loaded\nActiveState=active\nSubState=running\n'
    else
      printf 'LoadState=loaded\nActiveState=inactive\nSubState=dead\n'
    fi ;;
  list-units)
    if [ "${FAULT:-}" = timer ]; then echo 'df-extra.timer loaded active waiting'; fi ;;
  *) exit 91 ;;
esac
`,
		"telemetry-budget.sh": `#!/bin/sh
set -eu
[ "$1" = --book ] && [ "$3" = --telemetry ] && [ "${FAULT:-}" != budget ]
`,
		"dfc": `#!/bin/sh
set -eu
case " $* " in
  *' --write '*)
    if [ "${FAULT:-}" = before ]; then kill -KILL "$$"; fi
    if [ "${FAULT:-}" = after ]; then "$(dirname "$0")/candidate" "$@"; kill -KILL "$$"; fi ;;
esac
exec "$(dirname "$0")/candidate" "$@"
`,
	} {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0700))
	}
	return dir
}

type gateFixture struct {
	bin, home, db, telem, backups, state, head string
	legacy                                     bool
	original, oldStore                         []byte
}

func newGateFixture(t *testing.T, bin string, legacy bool) *gateFixture {
	t.Helper()
	root := t.TempDir()
	// Independent test filesystem only; no mount, quota or unit changes.
	backups, err := os.MkdirTemp("/dev/shm", "book-cutover-")
	must(t, err)
	t.Cleanup(func() { must(t, os.RemoveAll(backups)) })
	f := &gateFixture{bin: bin, home: root, db: filepath.Join(root, "book", "book.db"),
		telem: filepath.Join(root, "store", "telemetry.db"), backups: backups, state: filepath.Join(root, "gate"), legacy: legacy}
	must(t, os.MkdirAll(filepath.Join(f.state, "guard"), 0700))
	b, err := book.Open(f.db)
	must(t, err)
	defer b.Close()
	// All original proofs and one later proof, including genuine L1/reviewer
	// bindings checked by release.Green in the CLI and the copy probe.
	var ids []string
	must(t, b.Change(1000, "proof", func(x *book.Tx) error {
		x.Put(book.Project{ID: "project", Slots: 2})
		for i := range 65 {
			id, sha := fmt.Sprintf("T%02d", i), fmt.Sprintf("%040x", i+1)
			w, c, l := "W"+id, "C"+id, "L"+id
			x.Put(book.Task{ID: id, Project: "project", Profile: book.ProfileFeature, Status: "done", SHA: sha})
			x.Put(book.Run{ID: w, Task: id, Role: "worker", Provider: "agy", Family: "google", Model: "gemini-4-neon", Status: "ok", Verdict: "DONE", SHA: sha, Start: 100, End: 110})
			x.Put(book.Run{ID: c, Task: id, Role: "check", Status: "ok", Verdict: "DONE", SHA: sha, Start: 110, End: 120})
			x.Put(book.Run{ID: l, Task: id, Role: "critic", Provider: "codex", Family: "openai", Model: "gpt-6.3-astra", Status: "ok", Verdict: "APPROVE", SHA: sha, Start: 120, End: 130})
			x.Put(book.Check{ID: c, Run: c, Path: "l1_cmd", SHA: sha, Passed: 1})
			x.Put(book.Proof{ID: "P" + id, Task: id, SHA: sha, Worker: w, L1: c, L2: l, Hygiene: sha, Files: 1, At: 140})
			ids = append(ids, "P"+id)
		}
		return nil
	}))
	must(t, b.Change(0, "heartbeat", func(x *book.Tx) error {
		x.Put(book.Signal{ID: "pulse:project", Kind: "pulse", At: x.At})
		return nil
	}))
	must(t, b.Change(0, "heartbeat", func(x *book.Tx) error {
		x.Put(book.Signal{ID: "miss:project", Kind: "miss", At: x.At})
		x.Put(book.Signal{ID: "pulse:project", Kind: "pulse", At: x.At})
		return nil
	}))
	window, err := b.ReadEventWindow(t.Context(), "")
	must(t, err)
	must(t, b.Change(0, "delivery", func(x *book.Tx) error {
		cursor := window.Head.String()
		ref, err := json.Marshal(notify.DeliveryState{AckedCursor: cursor, MaxServedCursor: cursor, UpdatedAt: x.At})
		if err != nil {
			return err
		}
		x.Put(book.Signal{ID: "delivery:reader", Kind: "delivery", At: x.At, Ref: string(ref)})
		return nil
	}))
	must(t, b.FreezeDeliveries(t.Context(), []string{"reader"}))
	b.Close()
	if legacy {
		db, err := sql.Open("sqlite", f.db)
		must(t, err)
		_, err = db.Exec(`DROP TABLE book_state; PRAGMA user_version=0`)
		must(t, err)
		must(t, db.Close())
	}
	store, err := telemetry.OpenStore(f.telem, "")
	must(t, err)
	must(t, store.Close())
	f.capture(t)
	writeJSON(t, filepath.Join(f.state, "baseline.json"), map[string]any{"proofs": ids[:64], "consumers": []string{"reader"}})
	return f
}

func (f *gateFixture) capture(t *testing.T) {
	t.Helper()
	// A closed events reader may leave an empty WAL/index pair. Exercise
	// the same zero-busy preflight required before sealing the source.
	db, err := sql.Open("sqlite", f.db)
	must(t, err)
	var busy, frames, copied int
	must(t, db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &copied))
	must(t, db.Close())
	if busy != 0 || frames != 0 || copied != 0 {
		t.Fatal("source checkpoint busy")
	}
	verify := book.Verify
	if f.legacy {
		verify = book.VerifyLegacy
	}
	v, err := verify(f.db)
	must(t, err)
	f.head = v.HeadSHA256
	f.original, f.oldStore = readFile(t, f.db), readFile(t, f.telem)
}

func (f *gateFixture) unchanged(t *testing.T) {
	t.Helper()
	if !bytes.Equal(f.original, readFile(t, f.db)) || !bytes.Equal(f.oldStore, readFile(t, f.telem)) {
		t.Fatal("original file set changed")
	}
}

type gateReport struct {
	OK         bool                 `json:"ok"`
	Phase      string               `json:"phase"`
	Generation string               `json:"generation"`
	Plan       book.MigrationResult `json:"plan"`
	Verified   book.VerifyResult    `json:"verified"`
	Rollback   *int64               `json:"rollback_ms"`
	Checklist  []string             `json:"checklist"`
	Metrics    struct {
		Bytes        int64 `json:"main_bytes"`
		Measurements int   `json:"measurements"`
		View         struct {
			Median int64 `json:"p50_ns"`
			Tail   int64 `json:"p95_ns"`
		} `json:"view"`
	} `json:"metrics"`
}

func (f *gateFixture) run(t *testing.T, mode, fault, wantErr string, extras ...string) gateReport {
	t.Helper()
	args := []string{mode, "--book", f.db, "--telemetry", f.telem, "--backup-dir", f.backups, "--state-dir", f.state,
		"--generation", f.head, "--dfc", filepath.Join(f.bin, "dfc"), "--probe", filepath.Join(f.bin, "probe"),
		"--systemctl", filepath.Join(f.bin, "systemctl"), "--timer", "aux.timer"}
	if f.legacy {
		args = append(args, "--legacy")
	}
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.bin, "book-cutover.sh"), append(args, extras...)...)
	cmd.Dir = f.home
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + f.home, "XDG_RUNTIME_DIR=" + f.home,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(f.home, "no-bus"), "FAULT=" + fault}
	start := time.Now()
	out, err := cmd.CombinedOutput()
	if bytes.Contains(out, []byte(f.home)) || bytes.Contains(out, []byte("PT00")) || bytes.Contains(out, []byte("l1_cmd")) {
		t.Fatal("private data in report")
	}
	if wantErr != "" {
		if err == nil || !bytes.Contains(out, []byte(wantErr)) {
			t.Fatalf("%s want %s, got %v: %s", mode, wantErr, err, out)
		}
		return gateReport{}
	}
	var report gateReport
	if err != nil || json.Unmarshal(out, &report) != nil || !report.OK || report.Generation != f.head {
		t.Fatalf("%s: %v %s", mode, err, out)
	}
	if mode == "--rollback" && (report.Phase != "rolled_back" || time.Since(start) >= time.Minute) {
		t.Fatalf("rollback failed or late: %s", out)
	}
	if mode != "--admit" && (report.Rollback == nil || *report.Rollback < 0 || *report.Rollback >= 60000) {
		t.Fatalf("missing/slow rollback measurement: %s", out)
	}
	if mode == "--live" || mode == "--dry-run" {
		p, v, m := report.Plan, report.Verified, report.Metrics
		if p.SourceSeq != 5 || p.DroppedTelemetryRows != 1 || p.SplitMembers != 1 || p.NewSeq != 5 ||
			!p.Quiescent || p.SourceHeadSHA256 != f.head || !slices.Contains(p.Equality, "prefixes") ||
			!v.OK || v.Seq != p.NewSeq || v.HeadSHA256 != p.HeadSHA256 || v.Proofs != 65 || v.GreenProofs != v.Proofs ||
			m.Bytes <= 0 || m.Measurements != 200 || m.View.Median <= 0 || m.View.Tail < m.View.Median ||
			!slices.Contains(report.Checklist, "signed_meter_revision_up_book_seq_unchanged") {
			t.Fatalf("invalid gate report: %s", out)
		}
		t.Logf("%s events=%d dropped=%d split=%d proofs=%d main_bytes=%d p50=%s p95=%s rollback_ms=%d",
			mode, v.Seq, p.DroppedTelemetryRows, p.SplitMembers, v.Proofs, m.Bytes, time.Duration(m.View.Median), time.Duration(m.View.Tail), *report.Rollback)
	}
	return report
}

func TestBookCutover(t *testing.T) {
	bin := cutoverTools(t)
	t.Run("refusals", func(t *testing.T) {
		f := newGateFixture(t, bin, false)
		for _, unit := range []string{"df-daemon.service", "df-serve.service", "df-meter.service", "df-hilbert-bridge.service", "aux.timer"} {
			f.run(t, "--dry-run", unit, "UNIT_NOT_QUIESCENT")
		}
		f.run(t, "--dry-run", "query", "UNIT_QUERY_FAILED")
		f.run(t, "--dry-run", "timer", "TIMER_OR_CONFLICT_ACTIVE")
		f.run(t, "--dry-run", "", "INSUFFICIENT_SPACE", "--reserve-bytes", "9223372036854775807")
		f.run(t, "--dry-run", "", "DUPLICATE_OPTION", "--book", f.db)
		file, err := os.Open(f.db)
		must(t, err)
		f.run(t, "--dry-run", "", "OPEN_DATABASE")
		must(t, file.Close())
		correct := f.head
		f.head = strings.Repeat("0", 64)
		f.run(t, "--dry-run", "", "VERIFY_DIFF")
		f.head = correct
		must(t, os.Chmod(f.backups, 0755))
		f.run(t, "--dry-run", "", "UNSAFE_PATH")
		must(t, os.Chmod(f.backups, 0700))
		f.unchanged(t)
		b, err := book.OpenExisting(f.db)
		must(t, err)
		must(t, b.Change(0, "run", func(x *book.Tx) error {
			x.Put(book.Run{ID: "running", Task: "T00", Start: x.At})
			return nil
		}))
		b.Close()
		f.capture(t)
		f.run(t, "--dry-run", "", "NOT_QUIESCENT")
		f.unchanged(t)
		b, err = book.OpenExisting(f.db)
		must(t, err)
		must(t, b.Change(0, "proof", func(x *book.Tx) error {
			x.Put(book.Run{ID: "running", Task: "T00", Start: x.At - 1, End: x.At})
			x.Put(book.Proof{ID: "unbound", Task: "T00"})
			return nil
		}))
		b.Close()
		f.capture(t)
		f.run(t, "--dry-run", "", "DFC_BOOK_FAILED")
		f.unchanged(t)
	})
	t.Run("legacy-rehearsal-and-recovery", func(t *testing.T) {
		f := newGateFixture(t, bin, true)
		if f.run(t, "--dry-run", "", "").Phase != "rehearsed" {
			t.Fatal("rehearsal not recorded")
		}
		f.unchanged(t)
		f.run(t, "--live", "budget", "TELEMETRY_BUDGET")
		trialPath := filepath.Join(f.state, "rehearsal.json")
		trial := readObject(t, trialPath)
		measured := trial["rollback_ms"]
		trial["rollback_ms"] = 60000
		writeJSON(t, trialPath, trial)
		f.run(t, "--live", "", "REHEARSAL_DIFF")
		trial["rollback_ms"] = measured
		writeJSON(t, trialPath, trial)
		base := filepath.Join(f.state, "baseline.json")
		good := readObject(t, base)
		writeJSON(t, base, map[string]any{"proofs": good["proofs"], "consumers": []string{}})
		f.run(t, "--live", "", "CONSUMER_DIFF")
		writeJSON(t, base, map[string]any{"proofs": []string{}, "consumers": good["consumers"]})
		f.run(t, "--live", "", "ORIGINAL_PROOFS_MISSING")
		writeJSON(t, base, good)
		f.unchanged(t)
		// Actual process death before the journal, then after the final rename
		// but before the parent receives the migration result.
		f.run(t, "--live", "before", "DFC_BOOK_FAILED")
		f.run(t, "--rollback", "", "")
		f.unchanged(t)
		gate := filepath.Join(f.state, "gate.json")
		must(t, os.Rename(gate, gate+".first"))
		f.run(t, "--live", "after", "DFC_BOOK_FAILED")
		rehearseJournalRecovery(t, f)
	})
	t.Run("verified-before-admission", func(t *testing.T) {
		f := newGateFixture(t, bin, false)
		f.run(t, "--dry-run", "", "")
		v := f.run(t, "--live", "", "")
		if v.Phase != "verified" {
			t.Fatal("live must leave writers fenced")
		}
		pin := filepath.Join(f.state, "head.json")
		verified, err := book.VerifyWithReceipt(t.Context(), f.db, pin, false)
		must(t, err)
		if verified.HeadSHA256 != v.Verified.HeadSHA256 || verified.State.MigrationReceipts[f.head].SourceSeq != 5 {
			t.Fatal("unexpected verified generation")
		}
		j := readObject(t, f.db+".migration.enabled")
		for _, name := range []string{"book.db", "manifest.json", "cursors.jsonl"} {
			path := filepath.Join(j["backup_dir"].(string), name)
			st, err := os.Lstat(path)
			must(t, err)
			if st.Mode() != 0600 || name == "book.db" && !bytes.Equal(readFile(t, path), f.original) {
				t.Fatal("invalid private backup")
			}
		}
		// An intact verified pair cannot authorize admission with a broken
		// backup or quarantine latch. Neither inhibits local swap-back.
		must(t, os.WriteFile(filepath.Join(j["backup_dir"].(string), "book.db"), []byte("broken"), 0600))
		f.run(t, "--admit", "", "BACKUP_DIFF")
		must(t, os.Mkdir(filepath.Join(f.state, "guard", "quarantine"), 0700))
		f.run(t, "--admit", "", "QUARANTINED")
		f.run(t, "--rollback", "", "")
		f.unchanged(t)
	})
	t.Run("admitted-is-forward-only", func(t *testing.T) {
		f := newGateFixture(t, bin, false)
		f.run(t, "--dry-run", "", "")
		f.run(t, "--live", "", "")
		if f.run(t, "--admit", "", "").Phase != "admitted" {
			t.Fatal("admission marker missing")
		}
		f.run(t, "--rollback", "", "FENCED_OR_ADMITTED")
		b, err := book.OpenExisting(f.db)
		must(t, err)
		must(t, b.Change(0, "word", func(x *book.Tx) error {
			x.Put(book.Word{ID: "new", Text: "preserve", At: x.At})
			return nil
		}))
		b.Close()
		changed := readFile(t, f.db)
		f.run(t, "--rollback", "", "FENCED_OR_ADMITTED")
		// Even loss of the supervisor marker must not bypass dfc's pair
		// commitments when the new generation has acquired a durable tail.
		gate := filepath.Join(f.state, "gate.json")
		stale := readObject(t, gate)
		stale["phase"] = "verified"
		writeJSON(t, gate, stale)
		f.run(t, "--rollback", "", "DFC_BOOK_FAILED")
		if !bytes.Equal(readFile(t, f.db), changed) {
			t.Fatal("tail overwritten")
		}
	})
}

// Model abrupt power loss, not a cancellable migration (which undoes itself).
// Materialize each durable journal/rename boundary from a real completed swap;
// this also covers a crash AFTER a rename but BEFORE its journal fsync without
// timing-dependent sleeps or test-only failure switches in the live script.
func rehearseJournalRecovery(t *testing.T, f *gateFixture) {
	t.Helper()
	gate := filepath.Join(f.state, "gate.json")
	intent := readFile(t, gate)
	active := f.db + ".migration"
	j := readObject(t, active+".enabled")
	run := j["run"].(string)
	must(t, os.Rename(active+".enabled", gate+".archive"))
	newBook, newStore := readFile(t, f.db), readFile(t, f.telem)
	for _, tc := range []struct {
		phase string
		step  int
		swaps int
	}{
		{"prepared", 0, 0}, {"backed_up", 0, 0}, {"staged", 0, 0}, {"staged", 0, 1},
		{"staged", 1, 1}, {"staged", 1, 2}, {"swapped", 2, 2}, {"verified", 2, 2},
		{"enabled", 2, 2}, {"archived", 2, 2}, {"rolling_back", 1, 1}, {"rolling_back", 0, 0}, {"rolled_back", 0, 0},
	} {
		t.Run(fmt.Sprintf("%s-%d-%d", tc.phase, tc.step, tc.swaps), func(t *testing.T) {
			must(t, os.WriteFile(gate, intent, 0600))
			doc := readObject(t, gate+".archive")
			doc["phase"], doc["step"] = tc.phase, tc.step
			path := active
			if tc.phase == "archived" {
				path, doc["phase"] = active+".enabled", "enabled"
			}
			if tc.phase == "prepared" {
				doc["backup_sha256"] = ""
			}
			if tc.phase == "prepared" || tc.phase == "backed_up" {
				doc["new_book_sha256"], doc["new_telemetry_sha256"] = "", ""
			}
			for i, pair := range []struct {
				live      string
				old, next []byte
			}{{f.db, f.original, newBook}, {f.telem, f.oldStore, newStore}} {
				stage := filepath.Join(filepath.Dir(pair.live), ".dfc-migrate-"+run, filepath.Base(pair.live))
				if i < tc.swaps {
					pair.old, pair.next = pair.next, pair.old
				}
				must(t, os.WriteFile(pair.live, pair.old, 0600))
				must(t, os.WriteFile(stage, pair.next, 0600))
			}
			writeJSON(t, path, doc)
			f.run(t, "--rollback", "", "")
			f.unchanged(t)
			must(t, os.Rename(active+".rolled_back."+run, filepath.Join(f.state, filepath.Base(t.Name()))))
		})
	}
}
