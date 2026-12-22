package cutover

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"df3/internal/book"
	_ "modernc.org/sqlite"
)

// Use the actual standalone schema and candidate Book verifier. Keep the
// installations, process and service inventories independent of the L1 host.
type itemsFixture struct {
	t                                       *testing.T
	home, client, state, remote, tools      string
	db, book, key, pending, registry, audit string
	reporter, head, fault                   string
}

// The historical DDL is private to workitems. Reuse it without copying a
// second schema or invoking a host-routed command to build a test database.
func itemsDDL(t *testing.T) string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "../../internal/workitems/store.go", nil, parser.SkipObjectResolution)
	must(t, err)
	for n := range ast.Preorder(file) {
		v, ok := n.(*ast.ValueSpec)
		if ok && len(v.Names) == 1 && v.Names[0].Name == "schema" {
			ddl, err := strconv.Unquote(v.Values[0].(*ast.BasicLit).Value)
			must(t, err)
			return ddl
		}
	}
	t.Fatal("missing legacy schema")
	return ""
}

func (f *itemsFixture) execute(sqlText string) {
	f.t.Helper()
	db, err := sql.Open("sqlite", f.db)
	must(f.t, err)
	_, err = db.Exec(sqlText)
	must(f.t, db.Close())
	must(f.t, err)
}

func itemsTools(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, "dfc"), "../../cmd/df3").CombinedOutput(); err != nil {
		t.Fatalf("build dfc: %v\n%s", err, out)
	}
	must(t, os.Chmod(filepath.Join(dir, "dfc"), 0700))
	must(t, os.WriteFile(filepath.Join(dir, "systemctl"), []byte(`#!/bin/sh
set -eu
[ "$1" = --user ]
case "$2" in
  list-unit-files)
    [ "$FAULT" != inventory ] || exit 1
    echo 'other.service enabled enabled'
    if [ "$FAULT" = disabled ]; then echo 'df-items.path disabled disabled'; fi
    if [ "$FAULT" = envcat ]; then echo 'old@.service enabled enabled'; fi ;;
  list-units)
    echo 'other.service loaded active running'
    if [ "$FAULT" = failed ]; then echo 'df-items.service loaded failed failed'; fi ;;
  list-timers)
    if [ "$FAULT" = timer ]; then echo 'df-items-reminders.timer'; fi ;;
  show)
    if [ "$FAULT" = partial ]; then exit 0; fi
    if [ "$FAULT" = wrongunit ]; then echo 'Id=different.service'; else echo 'Id=other.service'; fi
    echo 'LoadState=loaded'
    if [ "$FAULT" = consumer ]; then echo 'ExecStart=/bin/df-items list --due-waiting'; fi
    if [ "$FAULT" = alias ]; then echo 'Triggers=df-items.path'; fi
    case "$*" in
      *,Environment,*)
        if [ "$FAULT" = env ]; then echo 'Environment=DF_ITEMS_BIN=/tmp/df-items'; fi
        if [ "$FAULT" = envdb ]; then echo 'Environment=WORK_ITEMS_DB=/tmp/work-items.db'; fi ;;
    esac ;;
  cat)
    if [ "$FAULT" = envcat ]; then echo 'Environment=WORK_ITEMS_DB=/tmp/work-items.db'; fi ;;
  *) exit 90 ;;
esac
`), 0700))
	must(t, os.WriteFile(filepath.Join(dir, "ps"), []byte(`#!/bin/sh
set -eu
[ "$*" = "-ww -u $(id -u) -o comm=,args=" ]
case "$FAULT" in
  process) echo 'df-items /bin/df-items list' ;;
  caller) echo 'wrapper runner --item-id=1' ;;
  quoted) echo 'sh -c "df-items list"' ;;
  quotedexec) echo 'sh -c "exec df-items"' ;;
  sqlite) echo "python3 -c 'sqlite3.connect(\"work-items.db\")'" ;;
  uri) echo 'file:///tmp/work-items.db?mode=rw' ;;
  flagquoted) echo 'wrapper runner "--item-id=1"' ;;
  similar) printf 'wrapper /usr/bin/df-items-helper\nwrapper /tmp/my-work-items.db.backup\nunrelated /bin/other\n' ;;
  installchange)
    n=0
    [ ! -f "$HOME/ps-count" ] || n=$(cat "$HOME/ps-count")
    n=$((n + 1))
    echo "$n" > "$HOME/ps-count"
    if [ "$n" = 2 ]; then printf '#!/bin/sh\nexit 0\n' > "$HOME/.local/bin/df-items"; fi
    echo 'unrelated /bin/other' ;;
  empty) exit 0 ;;
  *) echo 'unrelated /bin/other' ;;
esac
`), 0700))
	must(t, os.WriteFile(filepath.Join(dir, "crontab"), []byte(`#!/bin/sh
set -eu
[ "$1" = -l ]
case "$FAULT" in
  cron) echo '* * * * * df-items list' ;;
  broken) exit 1 ;;
  *) echo 'no crontab for fixture' >&2; exit 1 ;;
esac
`), 0700))
	return dir
}

func newItemsFixture(t *testing.T, tools string) *itemsFixture {
	t.Helper()
	f := &itemsFixture{t: t, home: t.TempDir(), client: t.TempDir(), tools: tools}
	f.state, f.remote = f.home+"/private", f.client+"/private"
	f.db, f.book = f.home+"/.local/state/darkfactory/work-items.db", f.home+"/ledger/book.db"
	f.key = f.home + "/offline/key"
	herdr := f.client + "/.local/state/herdr-core"
	f.pending, f.registry, f.audit = herdr+"/pending-escalations.json", herdr+"/worker-registry.json", f.remote+"/track-audit.json"
	for _, dir := range []string{f.state, f.remote, herdr, filepath.Dir(f.db), filepath.Dir(f.key)} {
		must(t, os.MkdirAll(dir, 0700))
	}
	for _, home := range []string{f.home, f.client} {
		must(t, os.MkdirAll(home+"/.local/bin", 0700))
		must(t, os.WriteFile(home+"/.local/bin/df-items", []byte("#!/bin/sh\n: > \"$HOME/old-call\"\nexit 1\n"), 0700))
	}
	must(t, os.WriteFile(f.client+"/.local/bin/hc-space", []byte("#!/usr/bin/python3\n# --item-id\ndef flush(state_dir):\n    return tracker.flush(worker_state_dir(state_dir))\n"), 0700))
	must(t, os.WriteFile(f.client+"/.local/bin/track-hook.py", readFile(t, "../../../ops/herdr/track-hook.py"), 0700))
	key := make([]byte, 32)
	_, err := rand.Read(key)
	must(t, err)
	must(t, os.WriteFile(f.key, key, 0600))
	must(t, os.WriteFile(f.db, nil, 0600))
	f.execute(`PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON;` + itemsDDL(t) + `
WITH records(id,status) AS (VALUES (1,'open'),(2,'waiting'),(3,'needs_you'),(4,'in_progress'),(5,'cancelled'),(6,'done'))
INSERT INTO items(id,project,title,done_means,status,version,created_utc,updated_utc)
 SELECT id,'lab','private-input '||status,'complete',status,2,'2026-01-01','2026-01-02' FROM records;
INSERT INTO item_links(item_id,kind,ref,created_utc) VALUES (1,'artifact_path','private-input/report','2026-01-02');
INSERT INTO item_events(item_id,actor,event_kind,payload_json,created_utc) SELECT id,'df-items','add','{}',created_utc FROM items;
INSERT INTO idempotency_keys VALUES ('circuit:previous','set','digest','{"id":3,"status":"needs_you"}','2026-01-02');`)
	must(t, os.WriteFile(herdr+"/worker-registry.lock", nil, 0600))
	writeJSON(t, f.audit, map[string]any{"ok": true, "projects": 10, "issues": map[string]any{}, "starts": 11, "terminals": 11, "book_starts": 11, "book_terminals": 11, "active": 0,
		"queue":     map[string]int{"pending": 0, "reserved": 0, "oldest_age_ms": 0, "gaps": 0, "circuits": 0},
		"producers": map[string]int{"wrapper": 1, "registry": 10, "recovered": 1, "continuations": 1}})
	target := strings.Repeat("e", 64)
	writeJSON(t, f.registry, map[string]any{"schema": 1, "chains": map[string]any{"item:1": map[string]any{"circuit_broken": true}},
		"workers": map[string]any{"w3": map[string]any{"worker_id": "w3", "item_id": 1, "process_liveness": "exited_confirmed", "retry_counted": true, "infra_retry_count": 3,
			"track": map[string]any{"target": target, "start": map[string]string{"id": fmt.Sprintf("%032x", 3), "project": "lab"}, "finish": map[string]string{"status": "infra_failed"}}}}})
	c := map[string]any{"id": strings.Repeat("a", 32), "project": "lab", "attempts": 3, "track_id": fmt.Sprintf("%032x", 3)}
	wire, err := json.Marshal(map[string]any{"version": 1, "phase": "circuit", "record": c,
		"reporter_id": "test", "attestation": strings.Repeat("a", 64)})
	must(t, err)
	writeJSON(t, f.pending, map[string]any{"escalations": map[string]any{"esc:w3": map[string]any{"worker_id": "w3", "escalation_id": "esc:w3", "status": "delivered", "item_id": 1, "circuit": c, "target": target, "wire": string(wire)}}})
	return f
}

func (f *itemsFixture) invoke(mode, want string, extra ...string) map[string]any {
	f.t.Helper()
	home, state := f.home, f.state
	if mode == "reporter" || mode == "retire-client" {
		home, state = f.client, f.remote
	}
	args := []string{"items-retire.sh", "--" + mode, "--state-dir", state, "--dfc", f.tools + "/dfc",
		"--systemctl", f.tools + "/systemctl", "--crontab", f.tools + "/crontab", "--ps", f.tools + "/ps", "--key-file", f.key}
	if mode == "check" || mode == "retire" {
		args = append(args, "--book", f.book, "--book-head", f.head, "--reporter-sha256", f.reporter)
	}
	if mode == "reporter" {
		launcher := readFile(f.t, f.client+"/.local/bin/hc-space")
		args = append(args, "--pin", fmt.Sprintf("%x", sha256.Sum256(launcher)))
	}
	cmd := exec.CommandContext(f.t.Context(), "bash", append(args, extra...)...)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "FAULT=" + f.fault}
	out, err := cmd.CombinedOutput()
	if bytes.Contains(out, []byte("private-input")) || bytes.Contains(out, []byte(home)) || bytes.Contains(out, []byte("Traceback")) {
		f.t.Fatal("private diagnostic")
	}
	if want != "" {
		if err == nil || !strings.Contains(string(out), "ITEMS_RETIRE: "+want) {
			f.t.Fatalf("%s: want refusal %s, got %v: %s", mode, want, err, out)
		}
		return nil
	}
	var result map[string]any
	if err != nil || json.Unmarshal(out, &result) != nil || result["ok"] != true || result["phase"] != mode {
		f.t.Fatalf("%s: %v: %s", mode, err, out)
	}
	return result
}

func (f *itemsFixture) handoff() {
	f.t.Helper()
	f.reporter = f.invoke("reporter", "")["reporter_sha256"].(string)
	raw := readFile(f.t, f.remote+"/reporter.json")
	if f.reporter != fmt.Sprintf("%x", sha256.Sum256(raw)) || bytes.Contains(raw, []byte("wire")) {
		f.t.Fatal("invalid reporter receipt")
	}
	must(f.t, os.WriteFile(f.state+"/reporter.json", raw, 0600))
}

func (f *itemsFixture) seedBook(fault string) {
	t := f.t
	t.Helper()
	if result := f.invoke("export", ""); result["open"] != float64(4) {
		t.Fatal("missing active status")
	}
	index := readObject(t, f.state+"/export.json")["items"].(map[string]any)
	b, err := book.Open(f.book)
	must(t, err)
	defer func() {
		b.Close()
		verified, err := book.Verify(f.book)
		must(t, err)
		f.head = verified.HeadSHA256
	}()
	must(t, b.Change(1, "project", func(tx *book.Tx) error {
		tx.Put(book.Project{ID: "lab"})
		tx.Put(book.Project{ID: "other"})
		return nil
	}))
	for i := 1; i <= 4; i++ {
		id := fmt.Sprint(i)
		marker := index[id].(map[string]any)["marker"].(string)
		must(t, b.Change(0, "intake", func(tx *book.Tx) error {
			project := "lab"
			if i == 1 {
				switch fault {
				case "missing":
					return nil
				case "wrong":
					project = "other"
				case "duplicate":
					if _, err := tx.Intake(project, "other", marker, "another", 3); err != nil {
						return err
					}
				}
			}
			if i == 3 {
				task := book.Task{ID: "T1", Project: project, SHA: strings.Repeat("c", 40)}
				tx.Put(task)
				if err := tx.Ask(task, "decision", "Check\n"+marker, false); err != nil {
					return err
				}
				if fault == "stale" {
					task.SHA = strings.Repeat("b", 40)
					tx.Put(task)
				}
				return nil
			}
			r, err := tx.Intake(project, "Migrated", "Done\n"+marker, "import:"+id, 3)
			if i == 2 && fault == "closed" {
				r.Closed, r.Status = tx.At, "done"
				tx.Put(r)
			}
			return err
		}))
	}
	parent := ""
	for i := 1; i <= 3; i++ {
		r := book.TrackRun{ID: fmt.Sprintf("%032x", i), ParentID: parent, Project: "lab", Kind: "research", Provider: "none", Family: "none", Model: "none", Start: int64(i * 100)}
		must(t, b.Change(0, "track_start", func(tx *book.Tx) error {
			_, _, err := tx.StartTrack(r, strings.Repeat("d", 64))
			return err
		}))
		r.Status, r.SummaryCode, r.End, r.DurationMS = "infra_failed", "launch_failed", r.Start+50, 50
		if fault == "chain" && i == 2 {
			r.Status, r.SummaryCode = "unknown", "lost"
		}
		must(t, b.Change(0, "track_finish", func(tx *book.Tx) error {
			_, _, err := tx.FinishTrack(r, strings.Repeat("e", 64))
			return err
		}))
		parent = r.ID
	}
	if fault == "missing-signal" {
		return
	}
	must(t, b.Change(0, "circuit", func(tx *book.Tx) error {
		tx.Put(book.Signal{ID: "circuit:" + strings.Repeat("a", 32), Kind: "circuit", Ref: parent, At: tx.At})
		if fault == "duplicate-signal" {
			tx.Put(book.Signal{ID: "circuit:" + strings.Repeat("b", 32), Kind: "circuit", Ref: parent, At: tx.At})
		}
		return nil
	}))
	if fault == "ack" || fault == "wrong-ack" {
		must(t, b.Change(0, "circuit_ack", func(tx *book.Tx) error {
			id := strings.Repeat("a", 32)
			ref := "circuit:" + id
			if fault == "wrong-ack" {
				ref = "unlinked"
			}
			tx.Put(book.Signal{ID: "circuit_ack:" + id, Kind: "circuit_ack", Ref: ref, At: tx.At})
			return nil
		}))
	}
}

func itemsMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	st, err := os.Lstat(path)
	must(t, err)
	if st.Mode() != want {
		t.Fatalf("mode %o, want %o", st.Mode(), want)
	}
}

func (f *itemsFixture) untouched() {
	f.t.Helper()
	for _, home := range []string{f.home, f.client} {
		itemsMode(f.t, home+"/.local/bin/df-items", 0700)
		if _, err := os.Lstat(home + "/old-call"); !os.IsNotExist(err) {
			f.t.Fatal("called old CLI")
		}
	}
	itemsMode(f.t, f.db, 0600)
}

func TestItemsRetire(t *testing.T) {
	tools := itemsTools(t)
	t.Run("inventory", func(t *testing.T) { testItemsInventory(t, tools) })
	t.Run("drain", func(t *testing.T) { testItemsDrain(t, tools) })
	t.Run("legacy", func(t *testing.T) { testItemsLegacyEvidence(t, tools) })
	t.Run("install fences", func(t *testing.T) { testItemsInstallFences(t, tools) })
	t.Run("archive fences", func(t *testing.T) { testItemsArchiveFences(t, tools) })
	t.Run("two installations and independent restore", func(t *testing.T) {
		f := newItemsFixture(t, tools)
		f.seedBook("")
		db, ledger, pending := readFile(t, f.db), readFile(t, f.book), readFile(t, f.pending)
		f.handoff()
		f.handoff()
		plan := f.invoke("check", "")
		pin := plan["pin"].(string)
		if plan["mapped"] != float64(4) || f.invoke("check", "")["pin"] != pin {
			t.Fatal("non-idempotent plan")
		}
		archive := f.state + "/work-items.archive"
		itemsMode(t, archive, 0400)
		sealed := readFile(t, archive)
		for _, text := range [][]byte{[]byte("private-input"), []byte("SQLite format"), readFile(t, f.key)} {
			if bytes.Contains(sealed, text) {
				t.Fatal("plaintext archive")
			}
		}
		f.invoke("retire", "PIN_REQUIRED")
		f.invoke("retire", "PLAN_CHANGED", "--pin", strings.Repeat("f", 64))
		f.untouched()
		receipt := f.invoke("retire", "", "--pin", pin)["pin"].(string)
		f.invoke("retire", "", "--pin", pin)
		must(t, os.WriteFile(f.remote+"/retired.json", readFile(t, f.state+"/retired.json"), 0600))
		f.invoke("retire-client", "RETIRED_PIN", "--pin", pin)
		must(t, os.WriteFile(f.pending, bytes.Replace(pending, []byte("delivered"), []byte("pending"), 1), 0600))
		f.invoke("retire-client", "ESCALATION_NOT_DRAINED", "--pin", receipt)
		itemsMode(t, f.client+"/.local/bin/df-items", 0700)
		must(t, os.WriteFile(f.pending, pending, 0600))
		f.invoke("retire-client", "", "--pin", receipt)
		f.invoke("retire-client", "", "--pin", receipt)
		for _, home := range []string{f.home, f.client} {
			if _, err := os.Lstat(home + "/.local/bin/df-items"); !os.IsNotExist(err) {
				t.Fatal("writer still installed")
			}
			itemsMode(t, home+"/private/df-items.retired", 0400)
		}
		itemsMode(t, f.db, 0400)
		restored := t.TempDir()
		must(t, os.Chmod(restored, 0700))
		f.invoke("restore", "ARCHIVE_PIN", "--restore-dir", restored, "--pin", pin)
		f.invoke("restore", "", "--restore-dir", restored, "--pin", plan["archive"].(string))
		f.invoke("restore", "RESTORE_NOT_EMPTY", "--restore-dir", restored, "--pin", plan["archive"].(string))
		itemsMode(t, restored+"/historical.db", 0400)
		itemsMode(t, restored+"/mapping.json", 0400)
		mapping := readObject(t, restored+"/mapping.json")["items"].(map[string]any)
		if len(mapping) != 4 || mapping["3"].(map[string]any)["kind"] != "Questions" || len(mapping["1"].(map[string]any)["links"].([]any)) != 1 {
			t.Fatal("lost question or link")
		}
		for path, original := range map[string][]byte{f.db: db, restored + "/historical.db": db, f.book: ledger, f.pending: pending, archive: sealed} {
			if !bytes.Equal(readFile(t, path), original) {
				t.Fatal("evidence changed")
			}
		}
	})
	for fault, code := range map[string]string{
		"wrong": "PROJECT_MISMATCH", "duplicate": "DUPLICATE_TARGET", "missing": "MISSING_MAPPING",
		"closed": "CLOSED_REQUEST", "stale": "STALE_QUESTION", "missing-signal": "CIRCUIT_NOT_IN_BOOK",
		"duplicate-signal": "DUPLICATE_CIRCUIT", "chain": "INVALID_FAILURE_CHAIN", "wrong-ack": "UNLINKED_ACK", "ack": "",
	} {
		t.Run(fault, func(t *testing.T) {
			f := newItemsFixture(t, tools)
			f.seedBook(fault)
			f.handoff()
			f.invoke("check", code)
			f.untouched()
		})
	}
}

func testItemsInventory(t *testing.T, tools string) {
	f := newItemsFixture(t, tools)
	for fault, code := range map[string]string{
		"inventory": "INVENTORY_OR_VERIFY_FAILED", "partial": "INCOMPLETE_INVENTORY", "disabled": "UNIT_OR_TIMER",
		"failed": "UNIT_OR_TIMER", "timer": "UNIT_OR_TIMER", "alias": "UNIT_OR_TIMER", "consumer": "UNIT_OR_TIMER",
		"cron": "CRON_CONSUMER", "broken": "INVENTORY_OR_VERIFY_FAILED", "empty": "INCOMPLETE_INVENTORY",
		"process": "RUNNING_CONSUMER", "caller": "RUNNING_CONSUMER", "wrongunit": "INCOMPLETE_INVENTORY",
		"env": "UNIT_OR_TIMER", "envdb": "UNIT_OR_TIMER", "envcat": "UNIT_OR_TIMER",
		"quoted": "RUNNING_CONSUMER", "quotedexec": "RUNNING_CONSUMER", "sqlite": "RUNNING_CONSUMER",
		"uri": "RUNNING_CONSUMER", "flagquoted": "RUNNING_CONSUMER",
	} {
		f.fault = fault
		f.invoke("reporter", code)
	}
	f.fault = ""
	saved := f.remote + "/df-items.retired"
	must(t, os.WriteFile(saved, []byte("#!/bin/sh\n"), 0400))
	f.invoke("reporter", "INSTALL_CONFLICT")
	must(t, os.Remove(saved))
	alias := f.client + "/.local/bin/old-reader"
	must(t, os.Symlink("df-items", alias))
	f.invoke("reporter", "INSTALL_ALIAS")
	must(t, os.Rename(alias, f.client+"/uninstalled"))
	external := filepath.Join(t.TempDir(), "df-items")
	must(t, os.WriteFile(external, []byte("#!/bin/sh\nexit 0\n"), 0700))
	extAlias := f.client + "/.local/bin/external-reader"
	must(t, os.Symlink(external, extAlias))
	f.invoke("reporter", "INSTALL_ALIAS")
	must(t, os.Remove(extAlias))
	watch := f.client + "/.local/bin/night-watchdog"
	must(t, os.WriteFile(watch, []byte("#!/bin/sh\ndf-items list --due-waiting\n"), 0700))
	f.invoke("reporter", "INSTALLED_CONSUMER")
	must(t, os.WriteFile(watch, []byte("#!/bin/sh\nexit 0\n"), 0700))
	must(t, os.WriteFile(f.client+"/.local/bin/dfc", []byte("#!/bin/sh\nexit 0\n"), 0700))
	must(t, os.Symlink("dfc", f.client+"/.local/bin/df3"))
	f.fault = "similar"
	f.invoke("reporter", "")
	f.fault = ""
	must(t, os.WriteFile(f.client+"/.local/bin/track-hook.py", []byte("#!/bin/sh\nexit 0\n"), 0700))
	f.invoke("reporter", "OLD_ADAPTER")
	f.untouched()
}

func testItemsInstallFences(t *testing.T, tools string) {
	f := newItemsFixture(t, tools)
	f.seedBook("")
	f.handoff()
	launcher := f.home + "/.local/bin/hc-space"
	must(t, os.WriteFile(launcher, []byte("#!/usr/bin/python3\n# --item-id\ndef flush(state_dir):\n    return tracker.flush(worker_state_dir(state_dir))\n"), 0700))
	f.invoke("check", "INSTALLED_CONSUMER")
	must(t, os.Remove(launcher))
	plan := f.invoke("check", "")
	f.fault = "installchange"
	f.invoke("retire", "INSTALL_CHANGED", "--pin", plan["pin"].(string))
	f.fault = ""
}

func testItemsDrain(t *testing.T, tools string) {
	f := newItemsFixture(t, tools)
	original := readFile(t, f.pending)
	for _, tc := range []struct{ from, to, code string }{
		{`"status":"delivered"`, `"status":"pending"`, "ESCALATION_NOT_DRAINED"},
		{`"status":"delivered"`, `"status":"unknown"`, "ESCALATION_NOT_DRAINED"},
		{`"status":"delivered"`, `"status":"delivered","track_gap":"gap"`, "ESCALATION_NOT_DRAINED"},
		{`"attempts":3`, `"attempts":2`, "INVALID_CIRCUIT"},
		{`\"phase\":\"circuit\"`, `\"phase\":\"other\"`, "CIRCUIT_CHANGED"},
		{`"item_id":1`, `"item_id":2`, "WORKER_MISMATCH"},
		{`"item_id":1`, `"item_id":1,"item_id":1`, "DUPLICATE_KEY"},
	} {
		data := bytes.Replace(original, []byte(tc.from), []byte(tc.to), 1)
		must(t, os.WriteFile(f.pending, data, 0600))
		f.invoke("reporter", tc.code)
		if !bytes.Equal(data, readFile(t, f.pending)) {
			t.Fatal("rewrote the outbox")
		}
	}
	must(t, os.WriteFile(f.pending, original, 0600))
	registry := readFile(t, f.registry)
	must(t, os.WriteFile(f.registry, bytes.Replace(registry, []byte("exited_confirmed"), []byte("live"), 1), 0600))
	f.invoke("reporter", "LIVE_ITEM_CHAIN")
	must(t, os.WriteFile(f.registry, bytes.Replace(registry, []byte("item:1"), []byte("item:2"), 1), 0600))
	f.invoke("reporter", "UNRESOLVED_CHAIN")
	must(t, os.WriteFile(f.registry, registry, 0600))
	past := time.Now().Add(-10 * time.Minute)
	must(t, os.Chtimes(f.audit, past, past))
	f.invoke("reporter", "STALE_AUDIT")
	must(t, os.Chtimes(f.audit, time.Now(), time.Now()))
	must(t, os.Chmod(f.pending, 0644))
	f.invoke("reporter", "UNSAFE_PATH")
	f.untouched()
}

func testItemsLegacyEvidence(t *testing.T, tools string) {
	for _, id := range []int{3, 4} {
		f := newItemsFixture(t, tools)
		f.seedBook("")
		pending := readObject(t, f.pending)
		pending["escalations"].(map[string]any)["esc:previous"] = map[string]any{
			"worker_id": "previous", "item_id": id, "escalation_id": "esc:previous", "idempotency_key": "circuit:previous", "status": "delivered",
		}
		writeJSON(t, f.pending, pending)
		f.handoff()
		if id == 3 {
			f.invoke("check", "")
		} else {
			f.invoke("check", "UNPROVEN_LEGACY")
		}
		f.untouched()
	}
}

func testItemsArchiveFences(t *testing.T, tools string) {
	f := newItemsFixture(t, tools)
	reader, err := os.Open(f.db)
	must(t, err)
	f.invoke("export", "DATABASE_BUSY")
	must(t, reader.Close())
	must(t, os.WriteFile(f.db+"-wal", []byte("uncheckpointed"), 0600))
	f.invoke("export", "UNCLOSED_DATABASE")
	must(t, os.Rename(f.db+"-wal", f.home+"/sidecar"))
	f.seedBook("")
	f.handoff()
	approvedHead, approvedReporter := f.head, f.reporter
	f.reporter = strings.Repeat("0", 64)
	f.invoke("check", "REPORTER_PIN")
	f.reporter = approvedReporter
	f.head = strings.Repeat("0", 64)
	f.invoke("check", "BOOK_VERIFY_DIFF")
	f.head = approvedHead
	must(t, os.Chmod(f.key, 0644))
	f.invoke("check", "UNSAFE_PATH")
	must(t, os.Chmod(f.key, 0600))
	pin := f.invoke("check", "")["pin"].(string)
	f.fault = "timer"
	f.invoke("retire", "UNIT_OR_TIMER", "--pin", pin)
	f.fault = ""
	key := readFile(t, f.key)
	must(t, os.Rename(f.key, f.key+".saved"))
	must(t, os.Symlink(f.key+".saved", f.key))
	f.invoke("retire", "UNSAFE_PATH", "--pin", pin)
	must(t, os.Rename(f.key+".saved", f.key))
	must(t, os.WriteFile(f.key, make([]byte, 32), 0600))
	f.invoke("retire", "INVALID_OR_UNAVAILABLE_EVIDENCE", "--pin", pin)
	must(t, os.WriteFile(f.key, key, 0600))
	archive := f.state + "/work-items.archive"
	sealed := readFile(t, archive)
	sealed[len(sealed)-1] ^= 1
	must(t, os.Chmod(archive, 0600))
	must(t, os.WriteFile(archive, sealed, 0600))
	must(t, os.Chmod(archive, 0400))
	f.invoke("retire", "INVALID_OR_UNAVAILABLE_EVIDENCE", "--pin", pin)
	if !bytes.Equal(sealed, readFile(t, archive)) {
		t.Fatal("replaced damaged archive")
	}
	f.execute(`INSERT INTO item_links(item_id,kind,ref,created_utc) VALUES (1,'hc_worker','another','2026-01-03')`)
	f.invoke("retire", "EXPORT_CHANGED", "--pin", pin)
	f.untouched()
}
