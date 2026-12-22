package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"df3/internal/book"
	"df3/internal/tracking"
)

const (
	cliTrackID     = "a123456789abcdef0123456789abcdef"
	cliTrackStart  = `{"id":"` + cliTrackID + `","project":"demo","kind":"experiment","provider":"none","family":"none","model":"none","start_ms":123}`
	cliTrackFinish = `{"id":"` + cliTrackID + `","project":"demo","end_ms":125,"duration_ms":2,"status":"failed","exit":42,"summary_code":"nonzero"}`
)

func trackFixture(t *testing.T) (db, fleet string) {
	t.Helper()
	dir := t.TempDir()
	db, fleet = filepath.Join(dir, "private", "book.db"), filepath.Join(dir, "fleet.yaml")
	b, err := book.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Change(1, "enroll", func(tx *book.Tx) error { tx.Put(book.Project{ID: "demo", Name: "demo"}); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fleet, []byte("projects:\n  - project: demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return db, fleet
}

func trackFlags(phase string, target ...string) []string {
	return append([]string{phase, "--write", "--json", "--project", "demo", "--input", "-"}, target...)
}

func trackCLI(t *testing.T, args []string, in io.Reader) (string, string, error) {
	t.Helper()
	var out, diag bytes.Buffer
	err := runTrack(t.Context(), args, in, &out, &diag)
	return out.String(), diag.String(), err
}

type trackNoRead struct{ t *testing.T }

func (r trackNoRead) Read([]byte) (int, error) {
	r.t.Fatal("read stdin before target/flag admission")
	return 0, io.EOF
}

func TestTrackStrictTargetsBeforeStdin(t *testing.T) {
	db, fleet := trackFixture(t)
	local := []string{"--book", db, "--fleet", fleet}
	good := trackFlags("start", local...)
	missing := filepath.Join(t.TempDir(), "missing", "book.db")
	private := filepath.Join(t.TempDir(), "bad")
	if err := os.WriteFile(private, []byte("projects: []"), 0644); err != nil {
		t.Fatal(err)
	}
	duplicate := filepath.Join(t.TempDir(), "fleet")
	if err := os.WriteFile(duplicate, []byte("projects: [{project: demo}, {project: demo}]"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		nil, {"run", "--", "sh", "-c", "false"}, trackFlags("execute", local...), trackFlags("start"),
		trackFlags("finish", "--book", db), trackFlags("start", "--fleet", fleet), trackFlags("start", "--bridge", "http://127.0.0.1:80"),
		trackFlags("start", "--track-key-file", fleet), trackFlags("start", "--bridge", "http://127.0.0.1:80", "--track-key-file", fleet),
		trackFlags("start", "--book", missing, "--fleet", fleet), trackFlags("start", "--book", db, "--fleet", private), trackFlags("start", "--book", db, "--fleet", duplicate),
		append(slices.Clone(good), "--bridge", "http://127.0.0.1:80", "--track-key-file", fleet),
		append(slices.Clone(good), "--bridge", "http://127.0.0.1:80"), append(slices.Clone(good), "--track-key-file", fleet),
		append(slices.Clone(good), "--project", "demo"), append(slices.Clone(good), "--json"), append(slices.Clone(good), "--write=false"),
		append(slices.Clone(good), "--input=-"), append(slices.Clone(good), "--spool-dir="), append(slices.Clone(good), "--spool-dir"),
		append(slices.Clone(good), "--exec", "false"), append(slices.Clone(good), "--", "false"), append(slices.Clone(good), "--"),
		append(slices.Clone(good), "--token", "private-marker"), append(slices.Clone(good), "--shell=private-marker"),
		slices.Delete(slices.Clone(good), 1, 2), slices.Delete(slices.Clone(good), 2, 3), slices.Delete(slices.Clone(good), 3, 5),
		slices.Replace(slices.Clone(good), 4, 5, "other"), slices.Replace(slices.Clone(good), 6, 7, "file"),
		trackFlags("flush", local...), {"flush", "--write", "--json", "--book", db, "--fleet", fleet},
		{"flush", "--spool-dir", t.TempDir(), "--input", "-", "--write", "--json", "--book", db, "--fleet", fleet},
	} {
		out, diag, err := trackCLI(t, args, trackNoRead{t})
		if err == nil || out != "" || !json.Valid([]byte(diag)) || strings.Contains(diag, "private-marker") || strings.Contains(diag, fleet) {
			t.Fatalf("target failure %v, output=%q diagnostic=%q", args, out, diag)
		}
	}
	if err := os.Link(fleet, fleet+"-alias"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := trackCLI(t, good, trackNoRead{t}); err == nil {
		t.Fatal("accepted linked fleet")
	}
	if _, err := os.Stat(filepath.Dir(missing)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("initialized a missing target")
	}
	if n := bookEventCount(t, db); n != 1 {
		t.Fatalf("events: %d", n)
	}
}

func TestTrackStrictRecordSchema(t *testing.T) {
	db, fleet := trackFixture(t)
	target := []string{"--book", db, "--fleet", fleet}
	mutate := func(body, old, repl string) string { return strings.Replace(body, old, repl, 1) }
	for phase, bodies := range map[string][]string{
		"start": {
			"", "null", "[]", "{}", "not-json", cliTrackStart + "{}", cliTrackStart + "\xff", cliTrackFinish,
			mutate(cliTrackStart, "id", "ID"), mutate(cliTrackStart, cliTrackID, strings.ToUpper(cliTrackID)),
			mutate(cliTrackStart, "experiment", ""), mutate(cliTrackStart, "demo", "foreign"), mutate(cliTrackStart, "experiment", "code"),
			mutate(cliTrackStart, ":123", ":0"), mutate(cliTrackStart, ":123", ":1.23e2"), mutate(cliTrackStart, ":123", ":253402300800000"),
			mutate(cliTrackStart, `"model":"none"`, `"model":null`), mutate(cliTrackStart, `"model":"none"`, `"model":"arbitrary"`),
			`{"parent_id":null,` + cliTrackStart[1:], `{"parent_id":"` + cliTrackID + `",` + cliTrackStart[1:],
			`{"id":"` + cliTrackID + `",` + cliTrackStart[1:], `{"\u0069d":"` + cliTrackID + `",` + cliTrackStart[1:],
			`{"project":"demo",` + cliTrackStart[1:], `{"exit":null,` + cliTrackStart[1:], `{"status":"running",` + cliTrackStart[1:],
			`{"command":"private-marker",` + cliTrackStart[1:], `{"decision":true,` + cliTrackStart[1:], `{"publish":true,` + cliTrackStart[1:],
			cliTrackStart + strings.Repeat(" ", tracking.MaxInput+1-len(cliTrackStart)),
		},
		"finish": {
			cliTrackStart, mutate(cliTrackFinish, `"exit":42,`, ""), mutate(cliTrackFinish, `"duration_ms":2,`, ""),
			mutate(cliTrackFinish, "42", "null"), mutate(cliTrackFinish, "42", "256"), mutate(cliTrackFinish, "42", "0"),
			mutate(cliTrackFinish, "failed", "running"), mutate(cliTrackFinish, "nonzero", "private-marker"),
			mutate(cliTrackFinish, `"duration_ms":2`, `"duration_ms":-1`), mutate(cliTrackFinish, `"duration_ms":2`, `"duration_ms":31622400001`),
			`{"usage_receipt":null,` + cliTrackFinish[1:], `{"usage_receipt":{"tokens_in":1},` + cliTrackFinish[1:],
			`{"usage_receipt":{},` + cliTrackFinish[1:], `{"cost_micro":99,` + cliTrackFinish[1:], `{"tokens_in":1,` + cliTrackFinish[1:],
			`{"artifact_sha256":"bad",` + cliTrackFinish[1:], `{"log_sha256":"` + strings.Repeat("A", 64) + `",` + cliTrackFinish[1:],
			`{"exit":null,` + cliTrackFinish[1:], `{"model":"none",` + cliTrackFinish[1:],
		},
	} {
		for i, body := range bodies {
			out, diag, err := trackCLI(t, trackFlags(phase, target...), strings.NewReader(body))
			if err == nil || out != "" || !strings.Contains(diag, "TRACK_INVALID") || strings.Contains(diag, "private-marker") {
				t.Fatalf("%s case %d: %q %q %v", phase, i, out, diag, err)
			}
		}
	}
	if _, err := os.Stat(db + ".track"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("spooled malformed record")
	}
	if n := bookEventCount(t, db); n != 1 {
		t.Fatalf("illegal writes: %d", n)
	}
}

func TestTrackHelpAndBoundedIO(t *testing.T) {
	var out bytes.Buffer
	if err := runWithOut(t.Context(), []string{"track", "--help"}, &out); err != nil || !strings.Contains(out.String(), "track flush") {
		t.Fatal("missing track help")
	}
	db, fleet := trackFixture(t)
	args := trackFlags("start", "--book", db, "--fleet", fleet)
	oversize := strings.NewReader(strings.Repeat(" ", tracking.MaxInput+32))
	for _, in := range []io.Reader{oversize, io.MultiReader(strings.NewReader(cliTrackStart), iotest.ErrReader(errors.New("private-marker")))} {
		out, diag, err := trackCLI(t, args, in)
		if err == nil || out != "" || strings.Contains(diag, "private-marker") || !strings.Contains(diag, "TRACK_INVALID") {
			t.Fatal("unsafe read failure")
		}
	}
	if oversize.Len() != 31 || bookEventCount(t, db) != 1 {
		t.Fatal("unbounded read or partial input committed")
	}
	var diag bytes.Buffer
	r, w := io.Pipe()
	r.Close()
	defer w.Close()
	if err := runTrack(t.Context(), args, strings.NewReader(cliTrackStart), w, &diag); err == nil || !json.Valid(diag.Bytes()) {
		t.Fatal("ignored output failure")
	}
	outText, _, err := trackCLI(t, args, strings.NewReader(cliTrackStart))
	if err != nil || !strings.Contains(outText, `"duplicate":true`) || bookEventCount(t, db) != 2 {
		t.Fatal("lost stdout caused duplicate event")
	}
}

func TestTrackLocalRoundTripOrderConflictAndFlush(t *testing.T) {
	db, fleet := trackFixture(t)
	target := []string{"--book", db, "--fleet", fleet}
	invoke := func(phase, body, status string, dup bool) {
		t.Helper()
		out, diag, err := trackCLI(t, trackFlags(phase, target...), strings.NewReader(body))
		want, _ := json.Marshal(tracking.Ack{ID: cliTrackID, Phase: phase, Status: status, Duplicate: dup})
		if err != nil || out != string(want)+"\n" {
			t.Fatalf("unexpected %s envelope: %s %s %v", phase, out, diag, err)
		}
		if status == "pending" && !strings.Contains(diag, "TRACK_ORDER") || status != "pending" && diag != "" {
			t.Fatalf("unexpected diagnostics: %s", diag)
		}
	}
	invoke("finish", cliTrackFinish, "pending", false)
	if n := bookEventCount(t, db); n != 1 {
		t.Fatal("terminal before start")
	}
	invoke("start", cliTrackStart+strings.Repeat(" ", tracking.MaxInput-len(cliTrackStart)), "running", false)
	if n := bookEventCount(t, db); n != 3 {
		t.Fatal("buffered finish was not drained")
	}
	invoke("start", cliTrackStart, "failed", true)
	invoke("finish", strings.Replace(cliTrackFinish, `"end_ms":125,"duration_ms":2`, `"duration_ms":2,"end_ms":125`, 1), "failed", true)
	b, err := book.OpenExisting(db)
	if err != nil {
		t.Fatal(err)
	}
	s, err := b.View(0)
	b.Close()
	if err != nil {
		t.Fatal(err)
	}
	r := s.TrackRuns[cliTrackID]
	if s.Seq != 3 || len(s.TrackRuns) != 1 || r.Exit == nil || *r.Exit != 42 || r.End != 125 || r.Start != 123 || r.Status != "failed" || len(r.PhaseDigests) != 2 {
		t.Fatal("incorrect Book outcome")
	}
	flush := append([]string{"flush", "--write", "--json", "--spool-dir", db + ".track"}, target...)
	var out bytes.Buffer
	if err := runWithOut(t.Context(), append([]string{"track"}, flush...), &out); err != nil || out.String() != `{"pending":0,"oldest_age_ms":0,"gaps":0}`+"\n" {
		t.Fatalf("flush: %s %v", out.String(), err)
	}
	_, diag, err := trackCLI(t, trackFlags("finish", target...), strings.NewReader(strings.Replace(cliTrackFinish, "42", "43", 1)))
	if err == nil || !strings.Contains(diag, "TRACK_CONFLICT") || bookEventCount(t, db) != 3 {
		t.Fatalf("terminal rewrite: %q %v", diag, err)
	}
	status, diag, err := trackCLI(t, flush, trackNoRead{t})
	if err == nil || !strings.Contains(status, `"gaps":1`) || !strings.Contains(diag, "TRACK_GAP") {
		t.Fatalf("unreported gap: %s %s %v", status, diag, err)
	}
}

func TestTrackLocalExistingOnlyAndEnrollment(t *testing.T) {
	db, fleet := trackFixture(t)
	if err := os.WriteFile(fleet, []byte("projects: [{project: demo}, {project: unenrolled}]"), 0600); err != nil {
		t.Fatal(err)
	}
	args := trackFlags("start", "--book", db, "--fleet", fleet)
	out, diag, err := trackCLI(t, args, strings.NewReader(strings.Replace(cliTrackStart, "demo", "unenrolled", 1)))
	if err == nil || out != "" || !strings.Contains(diag, "TRACK_INVALID") {
		t.Fatal("allowed mismatched project")
	}
	args[4] = "unenrolled"
	out, diag, err = trackCLI(t, args, strings.NewReader(strings.Replace(cliTrackStart, "demo", "unenrolled", 1)))
	if err == nil || out != "" || !strings.Contains(diag, "TRACK_INVALID") || bookEventCount(t, db) != 1 {
		t.Fatal("allowed absent Book enrollment")
	}
	uninitialized := filepath.Join(filepath.Dir(db), "uninitialized")
	if err := os.WriteFile(uninitialized, nil, 0600); err != nil {
		t.Fatal(err)
	}
	out, diag, err = trackCLI(t, trackFlags("start", "--book", uninitialized, "--fleet", fleet), strings.NewReader(cliTrackStart))
	if err == nil || out != "" || !strings.Contains(diag, "TRACK_TARGET") {
		t.Fatalf("uninitialized target accepted: %q %q %v", out, diag, err)
	}
	if st, err := os.Stat(uninitialized); err != nil || st.Size() != 0 {
		t.Fatal("initialized existing empty file")
	}
}

// Only the test binary invokes main in a subprocess, so exit codes and both
// actual OS streams are verified without replacing global stdio in a race test.
func TestTrackCLIProcess(t *testing.T) {
	if len(os.Args) > 3 && os.Args[2] == "--" && os.Args[3] == "track" {
		os.Args = append([]string{"dfc"}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
}

func TestTrackExitEnvelopeAndSecretIsolation(t *testing.T) {
	key := filepath.Join(t.TempDir(), "reporter")
	bearer, signing := rand.Text()+rand.Text(), rand.Text()+rand.Text()
	data, _ := json.Marshal(map[string]any{"reporter_id": "host", "projects": []string{"demo"}, "bearer": bearer, "signing_key": signing})
	if err := os.WriteFile(key, data, 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			Record struct {
				ID string `json:"id"`
			} `json:"record"`
		}
		if json.NewDecoder(r.Body).Decode(&envelope) != nil {
			t.Error("invalid bridge envelope")
		}
		if r.Header.Get("Authorization") != "Bearer "+bearer {
			t.Error("missing bearer")
		}
		w.Header().Set("Content-Type", "application/json")
		if envelope.Record.ID == cliTrackID {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(403)
		}
		_, _ = io.WriteString(w, bearer+signing)
	}))
	defer server.Close()
	invoke := func(args []string, body string, exit int) (string, string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestTrackCLIProcess$", "--", "track"}, args...)...)
		cmd.Stdin = strings.NewReader(body)
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		err := cmd.Run()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit {
			t.Fatalf("unexpected CLI exit; wanted %d: %v", exit, err)
		}
		for _, v := range []string{strings.Join(cmd.Args, " "), diag.String(), out.String()} {
			if strings.Contains(v, bearer) || strings.Contains(v, signing) {
				t.Fatal("credential disclosed")
			}
		}
		if diag.Len() > 0 && (!json.Valid(diag.Bytes()) || strings.Contains(diag.String(), key) || strings.Contains(diag.String(), "private-marker")) {
			t.Fatal("unsafe diagnostics")
		}
		return out.String(), diag.String()
	}
	target := []string{"--bridge", server.URL, "--track-key-file", key}
	out, diag := invoke(trackFlags("start", target...), cliTrackStart, 0)
	if !strings.Contains(out, `"status":"pending"`) || !strings.Contains(diag, "TRACK_PENDING") {
		t.Fatal("outage reported as accepted")
	}
	if _, err := os.Stat(filepath.Join(key+".track", "start", cliTrackID)); err != nil {
		t.Fatal("pending without signed evidence")
	}
	// A race-instrumented subprocess can outlive the first retry interval.
	// The rejected launch must not depend on when the pending one becomes due.
	rejected := filepath.Join(t.TempDir(), "rejected")
	args := append(trackFlags("start", target...), "--spool-dir", rejected)
	out, diag = invoke(args, strings.Replace(cliTrackStart, cliTrackID, strings.Repeat("b", 32), 1), 1)
	if out != "" || !strings.Contains(diag, "TRACK_REJECTED") || !strings.Contains(diag, `"gaps":1`) {
		t.Fatalf("permanent failure hidden: %s", diag)
	}
	if files, err := os.ReadDir(filepath.Join(rejected, "quarantine")); err != nil || len(files) != 1 {
		t.Fatal("rejection not retained")
	}
	out, diag = invoke(append(trackFlags("start", target...), "--exec", "private-marker"), cliTrackStart, 1)
	if out != "" || !strings.Contains(diag, "TRACK_FLAGS") {
		t.Fatal("invalid flags did not fail closed")
	}
	db, fleet := trackFixture(t)
	local := []string{"--book", db, "--fleet", fleet}
	invoke(trackFlags("start", local...), cliTrackStart, 0)
	out, diag = invoke(trackFlags("finish", local...), cliTrackFinish, 0)
	if !strings.Contains(out, `"status":"failed"`) || diag != "" {
		t.Fatal("child status leaked into CLI exit")
	}
}
