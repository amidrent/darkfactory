package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func checkRetired(t *testing.T, code int, out, diag string, machine bool) {
	t.Helper()
	if code != 2 || strings.Contains(out+diag, "private-input") {
		t.Fatalf("exit %d or argument leaked", code)
	}
	if !machine {
		if out != "" || !strings.Contains(diag, "retired") || !strings.Contains(diag, "dfc status") {
			t.Fatal("expected interactive deprecation on stderr only")
		}
		return
	}
	var reply struct {
		Error struct {
			Code     string `json:"code"`
			Message  string `json:"message"`
			ExitCode int    `json:"exit_code"`
		} `json:"error"`
	}
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if diag != "" || dec.Decode(&reply) != nil || dec.Decode(new(any)) != io.EOF ||
		reply.Error.Code != "df_items_retired" || reply.Error.ExitCode != code || !strings.Contains(reply.Error.Message, "Book") {
		t.Fatal("expected one compatible retirement error on stdout only")
	}
}

func TestRetiredEveryLegacyCommand(t *testing.T) {
	for _, argv := range [][]string{
		nil, {"--help"}, {"unknown"}, {"list", "--due-waiting"}, {"show", "1"},
		{"add", "--project", "lab", "--title", "private-input", "--done-means", "ok"},
		{"link", "1", "hc_worker:w", "--expected-version", "1"}, {"comment", "1", "--text", "private-input"},
		{"set", "1", "--status", "needs_you", "--expected-version", "1", "--idempotency-key", "circuit:w"},
		{"ack-checkback", "1", "--expected-version", "1"}, {"reopen", "1", "--reason", "private-input"},
		{"done", "1", "--force", "--reason", "private-input"}, {"--restore"}, {"--unfreeze"},
	} {
		for i, args := range [][]string{argv, append([]string{"--json"}, argv...), append(argv, "--json"), append(argv, "--json=true")} {
			var out, diag bytes.Buffer
			code := run(args, &out, &diag)
			checkRetired(t, code, out.String(), diag.String(), i != 0)
		}
	}
}

func TestRetiredBinaryNoStorageOrDispatch(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "df-items")
	if output, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, output)
	}
	for _, name := range []string{"ssh", "dfc", "df3"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("#!/bin/sh\n: > \"$HOME/dispatched\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	home := t.TempDir()
	for _, args := range [][]string{{"list"}, {"--json", "show", "1"}, {"set", "1", "--status", "needs_you", "--json"}} {
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + root, "DF_ITEMS_ENABLE=1"}
		var out, diag bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &diag
		var exit *exec.ExitError
		if !errors.As(cmd.Run(), &exit) {
			t.Fatal("binary did not fail closed")
		}
		checkRetired(t, exit.ExitCode(), out.String(), diag.String(), len(args) > 1)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatal("retired command dispatched or created state")
	}
}
