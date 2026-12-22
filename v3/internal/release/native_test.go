package release_test

import (
	"df3/internal/book"
	"df3/internal/demo"
	"df3/internal/release"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublicationIDsAreExact(t *testing.T) {
	for _, id := range []string{"darkfactory", "agent-catalog", "bsu-cabinet-skill", "lh-interview-coach", "hilbert-agent", "music-restoration", "autoresearcher", "armwrestling-world-model"} {
		if !release.Allowed(id) {
			t.Fatalf("missing enrollment %q", id)
		}
		for _, alias := range []string{strings.ToUpper(id), " " + id, id + "\n", id + ".git", id + "/", "../" + id, id + "-fork"} {
			if release.Allowed(alias) {
				t.Fatalf("accepted alias %q", alias)
			}
		}
	}
}

func TestEvidence(t *testing.T) {
	b, e := book.Open(filepath.Join(t.TempDir(), "data", "book.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer b.Close()
	if e = demo.Seed(b); e != nil {
		t.Fatal(e)
	}
	s, err := b.View(0)
	if err != nil {
		t.Fatal(err)
	}
	p := s.Proofs["P1"]
	task := s.Tasks[p.Task]
	if task.Project != "agent-catalog" || !release.Verified(s, p) {
		t.Fatal("positive control")
	}
	request := s.Requests[task.Request]
	for _, id := range []string{"demo", "lab", "index", "sound", "atlas", "personal-intel", "Personal-intel", "optimization", "moml-course", "moml-course/", "../public", "unlisted"} {
		other, intake := task, request
		other.Project, intake.Project = id, id
		s.Tasks[p.Task], s.Requests[task.Request] = other, intake
		s.Projects[id] = book.Project{ID: id, Push: true}
		if release.Allowed(id) || !release.Green(s, p) || release.Verified(s, p) {
			t.Fatalf("local proof must not publish %q", id)
		}
	}
	s.Tasks[p.Task], s.Requests[task.Request] = task, request
	q := s.Runs[p.L2]
	q.Family = s.Runs[p.Worker].Family
	s.Runs[p.L2] = q
	if release.Verified(s, p) {
		t.Fatal("self approval")
	}
}
