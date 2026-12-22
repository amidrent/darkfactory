package telegram

import (
	"df3/internal/book"
	"df3/internal/release"
	"fmt"
	"regexp"
	"strings"
)

const dashboard = "Откройте «Входящие» в приватной панели."

var (
	questionID = regexp.MustCompile(`^Q[1-9][0-9]{0,18}$`)
	reviewID   = regexp.MustCompile(`^SR[1-9][0-9]{0,18}$`)
	proofID    = regexp.MustCompile(`^P[1-9][0-9]{0,18}$`)
)

// Render only typed Book references and fixed labels. Titles, descriptions,
// evidence, preview URLs and arbitrary option text stay in the private UI.
func (c Config) question(s book.State, q book.Question, now int64) Post {
	t := s.Tasks[q.Task]
	if !questionID.MatchString(q.ID) || !c.allows(q.Project) || q.Status != "open" || len(q.Options) == 0 ||
		t.ID != q.Task || t.Project != q.Project || t.Status != "waiting_owner" ||
		!release.SHA.MatchString(q.SHA) || t.SHA != q.SHA || q.Auto != nil && *q.Auto <= now {
		return Post{}
	}
	for _, child := range s.Tasks {
		if child.Parent == t.ID && child.Role == "recovery" && child.Project == t.Project &&
			child.Status != "stopped" && child.Status != "done" && child.Status != "failed" {
			return Post{}
		}
	}
	p := Post{Fact: "question:" + q.ID + ":" + q.SHA, Topic: needsYou, at: q.At, revision: q.SHA}
	prefix := fmt.Sprintf("[%s] %s · ", q.Project, q.ID)
	switch q.Kind {
	case "red_stop":
		p.Text = prefix + "Стоп-фактор. Нужна проверка владельца. " + dashboard
	case "release_confirm":
		p.Text = prefix + "Требуется подтверждение выпуска. " + dashboard
	case "auth":
		p.Text = prefix + "Требуется восстановить доступ. " + dashboard
	case "decision":
		p.Text = prefix + "Нужно решение владельца. " + dashboard
	case "timer":
		// The only reversible preference supported by book.Tx.Answer.
		if !q.Reversible || q.Text != "Снизить приоритет до 4?" || len(q.Options) != 2 ||
			q.Options[0].Text != "Снизить до 4" || q.Options[1].Text != "Сохранить" {
			return Post{}
		}
		p.Text = prefix + "Снизить приоритет до 4?"
		for n, o := range q.Options {
			p.Buttons = append(p.Buttons, Button{o.Text, fmt.Sprintf("%s:%s:%d", q.ID, q.SHA, n)})
		}
	default:
		return Post{}
	}
	return p
}

func (c Config) currentReview(s book.State, r book.SpecReview) bool {
	if !c.allows(r.Project) || !reviewID.MatchString(r.ID) || (r.Status != "block" && r.Status != "revise") {
		return false
	}
	for _, other := range s.SpecReviews {
		if other.Project == r.Project && (other.CaseID == r.CaseID && other.Round > r.Round ||
			other.SpecPath == r.SpecPath && other.CaseID != r.CaseID && other.Round == 1 && other.At >= r.At) {
			return false
		}
	}
	return true
}

func finding(s book.State, r book.SpecReview, i int, now int64) Post {
	f := r.Findings[i]
	if (f.Status != "open" && f.Status != "still_open") || f.ResolutionMarker != "User decision needed" ||
		strings.EqualFold(strings.TrimSpace(f.ID), book.RoundCapResetRef) {
		return Post{}
	}
	for _, d := range s.Decisions {
		if d.Actor != "owner" || d.Kind != "spec_finding" || d.Project != r.Project || d.CaseID != r.CaseID || d.Ref != f.ID || d.At > now {
			continue
		}
		revoked, expired, _ := s.DecisionStatus(d.ID, now)
		if !revoked && !expired && (r.Round < book.MaxSpecReviewRounds || d.Outcome == "approved" || d.Outcome == "selected_option") {
			return Post{}
		}
	}
	// An ordinal inside an immutable review locates the finding without
	// forwarding the critic's free-form ID or evidence.
	return Post{Fact: fmt.Sprintf("finding:%s:%d", r.ID, i+1), Topic: needsYou, at: r.At, revision: r.ID,
		Text: fmt.Sprintf("[%s] %s · замечание №%d требует решения владельца. %s", r.Project, r.ID, i+1, dashboard)}
}

func (c Config) shipment(s book.State, p book.Proof) Post {
	t := s.Tasks[p.Task]
	if !proofID.MatchString(p.ID) || !c.allows(t.Project) || t.Status != "done" || t.Release != "verified_in_book" ||
		t.Verified != p.SHA || !release.Verified(s, p) {
		return Post{}
	}
	// A valid historical receipt is not an announcement of the current
	// revision after a subsequent verified release of the same project.
	for _, newer := range s.Proofs {
		if newer.At > p.At && s.Tasks[newer.Task].Project == t.Project && release.Verified(s, newer) {
			return Post{}
		}
	}
	return Post{Fact: "proof:" + p.ID, Topic: shipped, at: p.At, revision: p.SHA,
		Text: fmt.Sprintf("[%s] %s · L2 принято · smoke пройден · квитанция %s", t.Project, p.SHA[:7], p.ID)}
}
