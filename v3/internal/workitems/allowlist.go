package workitems

import (
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

// Decode the actual fleet sequence, without importing the controller's policy
// loader. A yaml.Node prevents numbers and booleans being coerced into names.
func loadProjects(path string) (map[string]bool, error) {
	bad := invalid("missing or malformed fleet-prod.yaml")
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, bad
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, bad
	}
	var fleet struct {
		Projects []*struct {
			Project yaml.Node `yaml:"project"`
		} `yaml:"projects"`
	}
	dec := yaml.NewDecoder(f)
	if dec.Decode(&fleet) != nil || fleet.Projects == nil || dec.Decode(new(yaml.Node)) != io.EOF {
		return nil, bad
	}
	allowed := map[string]bool{"north-star-hub": true, "pi-persistent": true}
	for _, entry := range fleet.Projects {
		if entry == nil || !projectName(entry.Project) {
			return nil, bad
		}
		allowed[entry.Project.Value] = true
	}
	return allowed, nil
}

func projectName(n yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.ShortTag() == "!!str" && n.Value != "" &&
		strings.TrimSpace(n.Value) == n.Value && !strings.ContainsFunc(n.Value, unicode.IsControl)
}

var (
	workerID       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,119}$`)
	keyPattern     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9:_-]{7,127}$`)
	threadID       = regexp.MustCompile(`^thr_[a-z0-9]+$`)
	interactionRef = regexp.MustCompile(`^thr_[a-z0-9]+:pint_[a-z0-9]+$`)
	pullRequest    = regexp.MustCompile(`^https://github\.com/[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?/([a-zA-Z0-9_.-]{1,100})/pull/[1-9][0-9]*$`)
)

func validKey(key string) bool {
	if id, ok := strings.CutPrefix(key, "circuit:"); ok {
		return workerID.MatchString(id)
	}
	return keyPattern.MatchString(key)
}

func validLink(kind, ref string) bool {
	switch kind {
	case "hc_worker":
		return workerID.MatchString(ref)
	case "owner_interaction":
		return interactionRef.MatchString(ref)
	case "bb_thread":
		return threadID.MatchString(ref)
	case "pr_url":
		match := pullRequest.FindStringSubmatch(ref)
		return match != nil && match[1] != "." && match[1] != ".."
	case "df3_task", "artifact_path", "handoff_id":
		return validDisplayRef(ref)
	}
	return false
}

func validDisplayRef(ref string) bool {
	return ref != "" && len(ref) <= 512 && ref == strings.TrimSpace(ref) &&
		utf8.ValidString(ref) && !strings.ContainsFunc(ref, unicode.IsControl)
}

func active(status string) bool {
	return slices.Contains([]string{"open", "in_progress", "waiting", "needs_you"}, status)
}

func terminal(status string) bool { return status == "done" || status == "cancelled" }

func (r Request) validate(remote bool) error {
	if r.IdempotencyKey != "" && !validKey(r.IdempotencyKey) {
		return invalid("invalid idempotency key")
	}
	if r.Command == "list" || r.Command == "show" {
		return r.validateRead()
	}
	if remote && r.IdempotencyKey == "" {
		return invalid("remote mutations require --idempotency-key")
	}
	return r.validateMutation()
}

func (r Request) validateMutation() error {
	if r.Command == "add" {
		if strings.TrimSpace(r.Title) == "" || strings.TrimSpace(r.DoneMeans) == "" || r.Project == "" {
			return invalid("project, title and done-means are required")
		}
		return nil
	}
	if r.ID < 1 {
		return invalid("a positive item ID is required")
	}
	if r.Command == "comment" {
		if strings.TrimSpace(r.Text) == "" {
			return invalid("comment text is required")
		}
		return nil
	}
	return r.validateGuarded()
}

func (r Request) validateRead() error {
	if r.IdempotencyKey != "" {
		return invalid("read commands do not take an idempotency key")
	}
	if r.Command == "show" && r.ID < 1 {
		return invalid("a positive item ID is required")
	}
	if r.Status != "" {
		for status := range strings.SplitSeq(r.Status, ",") {
			if !active(status) && !terminal(status) {
				return invalid("unknown status filter")
			}
		}
	}
	return nil
}

func (r Request) validateGuarded() error {
	if r.ExpectedVersion < 1 {
		return invalid("a positive expected version is required")
	}
	switch r.Command {
	case "set":
		return r.validateSet()
	case "link":
		if !validLink(r.Kind, r.Ref) {
			return invalid("invalid link kind or reference")
		}
	case "reopen":
		if strings.TrimSpace(r.Reason) == "" {
			return invalid("reopen requires a reason")
		}
	case "done":
		return r.validateForce()
	case "ack-checkback":
		return nil
	default:
		return invalid("unknown command")
	}
	return nil
}

func (r Request) validateSet() error {
	if !active(r.Status) && r.Status != "cancelled" {
		return invalid("invalid set status; use done to complete an item")
	}
	if r.Status == "waiting" && strings.TrimSpace(r.Note) == "" {
		return invalid("waiting requires a note")
	}
	return nil
}

func (r Request) validateForce() error {
	if r.Force && strings.TrimSpace(r.Reason) == "" || !r.Force && r.Reason != "" {
		return invalid("--force and a non-empty --reason must be supplied together")
	}
	return nil
}
