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
	"syscall"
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

func (f *gateFixture) args(mode string, extras ...string) []string {
	args := []string{mode, "--book", f.db, "--telemetry", f.telem, "--backup-dir", f.backups, "--state-dir", f.state,
		"--generation", f.head, "--dfc", filepath.Join(f.bin, "dfc"), "--probe", filepath.Join(f.bin, "probe"),
		"--systemctl", filepath.Join(f.bin, "systemctl"), "--timer", "aux.timer"}
	if f.legacy {
		args = append(args, "--legacy")
	}
	return append(args, extras...)
}

func (f *gateFixture) env(fault string) []string {
	return []string{"PATH=/usr/bin:/bin", "HOME=" + f.home, "XDG_RUNTIME_DIR=" + f.home,
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(f.home, "no-bus"), "FAULT=" + fault}
}

func (f *gateFixture) run(t *testing.T, mode, fault, wantErr string, extras ...string) gateReport {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.bin, "book-cutover.sh"), f.args(mode, extras...)...)
	cmd.Dir = f.home
	cmd.Env = f.env(fault)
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

func embeddedCutoverPython(t *testing.T, script string) string {
	t.Helper()
	const marker = "<<'PY'\n"
	start := strings.Index(script, marker)
	end := strings.LastIndex(script, "\nPY\n")
	if start < 0 || end < 0 || end <= start+len(marker) {
		t.Fatal("embedded python source not found")
	}
	return script[start+len(marker) : end]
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
			x.Put(book.Task{ID: "T99", Project: "project", Status: "running"})
			x.Put(book.Run{ID: "running", Task: "T99", Start: x.At})
			return nil
		}))
		b.Close()
		f.capture(t)
		f.run(t, "--dry-run", "", "NOT_QUIESCENT")
		f.unchanged(t)
		b, err = book.OpenExisting(f.db)
		must(t, err)
		must(t, b.Change(0, "proof", func(x *book.Tx) error {
			x.Put(book.Task{ID: "T99", Project: "project", Status: "done"})
			x.Put(book.Run{ID: "running", Task: "T99", Start: x.At - 1, End: x.At})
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
	t.Run("telemetry-space-with-reserve", func(t *testing.T) {
		const quota = int64(20 << 20)
		allocBytes := func(path string) int64 {
			t.Helper()
			st, err := os.Lstat(path)
			must(t, err)
			sys, ok := st.Sys().(*syscall.Stat_t)
			if !ok {
				t.Fatalf("missing stat blocks for %s", path)
			}
			return sys.Blocks * 512
		}
		telemetryAllocated := func(dir, telem string) int64 {
			t.Helper()
			total := allocBytes(dir)
			for _, suffix := range []string{"", "-wal", "-shm"} {
				p := telem + suffix
				if _, err := os.Lstat(p); os.IsNotExist(err) {
					continue
				} else if err != nil {
					t.Fatal(err)
				}
				total += allocBytes(p)
			}
			return total
		}
		run := func(t *testing.T, f *gateFixture, avail int64, wantErr string) {
			t.Helper()
			py := embeddedCutoverPython(t, string(readFile(t, filepath.Join(bin, "book-cutover.sh"))))
			wrapper := fmt.Sprintf(`import os as _os
_os.umask(0o077)
_real_statvfs = _os.statvfs
def _statvfs(path):
    if _os.fspath(path) == %q:
        return _os.statvfs_result((1, 1, 0, 0, %d, 0, 0, 0, 0, 255))
    return _real_statvfs(path)
_os.statvfs = _statvfs
`, filepath.Dir(f.telem), avail)
			scriptArgs := append([]string{"-I", "-", bin}, f.args("--dry-run", "--reserve-bytes", "1")...)
			cmd := exec.CommandContext(t.Context(), "/usr/bin/python3", scriptArgs...)
			cmd.Stdin = strings.NewReader(wrapper + py)
			cmd.Dir = f.home
			cmd.Env = f.env("")
			out, err := cmd.CombinedOutput()
			if wantErr != "" {
				if err == nil || !bytes.Contains(out, []byte(wantErr)) {
					t.Fatalf("want %s, got %v: %s", wantErr, err, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("quota-capped dry-run failed: %v\n%s", err, out)
			}
			var report gateReport
			if json.Unmarshal(out, &report) != nil || !report.OK || report.Phase != "rehearsed" {
				t.Fatalf("invalid quota-capped report: %s", out)
			}
		}
		t.Run("empty-dir-metadata-block", func(t *testing.T) {
			f := newGateFixture(t, bin, false)
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if err := os.Remove(f.telem + suffix); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			dir := filepath.Dir(f.telem)
			dirBlocks := allocBytes(dir)
			if dirBlocks <= 0 || dirBlocks >= quota {
				t.Fatalf("unexpected directory allocation: %d", dirBlocks)
			}
			// The 20 MiB project quota already charges the directory block even
			// when no telemetry file exists yet.
			run(t, f, quota-dirBlocks, "")
		})
		t.Run("populated-non-page-aligned", func(t *testing.T) {
			f := newGateFixture(t, bin, false)
			before, err := os.Stat(f.telem)
			must(t, err)
			// Force a non-page-aligned telemetry image; SQLite tolerates trailing
			// bytes, while the kernel charges the final partial 4 KiB block.
			file, err := os.OpenFile(f.telem, os.O_WRONLY|os.O_APPEND, 0)
			must(t, err)
			_, err = file.Write(make([]byte, 100))
			must(t, err)
			must(t, file.Close())
			after, err := os.Stat(f.telem)
			must(t, err)
			if after.Size() == before.Size() || after.Size()%4096 == 0 {
				t.Fatalf("telemetry file is still page aligned: %d", after.Size())
			}
			fileAlloc, rounded := allocBytes(f.telem), (after.Size()+4095)/4096*4096
			if fileAlloc != rounded || fileAlloc <= after.Size() {
				t.Fatalf("unexpected allocated bytes: size=%d alloc=%d rounded=%d", after.Size(), fileAlloc, rounded)
			}
			total := telemetryAllocated(filepath.Dir(f.telem), f.telem)
			if total <= allocBytes(filepath.Dir(f.telem))+after.Size() {
				t.Fatalf("mock did not account block rounding: total=%d", total)
			}
			// With reserve_bytes > 0 the telemetry check must still pass (no
			// reserve added to a hard cap), while other roots enforce reserve.
			run(t, f, quota-total, "")
		})
		t.Run("genuine-shortage", func(t *testing.T) {
			f := newGateFixture(t, bin, false)
			total := telemetryAllocated(filepath.Dir(f.telem), f.telem)
			run(t, f, quota-total-1, "INSUFFICIENT_SPACE")
		})
	})
	t.Run("overlapping-roots-two-way", func(t *testing.T) {
		roles := []string{"book", "telemetry", "backup", "state"}
		for _, child := range roles {
			for _, parent := range roles {
				if child == parent {
					continue
				}
				t.Run(child+"-in-"+parent, func(t *testing.T) {
					root := t.TempDir()
					must(t, os.Chmod(root, 0700))
					paths := map[string]string{
						"book":      filepath.Join(root, "book"),
						"telemetry": filepath.Join(root, "telemetry"),
						"backup":    filepath.Join(root, "backup"),
						"state":     filepath.Join(root, "state"),
					}
					for _, role := range roles {
						must(t, os.Mkdir(paths[role], 0700))
					}
					nested := filepath.Join(paths[parent], "nested")
					must(t, os.Mkdir(nested, 0700))
					paths[child] = nested
					cmd := exec.CommandContext(t.Context(), filepath.Join(bin, "book-cutover.sh"), "--dry-run",
						"--book", filepath.Join(paths["book"], "book.db"),
						"--telemetry", filepath.Join(paths["telemetry"], "telemetry.db"),
						"--backup-dir", paths["backup"], "--state-dir", paths["state"],
						"--generation", strings.Repeat("a", 64),
						"--dfc", filepath.Join(bin, "dfc"), "--probe", filepath.Join(bin, "probe"),
						"--systemctl", filepath.Join(bin, "systemctl"))
					cmd.Dir = root
					cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + root}
					out, err := cmd.CombinedOutput()
					if err == nil || !bytes.Contains(out, []byte("OVERLAPPING_ROOTS")) {
						t.Fatalf("want OVERLAPPING_ROOTS, got %v: %s", err, out)
					}
				})
			}
		}
	})
}

func TestBookVerifyLiveWALAndServiceUnit(t *testing.T) {
	unit := string(readFile(t, "systemd/df-book-verify.service"))
	var readWrite []string
	for _, line := range strings.Split(unit, "\n") {
		if value, ok := strings.CutPrefix(line, "ReadWritePaths="); ok {
			readWrite = append(readWrite, strings.Fields(value)...)
		}
	}
	for _, want := range []string{"%h/.local/state/df-book-gate", "%h/.local/state/df-book-gate/guard", "%h/.local/state/df-live"} {
		if !slices.Contains(readWrite, want) {
			t.Fatalf("df-book-verify.service ReadWritePaths missing %s: %v", want, readWrite)
		}
	}
	if strings.Contains(unit, "CapabilityBoundingSet") {
		t.Fatal("df-book-verify.service must not use root-only CapabilityBoundingSet")
	}
	if strings.Contains(unit, "|| :") || !strings.Contains(unit, "test -d") {
		t.Fatal("df-book-verify.service must not silently swallow quarantine latch errors")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "dfc")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/df3").CombinedOutput(); err != nil {
		t.Fatalf("build dfc: %v\n%s", err, out)
	}
	must(t, os.Chmod(bin, 0700))
	live := filepath.Join(dir, "live")
	must(t, os.Mkdir(live, 0700))
	dbPath := filepath.Join(live, "book.db")
	writer, err := book.Open(dbPath)
	must(t, err)
	defer writer.Close()
	must(t, writer.Change(0, "word", func(x *book.Tx) error {
		x.Put(book.Word{ID: "live-wal", Text: "uncheckpointed", At: x.At})
		return nil
	}))
	// Keep the writer connection open with active uncheckpointed WAL frames,
	// matching a live df-daemon process during nightly verification.
	wal, err := os.Stat(dbPath + "-wal")
	must(t, err)
	if wal.Size() <= 32 {
		t.Fatalf("expected active WAL frames, got %d bytes", wal.Size())
	}
	shm, err := os.Stat(dbPath + "-shm")
	must(t, err)
	if shm.Size() == 0 {
		t.Fatal("expected active WAL shm index")
	}
	cmd := exec.CommandContext(t.Context(), bin, "book", "verify", "--book", dbPath, "--json")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir}
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			out = append(out, ee.Stderr...)
		}
		t.Fatalf("dfc book verify on live WAL failed: %v\n%s", err, out)
	}
	var res struct {
		OK          bool   `json:"ok"`
		Format      int    `json:"format"`
		Seq         int    `json:"seq"`
		HeadSHA256  string `json:"head_sha256"`
		Proofs      int    `json:"proofs"`
		GreenProofs int    `json:"green_proofs"`
	}
	must(t, json.Unmarshal(out, &res))
	if !res.OK || res.Format != 1 || res.Seq != 1 || len(res.HeadSHA256) != 64 || res.Proofs != res.GreenProofs {
		t.Fatalf("invalid live WAL verification JSON: %s", out)
	}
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
