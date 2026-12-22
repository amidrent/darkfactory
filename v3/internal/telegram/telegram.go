package telegram

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/release"
	"df3/internal/strict"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

func mac(key, msg string) []byte {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(msg))
	return m.Sum(nil)
}
func Init(raw, token string, owner, now int64) bool {
	if len(raw) > 8192 || owner <= 0 || !regexp.MustCompile(`^[1-9][0-9]*:[\w-]+$`).MatchString(token) {
		return false
	}
	seen := map[string]string{}
	var fields []string
	for item := range strings.SplitSeq(raw, "&") {
		k, v, ok := strings.Cut(item, "=")
		value, e := url.QueryUnescape(v)
		_, dup := seen[k]
		if !ok || e != nil || dup || !regexp.MustCompile(`^[a-z][a-z0-9_]*$`).MatchString(k) || strings.ContainsAny(value, "\x00\r\n") {
			return false
		}
		seen[k] = value
		if k != "hash" {
			fields = append(fields, k+"="+value)
		}
	}
	slices.Sort(fields)
	sig, e := hex.DecodeString(seen["hash"])
	if e != nil || !hmac.Equal(sig, mac(string(mac("WebAppData", token)), strings.Join(fields, "\n"))) {
		return false
	}
	at, e := strconv.ParseInt(seen["auth_date"], 10, 64)
	user, ok := strict.Object([]byte(seen["user"]))
	return ok && string(user["id"]) == strconv.FormatInt(owner, 10) && e == nil && seen["auth_date"] == strconv.FormatInt(at, 10) && at > 0 && now >= at && now-at <= 300
}

type Update struct {
	ID, Chat, Owner, Topic int64
	Text, Voice, Callback  string
}
type Config struct {
	TopicProjects                                           map[int64]string  `yaml:"topic_projects"`
	CommitBases                                             map[string]string `yaml:"commit_bases"`
	CockpitMessage                                          int64             `yaml:"cockpit_message_id"`
	Projects                                                []string
	Owner, Chat, Intake, Cockpit, NeedsYou, Shipped, Alerts int64
	Project                                                 string
}
type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

const (
	needsYou int64 = 5
	shipped  int64 = 6
)

type Post struct {
	Fact     string
	Topic    int64
	Text     string
	Buttons  []Button
	at       int64  // immutable Book event, used to re-project before send
	revision string // full revision, never the abbreviated display text
}
type Bridge struct {
	botID string
	Config
	B          *book.Book
	Transcribe func(context.Context, string) (string, error)
}

func (c Config) Valid() bool {
	if c.NeedsYou != needsYou || c.Shipped != shipped || c.Intake <= 0 {
		return false
	}
	seen := map[int64]bool{}
	for _, n := range []int64{c.Intake, c.NeedsYou, c.Shipped, c.Cockpit, c.Alerts} {
		if n == 0 { // Retired topics may be omitted, but never reused for intake.
			continue
		}
		if n < 0 || seen[n] {
			return false
		}
		seen[n] = true
	}
	valid := func(id string) bool { return projectID.MatchString(id) && book.Clean(id) }
	ids := map[string]bool{}
	for _, p := range c.Projects {
		if !valid(p) || ids[p] {
			return false
		}
		ids[p] = true
	}
	for topic, p := range c.TopicProjects {
		if topic <= 0 || seen[topic] || !valid(p) {
			return false
		}
	}
	for p, base := range c.CommitBases {
		if !c.allows(p) || !release.Allowed(p) || !commitURL.MatchString(base) || strings.Contains(base, "..") || !book.Clean(base) {
			return false
		}
	}
	return c.CockpitMessage >= 0 && c.Owner > 0 && c.Chat != 0 && valid(c.Project)
}

var projectID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
var commitURL = regexp.MustCompile(`^https://[a-zA-Z0-9.-]+(?:/[a-zA-Z0-9._-]+)+/?$`)

func (c Config) allows(p string) bool {
	if p == "" {
		return false
	}
	if p == c.Project || slices.Contains(c.Projects, p) {
		return true
	}
	for _, id := range c.TopicProjects {
		if p == id {
			return true
		}
	}
	return false
}
func (c Config) route(raw string) (string, error) {
	text := strings.TrimSpace(raw)
	if !strings.HasPrefix(text, "[") {
		return c.Project, nil
	}
	p, body, ok := strings.Cut(text[1:], "]")
	if !ok || !c.allows(p) || body == "" || !strings.ContainsAny(body[:1], " \t\r\n") || strings.TrimSpace(body) == "" || strings.HasPrefix(strings.TrimSpace(body), "[") {
		return "", book.ErrDenied
	}
	return p, nil
}
func (c Bridge) source() string {
	return fmt.Sprintf("tg:%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", c.botID, c.Owner, c.Chat))))
}
func (c Bridge) cursor() string {
	return fmt.Sprintf("forum:%x", sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d:%d:%d:%d", c.source(), c.Intake, c.Cockpit, c.NeedsYou, c.Shipped, c.Alerts))))
}
func (c Bridge) Receive(ctx context.Context, u Update) error {
	if !c.Valid() || u.Chat != c.Chat || u.Owner != c.Owner || u.ID < 1 {
		return book.ErrDenied
	}
	dedicated := c.TopicProjects[u.Topic]
	if (u.Topic == c.Intake || dedicated != "") && u.Callback == "" {
		text := u.Text
		if u.Voice != "" {
			if c.Transcribe == nil {
				return book.ErrDenied
			}
			var e error
			text, e = c.Transcribe(ctx, u.Voice)
			if e != nil {
				return e
			}
		}
		project, err := c.route(text)
		if err != nil {
			return err
		}
		if dedicated != "" {
			if strings.HasPrefix(strings.TrimSpace(text), "[") && project != dedicated {
				return book.ErrDenied
			}
			project = dedicated
		}
		return c.B.Change(0, "intake", func(x *book.Tx) error {
			r, e := x.Intake(project, text, text, fmt.Sprintf("%s:%d", c.source(), u.ID), 3)
			if e == nil && (r.Project != project || r.Raw != text) {
				return book.ErrDenied
			}
			return e
		})
	}
	if u.Topic != c.NeedsYou {
		return book.ErrDenied
	}
	parts := strings.Split(u.Callback, ":")
	if len(parts) != 3 {
		return book.ErrDenied
	}
	n, e := strconv.Atoi(parts[2])
	if e != nil {
		return book.ErrDenied
	}
	return c.B.Change(0, "answer", func(x *book.Tx) error {
		q := x.Questions[parts[0]]
		// Only an action still offered by the live card can be taken. Old
		// keyboards cannot bypass a dashboard confirmation or a changed SHA.
		card := c.question(x.State, q, x.At)
		if n < 0 || n >= len(card.Buttons) || card.Buttons[n].Data != u.Callback {
			return book.ErrDenied
		}
		return x.Answer(q.ID, parts[1], n, card.Buttons[n].Text, false)
	})
}

// A negative cursor starts at the tail. Acknowledge only after delivery.
func (c Bridge) Posts(after int64) ([]Post, int64, error) {
	s, e := c.B.View(0)
	if e != nil {
		return nil, after, e
	}
	return c.posts(s, after)
}
func (c Bridge) posts(s book.State, after int64) ([]Post, int64, error) {
	if !c.Valid() {
		return nil, after, book.ErrDenied
	}
	if after < 0 || after >= s.Last {
		return nil, max(after, s.Last), nil
	}
	return c.cards(s, after, s.Last, max(s.Last, time.Now().UnixMilli())), s.Last, nil
}

// The poller projects a time window. Delivery projects the exact same policy
// for one Book transaction, never a cached body or a general factory event.
func (c Bridge) cards(s book.State, after, through, now int64) []Post {
	var out []Post
	add := func(p Post) {
		if (p.Topic == needsYou || p.Topic == shipped) && c.available(s, p) {
			out = append(out, p)
		}
	}
	for _, q := range s.Questions {
		if q.At > after && q.At <= through {
			add(c.question(s, q, now))
		}
	}
	for _, review := range s.SpecReviews {
		if review.At > after && review.At <= through && c.currentReview(s, review) {
			for i := range review.Findings {
				add(finding(s, review, i, now))
			}
		}
	}
	for _, p := range s.Proofs {
		if p.At > after && p.At <= through {
			add(c.shipment(s, p))
		}
	}
	return out
}
