package main

import (
	"strings"
	"testing"
)

func TestEnqueueHelpPlanSchema(t *testing.T) {
	var out strings.Builder
	if err := runEnqueue(t.Context(), []string{"--help"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"plan_id", "project", "profile", "outcome", "spec_path", "tickets",
		"id_ref", "title", "dod", "allowed_paths", "deps", "priority", "stack", "field", "review_mode", "security_audit"} {
		if !strings.Contains(out.String(), `"`+field+`"`) {
			t.Errorf("plan.json help missing %q", field)
		}
	}
}
