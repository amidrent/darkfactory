package telegram

import (
	"context"
	"crypto/sha256"
	"df3/internal/book"
	"df3/internal/fault"
	"df3/internal/strict"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type transport func(context.Context, string, any) (json.RawMessage, error)

// Keep recognizing and writing the original post receipts across upgrades.
func (c Bridge) receipt(p Post) string {
	return fmt.Sprintf("post:%x", mac(c.cursor(), fmt.Sprintf("%d:%s", p.Topic, p.Fact)))
}

// Per-target forum cursors survive changes to unrelated topic routes. Never
// use the factory-events delivery:<consumer> namespace for Telegram state.
func (c Bridge) outbox(p Post) string {
	return fmt.Sprintf("forum:send:%x", mac(c.source(), fmt.Sprintf("%d:%s:%s", p.Topic, p.Fact, p.revision)))
}

func (c Bridge) available(s book.State, p Post) bool {
	if _, ack := s.Signals[c.receipt(p)]; ack {
		return false
	}
	v, exists := s.Signals[c.outbox(p)]
	return !exists || v.Kind == "cursor" && v.Ref == "retry"
}

func (p Post) pending() string {
	return fmt.Sprintf("reconcile:%d:%x:%s:%s", p.Topic, sha256.Sum256([]byte(p.Text)), p.revision, p.Fact)
}

// Telegram has no lookup by client idempotency key. An owner reply to the
// bot's original message can prove a lost acknowledgement without resending.
// Match the stored digest, not free-form reply text or a forwarded card.
func (c Bridge) recoverReply(m message) error {
	r := m.Reply
	if r == nil || m.Chat.ID != c.Chat || m.From.ID != c.Owner || (m.Topic != needsYou && m.Topic != shipped) ||
		r.ID <= 0 || r.Chat.ID != c.Chat || r.Topic != m.Topic || !r.From.Bot || r.From.ID <= 0 ||
		strconv.FormatInt(r.From.ID, 10) != c.botID || r.Text == "" || r.Forward != nil {
		return nil
	}
	s, err := c.B.View(0)
	if err != nil {
		return err
	}
	prefix := fmt.Sprintf("reconcile:%d:%x:", m.Topic, sha256.Sum256([]byte(r.Text)))
	var attempt book.Signal
	var p Post
	for _, sig := range s.Signals {
		rest, ok := strings.CutPrefix(sig.Ref, prefix)
		if !ok || sig.Kind != "cursor" || r.Date < sig.At/1000 {
			continue
		}
		revision, fact, ok := strings.Cut(rest, ":")
		candidate := Post{Topic: m.Topic, Text: r.Text, Fact: fact, revision: revision}
		if ok && sig.ID == c.outbox(candidate) {
			if attempt.ID != "" { // Ambiguous evidence cannot settle either hold.
				return nil
			}
			p, attempt = candidate, sig
		}
	}
	if attempt.ID == "" {
		return nil
	}
	return c.reconcile(p, attempt, r.ID)
}

// Settle only this exact attempt. A positive message ID is an observed send;
// zero is reserved for an explicit Telegram rejection, never a timeout.
func (c Bridge) reconcile(p Post, attempt book.Signal, messageID int64) error {
	return c.B.Change(0, "delivery", func(x *book.Tx) error {
		if attempt.ID != c.outbox(p) || attempt.Ref != p.pending() || x.Signals[attempt.ID] != attempt || messageID < 0 {
			return book.ErrDenied
		}
		attempt.At, attempt.Ref = x.At, "retry"
		if messageID > 0 {
			id := strconv.FormatInt(messageID, 10)
			attempt.Ref = "sent:" + id
			x.Put(book.Signal{ID: c.receipt(p), Kind: "sent", At: x.At, Ref: id})
		}
		x.Put(attempt)
		return nil
	})
}

func (c Bridge) deliver(ctx context.Context, call transport, s book.State, p Post) error {
	if !c.Valid() {
		return book.ErrDenied
	}
	if p.at <= 0 || p.at > s.Last || !c.available(s, p) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Serialize the last liveness check and claim, not the network request.
	// A crash anywhere after commit leaves an explicit reconciliation hold.
	var attempt book.Signal
	err := c.B.Change(0, "delivery", func(x *book.Tx) error {
		for _, live := range c.cards(x.State, p.at-1, p.at, x.At) {
			if live.Topic != p.Topic || live.Fact != p.Fact || live.revision != p.revision {
				continue
			}
			p = live
			attempt = book.Signal{ID: c.outbox(p), Kind: "cursor", At: x.At, Ref: p.pending()}
			x.Put(attempt)
			break
		}
		return nil
	})
	if err != nil || attempt.ID == "" {
		return err
	}
	data := map[string]any{"chat_id": c.Chat, "text": p.Text, "message_thread_id": p.Topic, "link_preview_options": map[string]bool{"is_disabled": true}}
	if len(p.Buttons) > 0 {
		data["reply_markup"] = map[string]any{"inline_keyboard": [][]Button{p.Buttons}}
	}
	raw, err := call(ctx, "sendMessage", data)
	var f *fault.Fault
	if errors.As(err, &f) && f.Code == "TELEGRAM_API" {
		if e := c.reconcile(p, attempt, 0); e != nil {
			return e
		}
		return err
	}
	var reply struct {
		ID    int64     `json:"message_id"`
		Chat  *identity `json:"chat"`
		Topic *int64    `json:"message_thread_id"`
	}
	if err != nil || strict.Decode(raw, &reply) != nil || reply.ID < 1 ||
		reply.Chat != nil && reply.Chat.ID != c.Chat || reply.Topic != nil && *reply.Topic != p.Topic {
		return fault.New("TELEGRAM_RECONCILE", "Check the forum against the pending Book delivery before retrying")
	}
	return c.reconcile(p, attempt, reply.ID)
}
