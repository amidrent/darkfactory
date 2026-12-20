package workitems

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"
	"time"
)

func (l Link) blocker() bool {
	// Only explicitly informational kinds may bypass positive confirmation.
	return !slices.Contains([]string{"bb_thread", "df3_task", "artifact_path", "handoff_id"}, l.Kind)
}

// Only positive, unambiguous evidence permits closure. Even stored references
// are validated again before being used as external command arguments.
func (c Config) checkBlockers(ctx context.Context, links []Link) error {
	var first error
	for _, link := range links {
		if !link.blocker() {
			continue
		}
		if validLink(link.Kind, link.Ref) && c.confirm(ctx, link) {
			continue
		}
		if first == nil {
			code := "closure_blocked"
			if link.Kind == "pr_url" {
				code = "unverifiable_pr"
			}
			first = &Error{Code: code, ExitCode: 4, Message: "closure not confirmed for " + link.Kind + ":" + link.Ref}
		}
	}
	return first
}

func (c Config) confirm(ctx context.Context, link Link) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	switch link.Kind {
	case "hc_worker":
		command := "~/.local/bin/hc-space worker status " + shellQuote(link.Ref) + " --json"
		out, err := c.run(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "cloud-worker", command)
		return err == nil && ctx.Err() == nil && exited(out, link.Ref)
	case "owner_interaction":
		thread, id, _ := strings.Cut(link.Ref, ":")
		out, err := c.run(ctx, "bb", "thread", "interactions", "list", thread, "--json")
		return err == nil && ctx.Err() == nil && resolved(out, thread, id)
	case "pr_url":
		out, err := c.run(ctx, "gh", "pr", "view", link.Ref, "--json", "state")
		return err == nil && ctx.Err() == nil && closedPR(out)
	}
	return false
}

func exited(out []byte, id string) bool {
	var worker struct {
		ID       string `json:"worker_id"`
		Outcome  string `json:"task_outcome"`
		Liveness string `json:"process_liveness"`
	}
	return json.Unmarshal(out, &worker) == nil && worker.ID == id &&
		worker.Liveness == "exited_confirmed" &&
		slices.Contains([]string{"settled_ok", "settled_failed", "abandoned"}, worker.Outcome)
}

type interaction struct {
	ID     string `json:"interaction_id"`
	Thread string `json:"thread_id"`
	Status string `json:"status"`
}

func resolved(out []byte, thread, id string) bool {
	var list struct {
		Thread  string        `json:"thread_id"`
		Entries []interaction `json:"interactions"`
	}
	if jsontext.Value(out).Kind() == '[' {
		if json.Unmarshal(out, &list.Entries) != nil {
			return false
		}
	} else if json.Unmarshal(out, &list) != nil || list.Thread != "" && list.Thread != thread {
		return false
	}
	return matchingInteraction(list.Entries, thread, id)
}

func matchingInteraction(entries []interaction, thread, id string) bool {
	found := false
	for _, entry := range entries {
		if entry.ID != id {
			continue
		}
		if found || entry.Thread != "" && entry.Thread != thread {
			return false // ambiguous or from the wrong thread
		}
		if !slices.Contains([]string{"answered", "resolved", "dismissed"}, entry.Status) {
			return false
		}
		found = true
	}
	return found
}

func closedPR(out []byte) bool {
	var pr struct {
		State string `json:"state"`
	}
	return json.Unmarshal(out, &pr) == nil && (pr.State == "MERGED" || pr.State == "CLOSED")
}
