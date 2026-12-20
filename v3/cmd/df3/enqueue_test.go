package main

import (
	"df3/internal/book"
	"df3/internal/engine"
	"df3/internal/runtime"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnqueueHelpPlanSchema(t *testing.T) {
	var out strings.Builder
	if err := runEnqueue(t.Context(), []string{"--help"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "--simplify") {
		t.Fatal("missing --simplify flag")
	}
	for _, field := range []string{"plan_id", "project", "profile", "outcome", "spec_path", "tickets", "simplify",
		"id_ref", "title", "dod", "allowed_paths", "deps", "priority", "stack", "field", "review_mode", "security_audit"} {
		if !strings.Contains(out.String(), `"`+field+`"`) {
			t.Errorf("plan.json help missing %q", field)
		}
	}
}

func TestEnqueueSimplifyCLI(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main"}, {"commit", "--allow-empty", "-m", "base"}} {
		if _, err := runtime.Git(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(dir, "private", "book.db")
	b, err := book.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	err = b.Change(0, "enroll", func(x *book.Tx) error {
		x.Put(book.Project{ID: "demo", Slots: 1})
		return nil
	})
	b.Close()
	if err != nil {
		t.Fatal(err)
	}
	fleet := filepath.Join(dir, "fleet.yaml")
	policy := fmt.Sprintf("projects:\n  - project: demo\n    repo: %q\n    seats: [{provider: agy, family: google, model: gemini-helium}]\n", dir)
	if err := os.WriteFile(fleet, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	plan := `{"plan_id":"tiny","project":"demo","profile":"quick","outcome":"fix typo","tickets":[{"id_ref":"typo","title":"fix typo","dod":"correct spelling","allowed_paths":["README.md"],"priority":2,"stack":"go","field":"brownfield"}]}`
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), []byte(plan), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--write", "--book", db, "--fleet", fleet, "--project", "demo", "--plan-file", "plan.json", "--fast-track", "--fast-track-reason", "typo", "--json"}
	var out strings.Builder
	if err := runEnqueue(t.Context(), append(args, "--simplify"), &out); err != nil {
		t.Fatal(err)
	}
	var res engine.EnqueueResult
	if err := json.Unmarshal([]byte(out.String()), &res); err != nil || len(res.Tasks) != 1 || !res.Tasks[0].Simplify {
		t.Fatalf("expected opt-in in task summary: %s, %v", out.String(), err)
	}
	if err := runEnqueue(t.Context(), args, &out); err == nil || !strings.HasPrefix(err.Error(), "ENQUEUE_CONFLICT") {
		t.Fatalf("missing CLI flag conflict: %v", err)
	}
}
