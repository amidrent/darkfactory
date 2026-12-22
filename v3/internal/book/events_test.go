package book

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"df3/internal/notify"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	sqlite "modernc.org/sqlite"
)

func openTestEventsBook(t *testing.T) (*Book, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "store", "book.db")
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b, path
}

func eventTestReceipt(t *testing.T, b *Book) string {
	t.Helper()
	gen := strings.Repeat("c", 64)
	if err := b.Change(0, "migration_receipt", func(x *Tx) error {
		x.Put(MigrationReceipt{ID: gen, SourceHeadSHA256: gen, BackupSHA256: strings.Repeat("b", 64), PolicyVersion: migrationPolicy, SourceSeq: x.Seq, KeptRows: x.Seq, AtMs: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return gen
}

func TestEventWindowGenerationSnapshotAndWriteFence(t *testing.T) {
	b, path := openTestEventsBook(t)
	if err := appendDoneEvent(b, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReadEventWindow(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	writer, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	var gen string
	// Append the receipt between prefix verification and the projection
	// check. A second, independent generation read would tear this page.
	b.afterEventsPrefixRow = sync.OnceFunc(func() { gen = eventTestReceipt(t, writer) })
	old, err := b.ReadEventWindow(t.Context(), "")
	if err != nil || old.Generation != "" || old.Head.Seq != 1 || gen == "" {
		t.Fatalf("old window: %+v %v", old, err)
	}
	if err := b.Change(0, "delivery", func(x *Tx) error { return old.CheckState(x.State) }); !errors.Is(err, notify.ErrCursorGeneration) {
		t.Fatalf("stale writer: %v", err)
	}
	if err := appendDoneEvent(writer, 2); err != nil {
		t.Fatal(err)
	}
	win, err := b.ReadEventWindow(t.Context(), "")
	if err != nil || win.Generation != gen || win.Head.Seq != 3 {
		t.Fatalf("new window: %+v %v", win, err)
	}
	for _, c := range []notify.Cursor{{}, {Seq: 1}, {Seq: 99}} {
		for _, input := range [][]string{nil, {""}, {gen, gen}, {gen + ", " + gen}, {strings.ToUpper(gen)}} {
			if err := win.CheckAck(c, input); !errors.Is(err, notify.ErrCursorGeneration) {
				t.Fatalf("ack %v %q: %v", c, input, err)
			}
		}
	}
	if err := win.CheckAck(notify.Cursor{}, []string{gen}); err != nil {
		t.Fatal(err)
	}
	if err := win.CheckAck(notify.Cursor{Seq: 1, Idx: 1}, []string{gen}); !errors.Is(err, notify.ErrInvalidCursor) {
		t.Fatalf("bounds: %v", err)
	}
	for _, after := range []notify.Cursor{{}, {Seq: 1}, {Seq: 2}, {Seq: 3}} {
		page, err := win.Page(after, 10, []string{gen})
		file, g, readErr := EventPageFile(t.Context(), path, after, 10, []string{gen})
		if err != nil || readErr != nil || g != gen || !reflect.DeepEqual(file, page) {
			t.Fatalf("file parity: %+v %v / %+v %v", file, readErr, page, err)
		}
	}
	// Read the detached, clipped prefix concurrently with an index extension.
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 50 {
			page, err := old.Page(notify.Cursor{}, 1, nil)
			if err != nil || page.HeadSeq != 1 || len(page.RecentEvents) != 1 || page.RecentEvents[0].Task != "T1" {
				t.Errorf("prefix changed: %+v %v", page, err)
				return
			}
			clear(page.RecentEvents)
		}
	})
	for i := 3; i <= 5; i++ {
		if err := appendDoneEvent(writer, i); err != nil {
			t.Fatal(err)
		}
		if _, err := b.ReadEventWindow(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
}

func TestEventGenerationRejectsDamagedReceipt(t *testing.T) {
	for _, damage := range []string{"projection", "truncated", "kind", "timestamp", "predecessor"} {
		t.Run(damage, func(t *testing.T) {
			b, path := openTestEventsBook(t)
			if err := appendDoneEvent(b, 1); err != nil {
				t.Fatal(err)
			}
			gen := eventTestReceipt(t, b)
			if _, err := b.ReadEventWindow(t.Context(), ""); err != nil {
				t.Fatal(err)
			}
			switch damage {
			case "projection":
				if _, err := b.db.Exec(`UPDATE book_state SET state_sha256=?`, strings.Repeat("0", 64)); err != nil {
					t.Fatal(err)
				}
			case "truncated":
				if _, err := b.db.Exec(`DROP TRIGGER permanent; DELETE FROM book_events WHERE seq=2`); err != nil {
					t.Fatal(err)
				}
			default:
				st, err := b.View(0)
				if err != nil {
					t.Fatal(err)
				}
				r := st.MigrationReceipts[gen]
				m := Mark{r.AtMs, "migration_receipt", gen}
				switch damage {
				case "kind":
					m.Kind = "delivery"
				case "timestamp":
					r.AtMs++
				case "predecessor":
					r.KeptRows = 0
					r.DroppedTelemetryRows = 1
				}
				p, err := marshalPatch(State{MigrationReceipts: map[string]MigrationReceipt{gen: r}})
				if err != nil {
					t.Fatal(err)
				}
				var prev string
				if err := b.db.QueryRow(`SELECT sha256 FROM book_events WHERE seq=1`).Scan(&prev); err != nil {
					t.Fatal(err)
				}
				if _, err := b.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET event_kind=?,payload_json=?,sha256=? WHERE seq=2`, m.Kind, p, digest(2, m, "book.MigrationReceipt", prev, p)); err != nil {
					t.Fatal(err)
				}
				if _, err := b.EventsSince(0, 0, 1); !errors.Is(err, notify.ErrBookCorrupt) {
					t.Fatalf("rehashed invalid receipt: %v", err)
				}
			}
			if _, err := b.ReadEventWindow(t.Context(), ""); !errors.Is(err, notify.ErrBookCorrupt) {
				t.Fatalf("downgraded: %v", err)
			}
			if p, g, err := EventPageFile(t.Context(), path, notify.Cursor{}, 1, nil); !errors.Is(err, notify.ErrBookCorrupt) || g != "" || p.NextCursor != "" {
				t.Fatalf("file downgraded: %+v %q %v", p, g, err)
			}
		})
	}
}

func tamperLastBookEvent(t *testing.T, b *Book, m Mark, typ string, patch State) {
	t.Helper()
	payload, err := marshalPatch(patch)
	if err != nil {
		t.Fatal(err)
	}
	var seq int
	var prev string
	if err := b.db.QueryRow(`SELECT seq, sha256_prev FROM book_events ORDER BY seq DESC LIMIT 1`).Scan(&seq, &prev); err != nil {
		t.Fatal(err)
	}
	hash := digest(seq, m, typ, prev, payload)
	if _, err := b.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET ts=?, entity_type=?, entity_id=?, event_kind=?, payload_json=?, sha256=? WHERE seq=?`,
		m.At, typ, m.ID, m.Kind, payload, hash, seq); err != nil {
		t.Fatal(err)
	}
	if err := ensureBookObjects(b.db); err != nil {
		t.Fatal(err)
	}
}

func requireRejectedByEventReadersAndOpen(t *testing.T, b *Book, path string) {
	t.Helper()
	if _, err := b.EventsSince(0, 0, 50); !errors.Is(err, notify.ErrBookCorrupt) {
		t.Fatalf("EventsSince accepted tampered event: %v", err)
	}
	if _, err := b.ReadEventWindow(t.Context(), ""); !errors.Is(err, notify.ErrBookCorrupt) {
		t.Fatalf("ReadEventWindow accepted tampered event: %v", err)
	}
	b.Close()
	if opened, err := Open(path); err == nil {
		opened.Close()
		t.Fatal("Open accepted tampered event")
	}
	if opened, err := OpenExisting(path); err == nil {
		opened.Close()
		t.Fatal("OpenExisting accepted tampered event")
	}
	if _, err := Verify(path); !errors.Is(err, ErrBookReduce) {
		t.Fatalf("Verify rejected with %v; want ErrBookReduce", err)
	}
}

// Sign a complete M1 seal. For the stale case, bind book.verify to the real
// prefix under an earlier head, so only the chain comparison can reject it.
func seedReplayMilestone(t *testing.T, b *Book, stale bool) Milestone {
	t.Helper()
	hash := func(label string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(label))) }
	manifest := MilestoneManifest{Phase: "M1", BuildSHA: hash("build")[:40]}
	if err := b.Change(100, "seed", func(x *Tx) error {
		for i := range 10 {
			project, task, id := fmt.Sprintf("project%d", i), fmt.Sprintf("task%d", i), fmt.Sprintf("P%d", i+1)
			sha := hash(task)[:40]
			x.Put(Project{ID: project})
			x.Put(Task{ID: task, Project: project, Status: "done", SHA: sha})
			x.Put(Proof{ID: id, Task: task, At: x.At, SHA: sha, ManifestSHA256: hash(project)})
			manifest.ProofIDs = append(manifest.ProofIDs, id)
			manifest.Artifacts = append(manifest.Artifacts, MilestoneArtifact{
				Project: project, ProofID: id, SHA: sha, ManifestSHA256: hash(project), Delivery: "native",
				DiffSHA256: hash(id + "diff"), BeforeSHA256: hash(id + "before"), AfterSHA256: hash(id + "after"),
				DeliverySHA256: hash(id + "delivery"), RollbackSHA256: hash(id + "rollback"), OwnerSHA256: hash(id + "owner"),
			})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	earlier := b.verified.hash
	if err := appendDoneEvent(b, 1); err != nil {
		t.Fatal(err)
	}
	manifest.ObservedAtMS = b.live.Last + 1
	manifest.SourceHead = b.verified.hash
	checksum := b.verified.checksum
	if stale {
		manifest.SourceHead = earlier
		raw, err := marshalProjection(b.live)
		if err != nil {
			t.Fatal(err)
		}
		checksum = projectionDigest(projectionFormat, b.live.Seq, earlier, b.live.Last, raw)
	}
	manifest.Checks = []MilestoneCheck{{Name: "book.verify", Passed: true, SHA256: checksum}}
	for _, slot := range []string{"hub", "worker", "peer-1", "peer-2"} {
		manifest.Hosts = append(manifest.Hosts, MilestoneHost{ID: slot, ObservedAt: [2]int64{100, 200}, Units: 2, Timers: 1, SHA256: hash(slot)})
	}
	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	seal, err := NewMilestone(manifest, fmt.Sprintf("%x", pub), fmt.Sprintf("%x", ed25519.Sign(key, manifest.SigningBytes())))
	if err != nil {
		t.Fatal(err)
	}
	seal.AtMS = manifest.ObservedAtMS
	if stale {
		payload, err := marshalPatch(State{Milestones: map[string]Milestone{seal.ID: seal}})
		if err != nil {
			t.Fatal(err)
		}
		if err := appendRawEvent(t, b, "book.Milestone", seal.ID, "milestone", payload); !errors.Is(err, ErrDenied) {
			t.Fatalf("replayFrom accepted stale milestone: %v", err)
		}
	} else if err := b.Change(seal.AtMS, "milestone", func(x *Tx) error { x.Put(seal); return nil }); err != nil {
		t.Fatal(err)
	}
	return seal
}

func TestEventsSinceMilestoneReplayParity(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		b, path := openTestEventsBook(t)
		seedReplayMilestone(t, b, false)
		if _, err := b.EventsSince(0, 0, 1); err != nil {
			t.Fatalf("EventsSince rejected valid milestone: %v", err)
		}
		if _, err := Verify(path); err != nil {
			t.Fatalf("Verify rejected valid milestone: %v", err)
		}
	})
	t.Run("source_head", func(t *testing.T) {
		b, _ := openTestEventsBook(t)
		seedReplayMilestone(t, b, true)
		if _, err := b.EventsSince(0, 0, 1); !errors.Is(err, notify.ErrBookCorrupt) || !strings.Contains(err.Error(), "milestone source head mismatch") {
			t.Fatalf("expected milestone source head corruption, got %v", err)
		}
	})
	t.Run("milestone_payload_without_mark_or_type", func(t *testing.T) {
		b, path := openTestEventsBook(t)
		seal := seedReplayMilestone(t, b, false)
		tamperLastBookEvent(t, b, Mark{At: seal.AtMS, Kind: "done", ID: "T1"}, "book.Task",
			State{Milestones: map[string]Milestone{seal.ID: seal}})
		requireRejectedByEventReadersAndOpen(t, b, path)
	})
	for _, tc := range []struct{ typ, kind string }{{"book.Milestone", "done"}, {"book.Task", "milestone"}} {
		t.Run(tc.typ+"_"+tc.kind, func(t *testing.T) {
			b, path := openTestEventsBook(t)
			if err := appendDoneEvent(b, 1); err != nil {
				t.Fatal(err)
			}
			tamperLastBookEvent(t, b, Mark{At: b.live.Last, Kind: tc.kind, ID: "T1"}, tc.typ, State{Tasks: b.live.Tasks})
			requireRejectedByEventReadersAndOpen(t, b, path)
		})
	}
}

func TestEventsSinceRejectsReleaseAndProofReplayParity(t *testing.T) {
	t.Run("piggybacked_release_steps", func(t *testing.T) {
		b, path, root := seedReleaseSteps(t)
		putStep(t, b, root)
		tamperLastBookEvent(t, b, Mark{At: root.At, Kind: "done", ID: "T2"}, "book.Task", State{
			Tasks:        map[string]Task{"T2": {ID: "T2", Status: "done"}},
			ReleaseSteps: map[string]ReleaseStep{root.ID: root},
		})
		requireRejectedByEventReadersAndOpen(t, b, path)
	})

	t.Run("release_step_type_without_steps", func(t *testing.T) {
		b, path, root := seedReleaseSteps(t)
		putStep(t, b, root)
		tamperLastBookEvent(t, b, Mark{At: root.At, Kind: "done", ID: "T2"}, "book.ReleaseStep", State{
			Tasks: map[string]Task{"T2": {ID: "T2", Status: "done"}},
		})
		requireRejectedByEventReadersAndOpen(t, b, path)
	})

	for _, tc := range []struct {
		name   string
		mutate func(*Mark)
	}{
		{"release_step_mark_id_mismatch", func(m *Mark) { m.ID = "mismatched" }},
		{"release_step_at_mismatch", func(m *Mark) { m.At++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, path, root := seedReleaseSteps(t)
			putStep(t, b, root)
			m := Mark{At: root.At, Kind: "release_step", ID: root.ID}
			tc.mutate(&m)
			tamperLastBookEvent(t, b, m, "book.ReleaseStep", State{ReleaseSteps: map[string]ReleaseStep{root.ID: root}})
			requireRejectedByEventReadersAndOpen(t, b, path)
		})
	}

	t.Run("mismatched_proof_at", func(t *testing.T) {
		b, path, root := seedReleaseSteps(t)
		putStep(t, b, root)
		last := root
		advance := func(stage string, e ReleaseEvidence) {
			t.Helper()
			intent := last.Intent(stage, last.At+1)
			putStep(t, b, intent)
			last = intent.Result(e, intent.At+1)
			putStep(t, b, last)
		}
		sha, base := root.SHA, root.Candidate.Base
		heads := ReleaseHeads{sha, sha, base}
		advance(ReleaseMerge, stepOK(ReleaseHeads{sha, base, base}))
		advance(ReleasePush, stepOK(heads))
		advance(ReleaseCI, stepOK(heads))
		deployed := ReleaseHeads{sha, sha, sha}
		advance(ReleaseDeploy, stepOK(deployed))
		advance(ReleaseSmoke, stepOK(deployed))
		proof, err := verifyTestState(t, b).ReleaseProof(root.ReleaseBinding)
		if err != nil {
			t.Fatal(err)
		}
		proof.ID = "P2"
		proof.At = last.At + 1
		if err := b.Change(proof.At, "proof", func(x *Tx) error { x.Put(proof); return nil }); err != nil {
			t.Fatal(err)
		}
		tamperLastBookEvent(t, b, Mark{At: proof.At + 1, Kind: "proof", ID: proof.ID}, "book.Proof",
			State{Proofs: map[string]Proof{proof.ID: proof}})
		requireRejectedByEventReadersAndOpen(t, b, path)
	})
}

func TestDeliveryFreezeRejectsUncertainPositionsAndRestores(t *testing.T) {
	b, path := openTestEventsBook(t)
	if err := appendDoneEvent(b, 1); err != nil {
		t.Fatal(err)
	}
	put := func(ref string) {
		t.Helper()
		if err := b.Change(0, "delivery", func(x *Tx) error {
			x.Put(Signal{ID: webhookID, Kind: "delivery", At: x.At, Ref: fmt.Sprintf(ref, x.At)})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, ref := range []string{
		`{"acked_cursor":"1:0","max_served_cursor":"1:0","updated_at":%d,"generation":"wrong"}`,
		`{"acked_cursor":"1:0","acked_cursor":"1:0","max_served_cursor":"1:0","updated_at":%d}`,
		`{"acked_cursor":"0:0","max_served_cursor":"0:0","updated_at":%d}`,
		`{"acked_cursor":"1:1","max_served_cursor":"1:1","updated_at":%d}`,
		`{"acked_cursor":"1:0","max_served_cursor":"1:0","updated_at":%d,"last_error":"HTTP_400"}`,
	} {
		put(ref)
		if err := b.FreezeDeliveries(t.Context(), []string{"webhook"}); !errors.Is(err, ErrBookBusy) {
			t.Fatalf("uncertain checkpoint: %v", err)
		}
	}
	put(`{"acked_cursor":"1:0","max_served_cursor":"1:0","updated_at":%d}`)
	prior, err := b.ReadEventWindow(t.Context(), "webhook")
	if err != nil {
		t.Fatal(err)
	}
	for _, list := range [][]string{nil, {"webhook", "webhook"}, {"webhook", "unknown"}, {"Webhook"}} {
		if err := b.FreezeDeliveries(t.Context(), list); !errors.Is(err, notify.ErrInvalidConsumer) {
			t.Fatalf("preflight %v: %v", list, err)
		}
	}
	if err := b.FreezeDeliveries(t.Context(), []string{"webhook"}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(0, "delivery", func(x *Tx) error { return prior.CheckState(x.State) }); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("stale write: %v", err)
	}
	b.Close()
	if _, _, err := EventPageFile(t.Context(), path, notify.Cursor{}, 1, nil); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("frozen file reader: %v", err)
	}
	b, err = OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.ReadEventWindow(t.Context(), "webhook"); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("restart lost freeze: %v", err)
	}
	if err := b.ResumeDeliveries(t.Context()); err != nil {
		t.Fatal(err)
	}
	resumed, err := b.ReadEventWindow(t.Context(), "webhook")
	if err != nil || resumed.Signal != prior.Signal {
		t.Fatalf("rollback changed checkpoint: %+v %v", resumed.Signal, err)
	}
	if err := b.FreezeDeliveries(t.Context(), []string{"webhook"}); err != nil {
		t.Fatal(err)
	}
	// Source drift after the freeze cannot be silently assigned a new generation.
	if err := appendDoneEvent(b, 2); err != nil {
		t.Fatal(err)
	}
	eventTestReceipt(t, b)
	if _, err := b.ReadEventWindow(t.Context(), "webhook"); !errors.Is(err, notify.ErrBookCorrupt) {
		t.Fatalf("accepted uncertain map: %v", err)
	}
	if _, _, err := EventPageFile(t.Context(), path, notify.Cursor{}, 1, nil); !errors.Is(err, notify.ErrBookCorrupt) {
		t.Fatalf("read-only bridge accepted source drift: %v", err)
	}
}

func TestDeliveryIdentityAndSilentBoundaries(t *testing.T) {
	for _, hasEvent := range []bool{false, true} {
		t.Run(fmt.Sprintf("event=%t", hasEvent), func(t *testing.T) {
			b, path := openTestEventsBook(t)
			if hasEvent {
				if err := appendDoneEvent(b, 1); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.Change(0, "seed", func(x *Tx) error { x.Put(Project{ID: "df"}); return nil }); err != nil {
				t.Fatal(err)
			}
			// A bootstrap can confirm a silent row, not the row that emitted
			// the last event. Both cases must have a nonzero resume cursor.
			if err := b.Change(0, "delivery", func(x *Tx) error {
				ref := fmt.Sprintf(`{"acked_cursor":"%d:0","max_served_cursor":"%d:0","updated_at":%d}`, x.Seq, x.Seq, x.At)
				x.Put(Signal{ID: "delivery:reader", Kind: "delivery", At: x.At, Ref: ref})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := b.FreezeDeliveries(t.Context(), []string{"reader"}); err != nil {
				t.Fatal(err)
			}
			s, err := b.View(0)
			if err != nil {
				t.Fatal(err)
			}
			gen := strings.Repeat("e", 64)
			if err := b.Change(s.Last+1, "migration_receipt", func(x *Tx) error {
				x.Put(MigrationReceipt{ID: gen, SourceHeadSHA256: gen, BackupSHA256: strings.Repeat("b", 64), PolicyVersion: migrationPolicy, SourceSeq: x.Seq, KeptRows: x.Seq, AtMs: x.At})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := appendDoneEvent(b, 2); err != nil {
				t.Fatal(err)
			}
			win, err := b.ReadEventWindow(t.Context(), "reader")
			if err != nil {
				t.Fatal(err)
			}
			ds, mapped, err := win.Delivery(win.Signal)
			if err != nil || !mapped || ds.Generation != gen || ds.AckedCursor != ds.MaxServedCursor {
				t.Fatalf("checkpoint: %+v %t %v", ds, mapped, err)
			}
			after, err := notify.ParseCursor(ds.AckedCursor)
			if err != nil || after.IsBootstrap() {
				t.Fatalf("unsafe resume: %+v %v", after, err)
			}
			p, g, err := EventPageFile(t.Context(), path, after, 50, []string{gen})
			if err != nil || g != gen || len(p.Events) != 1 || p.Events[0].Task != "T2" {
				t.Fatalf("resume: %+v %v", p, err)
			}
			late := win.Signal
			late.Ref = strings.Replace(late.Ref, strconv.FormatInt(late.At, 10), strconv.FormatInt(s.Last+2, 10), 1)
			late.At = s.Last + 2
			if _, _, err := win.Delivery(late); !errors.Is(err, notify.ErrCursorGeneration) {
				t.Fatalf("late old-generation writer: %v", err)
			}
			if !hasEvent {
				return
			}
			// Deliberately change each coordinate without changing any numeric
			// cursor; the retained in-range position must not be sufficient.
			for _, mutate := range []func(*notify.EventIdentity){
				func(k *notify.EventIdentity) { k.Kind = notify.KindTaskFailed },
				func(k *notify.EventIdentity) { k.Entity = "another" },
				func(k *notify.EventIdentity) { k.AtMs++ },
				func(k *notify.EventIdentity) { k.Ordinal++ },
			} {
				state, err := b.View(0)
				if err != nil {
					t.Fatal(err)
				}
				seal := win.seal
				mutate(&seal.Identity)
				raw, err := json.Marshal(seal)
				if err != nil {
					t.Fatal(err)
				}
				sig := state.Signals[deliveryFenceID]
				sig.Ref = string(raw)
				state.Signals[deliveryFenceID] = sig
				copy := win
				if err := copy.bind(state); !errors.Is(err, notify.ErrBookCorrupt) {
					t.Fatalf("accepted false identity %+v: %v", seal, err)
				}
			}
		})
	}
}

func TestEventsSinceGoldenAllSevenKindsAndReplayImmutability(t *testing.T) {
	b, dbPath := openTestEventsBook(t)
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	sha4 := strings.Repeat("4", 40)
	sha5 := strings.Repeat("5", 40)

	// seq 1: seed projects (emits 0 events).
	if err := b.Change(1000, "seed", func(x *Tx) error {
		x.Put(Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		x.Put(Project{ID: "catalog", Name: "Catalog", Rank: 2, Slots: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// seq 2: spec_review_completed (with explicit Summary and with empty Summary fallback).
	if err := b.Change(2000, "spec_review", func(x *Tx) error {
		if _, err := x.RecordSpecReview(SpecReview{
			Project:       "darkfactory",
			CaseID:        "case-a4b",
			Round:         1,
			SpecPath:      "docs/spec.md",
			Status:        "revise",
			OpenFindings:  1,
			Findings:      []SpecFinding{{ID: "F1", Status: "open"}},
			Summary:       "Round 1 found 1 finding",
			ReportRelPath: "darkfactory/SR1.md",
			LogSource:     "/home/" + "owner/transcript.jsonl",
		}); err != nil {
			return err
		}
		if _, err := x.RecordSpecReview(SpecReview{
			Project:    "darkfactory",
			CaseID:     "case-a4b",
			PreviousID: "SR1",
			Round:      2,
			SpecPath:   "docs/spec.md",
			Status:     "pass",
			Summary:    "",
		}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// seq 3: fast_track_submitted (new task with FastTrack=true, queued).
	if err := b.Change(3000, "enqueue", func(x *Tx) error {
		x.Put(Task{
			ID:           "T1",
			Project:      "darkfactory",
			Request:      "R1",
			SpecReviewID: "SR2",
			Title:        "Hotfix parser bug",
			Role:         "worker",
			Status:       "queued",
			SHA:          sha1,
			FastTrack:    true,
			Created:      3000,
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// seq 4: task_done (T1 transitions queued -> done; must NOT re-emit fast_track_submitted).
	if err := b.Change(4000, "done", func(x *Tx) error {
		t1 := x.Tasks["T1"]
		t1.Status = "done"
		t1.SHA = sha2
		x.Put(t1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// seq 5: updating an already-done task MUST NOT re-emit task_done.
	if err := b.Change(5000, "release", func(x *Tx) error {
		t1 := x.Tasks["T1"]
		t1.Release = "verified_in_book"
		t1.Verified = sha2
		x.Put(t1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// seq 6: task_failed (T2 created running in seq 5? Create running first, then fail).
	if err := b.Change(6000, "seed-t2", func(x *Tx) error {
		x.Put(Task{ID: "T2", Project: "darkfactory", Request: "R2", SpecReviewID: "SR2", Title: "T2 original title", Role: "worker", Status: "running", SHA: sha2})
		x.Put(Task{ID: "T3", Project: "darkfactory", Request: "R3", SpecReviewID: "SR2", Title: "T3 rework task", Role: "worker", Status: "running", SHA: sha3})
		x.Put(Task{ID: "T4", Project: "catalog", Request: "R4", SpecReviewID: "SR2", Title: "T4 release task", Role: "release", Status: "releasing", SHA: sha4})
		x.Put(Task{ID: "T5", Project: "catalog", Request: "R5", SpecReviewID: "", Title: "T5 waiting task", Role: "worker", Status: "running", SHA: sha5})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// seq 7: task_failed (uses Feedback over Title).
	if err := b.Change(7000, "fail", func(x *Tx) error {
		t2 := x.Tasks["T2"]
		t2.Status = "failed"
		t2.Feedback = "L1 failed on race detector"
		x.Put(t2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// seq 8: rework_limit (open decision question with REWORK_LIMIT prefix + task waiting_owner -> single-winner rework_limit).
	if err := b.Change(8000, "rework-limit", func(x *Tx) error {
		return x.Ask(x.Tasks["T3"], "decision", "REWORK_LIMIT · Exhausted rework attempts", false)
	}); err != nil {
		t.Fatal(err)
	}

	// seq 9: red_stop via release_confirm + waiting_owner -> single-winner red_stop with status "open" & summary q.Text.
	if err := b.Change(9000, "release-confirm", func(x *Tx) error {
		return x.Ask(x.Tasks["T4"], "release_confirm", "HARDENED_RELEASE · Confirm push and deploy?", false)
	}); err != nil {
		t.Fatal(err)
	}

	// seq 10: task_waiting_owner (auth question does NOT suppress task_waiting_owner; empty Feedback falls back to Title).
	if err := b.Change(10000, "auth-wait", func(x *Tx) error {
		return x.Ask(x.Tasks["T5"], "auth", "Refresh provider credentials", false)
	}); err != nil {
		t.Fatal(err)
	}

	gotBefore, err := b.EventsSince(1, 0, 50)
	if err != nil {
		t.Fatalf("EventsSince(1,0,50): %v", err)
	}

	wantJSONs := []string{
		`{"cursor":"2:0","seq":2,"idx":0,"at_ms":2000,"kind":"spec_review_completed","project":"darkfactory","task":"","request":"","spec_review":"SR1","sha":"","status":"revise","summary":"Round 1 found 1 finding"}`,
		`{"cursor":"2:1","seq":2,"idx":1,"at_ms":2000,"kind":"spec_review_completed","project":"darkfactory","task":"","request":"","spec_review":"SR2","sha":"","status":"pass","summary":"case-a4b round 2 pass"}`,
		`{"cursor":"3:0","seq":3,"idx":0,"at_ms":3000,"kind":"fast_track_submitted","project":"darkfactory","task":"T1","request":"R1","spec_review":"SR2","sha":"` + sha1 + `","status":"queued","summary":"Hotfix parser bug"}`,
		`{"cursor":"4:0","seq":4,"idx":0,"at_ms":4000,"kind":"task_done","project":"darkfactory","task":"T1","request":"R1","spec_review":"SR2","sha":"` + sha2 + `","status":"done","summary":"Hotfix parser bug"}`,
		`{"cursor":"7:0","seq":7,"idx":0,"at_ms":7000,"kind":"task_failed","project":"darkfactory","task":"T2","request":"R2","spec_review":"SR2","sha":"` + sha2 + `","status":"failed","summary":"L1 failed on race detector"}`,
		`{"cursor":"8:0","seq":8,"idx":0,"at_ms":8000,"kind":"rework_limit","project":"darkfactory","task":"T3","request":"R3","spec_review":"SR2","sha":"` + sha3 + `","status":"open","summary":"REWORK_LIMIT · Exhausted rework attempts"}`,
		`{"cursor":"9:0","seq":9,"idx":0,"at_ms":9000,"kind":"red_stop","project":"catalog","task":"T4","request":"R4","spec_review":"SR2","sha":"` + sha4 + `","status":"open","summary":"HARDENED_RELEASE · Confirm push and deploy?"}`,
		`{"cursor":"10:0","seq":10,"idx":0,"at_ms":10000,"kind":"task_waiting_owner","project":"catalog","task":"T5","request":"R5","spec_review":"","sha":"` + sha5 + `","status":"waiting_owner","summary":"T5 waiting task"}`,
	}
	if len(gotBefore.Events) != len(wantJSONs) {
		t.Fatalf("got %d events, want %d: %+v", len(gotBefore.Events), len(wantJSONs), gotBefore.Events)
	}
	for i, wantRaw := range wantJSONs {
		gotRaw, err := json.Marshal(gotBefore.Events[i])
		if err != nil {
			t.Fatal(err)
		}
		if string(gotRaw) != wantRaw {
			t.Fatalf("event[%d] golden mismatch:\ngot:  %s\nwant: %s", i, string(gotRaw), wantRaw)
		}
	}

	// seq 11: heavily mutate ALL tasks and answer ALL open questions AFTER seq 10.
	if err := b.Change(11000, "mutate-later", func(x *Tx) error {
		for _, id := range []string{"T1", "T2", "T3", "T4", "T5"} {
			tk := x.Tasks[id]
			tk.Title = "MUTATED LATER " + id
			tk.Feedback = "MUTATED FEEDBACK " + id
			tk.SHA = strings.Repeat("f", 40)
			tk.Request = "R_MUTATED"
			tk.SpecReviewID = "SR_MUTATED"
			x.Put(tk)
		}
		for _, q := range x.Questions {
			q.Status = "answered"
			q.Text = "MUTATED QUESTION TEXT"
			x.Put(q)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Replaying from 1:0 MUST return byte-for-byte identical JSON for every earlier cursor (seqs 2..10).
	gotAfter, err := b.EventsSince(1, 0, 50)
	if err != nil {
		t.Fatalf("EventsSince after mutation: %v", err)
	}
	if gotAfter.HeadSeq != 11 {
		t.Fatalf("head_seq=%d, want 11", gotAfter.HeadSeq)
	}
	if len(gotAfter.Events) != len(wantJSONs) {
		t.Fatalf("got %d events after mutation, want %d", len(gotAfter.Events), len(wantJSONs))
	}
	for i, wantRaw := range wantJSONs {
		gotRaw, _ := json.Marshal(gotAfter.Events[i])
		if string(gotRaw) != wantRaw {
			t.Fatalf("post-mutation replay mismatch at event[%d]:\ngot:  %s\nwant: %s", i, string(gotRaw), wantRaw)
		}
	}

	// Verify read-only EventsSinceFile returns identical results.
	roResp, err := EventsSinceFile(context.Background(), dbPath, 1, 0, 50)
	if err != nil {
		t.Fatalf("EventsSinceFile: %v", err)
	}
	if !reflect.DeepEqual(roResp, gotAfter) {
		t.Fatalf("EventsSinceFile mismatch:\ngot:  %+v\nwant: %+v", roResp, gotAfter)
	}
}

func TestEventsSinceTamperRejectionBeforeAtAndAfterCursor(t *testing.T) {
	seedBook := func(t *testing.T) *Book {
		t.Helper()
		b, _ := openTestEventsBook(t)
		for i := 1; i <= 5; i++ {
			id := fmt.Sprintf("T%d", i)
			if err := b.Change(int64(i*1000), "step", func(x *Tx) error {
				x.Put(Task{ID: id, Project: "df", Request: "R1", Title: "Task " + id, Status: "done"})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Warm b.live cache via View(0) to prove EventsSince NEVER skips genesis verification.
		if _, err := b.View(0); err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("inert_trigger_unchanged_schema_and_head", func(t *testing.T) {
		b := seedBook(t)
		if _, err := b.db.Exec(`DROP TRIGGER immutable;
			CREATE TRIGGER immutable BEFORE UPDATE ON book_events BEGIN SELECT 1; END`); err != nil {
			t.Fatal(err)
		}
		if _, err := b.EventsSince(0, 0, 50); err != nil {
			t.Fatal(err)
		}
		if _, _, err := b.InspectCursor(3, 0); err != nil {
			t.Fatal(err)
		}
		// Only the payload changes after warmup, not the schema or any stored hash.
		if _, err := b.db.Exec(`UPDATE book_events SET payload_json = replace(CAST(payload_json AS TEXT), 'Task T1', 'Tampered') WHERE seq = 1`); err != nil {
			t.Fatal(err)
		}
		if _, err := b.EventsSince(3, 0, 50); !errors.Is(err, notify.ErrBookCorrupt) {
			t.Errorf("EventsSince accepted warm prefix tamper: %v", err)
		}
		if _, _, err := b.InspectCursor(3, 0); !errors.Is(err, notify.ErrBookCorrupt) {
			t.Errorf("InspectCursor accepted prefix tamper: %v", err)
		}
	})

	t.Run("tampered_seq_before_afterSeq", func(t *testing.T) {
		b := seedBook(t)
		if _, err := b.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET payload_json = replace(CAST(payload_json AS TEXT), 'Task T1', 'Tampered') WHERE seq = 1`); err != nil {
			t.Fatal(err)
		}
		if _, err := b.EventsSince(3, 0, 50); !errors.Is(err, notify.ErrBookCorrupt) {
			t.Fatalf("expected ErrBookCorrupt for seq<afterSeq tamper, got %v", err)
		}
		if _, _, err := b.InspectCursor(3, 0); !errors.Is(err, notify.ErrBookCorrupt) {
			t.Fatalf("InspectCursor expected ErrBookCorrupt, got %v", err)
		}
	})

	t.Run("tampered_seq_after_afterSeq_even_with_limit_1", func(t *testing.T) {
		b := seedBook(t)
		if _, err := b.db.Exec(`DROP TRIGGER immutable; UPDATE book_events SET ts = ts + 1 WHERE seq = 5`); err != nil {
			t.Fatal(err)
		}
		// Even though limit=1 would be satisfied at seq=2, full genesis-to-head verification MUST reject seq=5 tamper.
		if _, err := b.EventsSince(1, 0, 1); !errors.Is(err, notify.ErrBookCorrupt) {
			t.Fatalf("expected ErrBookCorrupt for seq>afterSeq tamper, got %v", err)
		}
	})

	t.Run("deleted_row_gap", func(t *testing.T) {
		b := seedBook(t)
		if _, err := b.db.Exec(`DROP TRIGGER permanent; DELETE FROM book_events WHERE seq = 2`); err != nil {
			t.Fatal(err)
		}
		if _, err := b.EventsSince(0, 0, 50); !errors.Is(err, notify.ErrBookCorrupt) {
			t.Fatalf("expected ErrBookCorrupt for deleted seq=2, got %v", err)
		}
	})
}

func TestEventsSinceBootstrapPaginationCursorBoundsAndRedaction(t *testing.T) {
	b, _ := openTestEventsBook(t)

	// 1. Empty book bootstrap.
	emptyResp, err := b.EventsSince(0, 0, 50)
	if err != nil {
		t.Fatalf("empty bootstrap: %v", err)
	}
	if emptyResp.Cursor != "0:0" || emptyResp.NextCursor != "0:0" || emptyResp.HeadSeq != 0 || emptyResp.HasMore || len(emptyResp.Events) != 0 || len(emptyResp.RecentEvents) != 0 {
		t.Fatalf("unexpected empty bootstrap: %+v", emptyResp)
	}
	if _, err := b.EventsSince(1, 0, 50); !errors.Is(err, notify.ErrInvalidCursor) {
		t.Fatalf("empty book after=1:0 got %v, want ErrInvalidCursor", err)
	}
	if _, err := b.EventsSince(0, 1, 50); !errors.Is(err, notify.ErrInvalidCursor) {
		t.Fatalf("after=0:1 got %v, want ErrInvalidCursor", err)
	}
	if _, err := b.EventsSince(0, 0, 0); !errors.Is(err, notify.ErrInvalidLimit) {
		t.Fatalf("limit=0 got %v, want ErrInvalidLimit", err)
	}

	// 2. Seed seq 1 (3 events in one tx, incl. sensitive summary & >180 runes summary) and seq 2 (empty tx).
	secretVal := rand.Text()
	longTitle := strings.Repeat("Д", 200)
	if err := b.Change(1000, "multi", func(x *Tx) error {
		x.Put(Task{ID: "T1", Project: "alpha", Request: "R1", Title: "Clean task", Status: "done"})
		x.Put(Task{ID: "T2", Project: "alpha", Request: "R1", Title: "Secret sk-" + secretVal, Status: "done"})
		x.Put(Task{ID: "T3", Project: "beta", Request: "R1", Title: longTitle, Status: "done"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Change(2000, "heartbeat", func(x *Tx) error {
		x.Put(Signal{ID: "hb", Kind: "heartbeat", Ref: "ok", At: 2000})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Bootstrap on empty-tx head (seq 2 has k=0 -> next_cursor="2:0").
	bootEmptyHead, err := b.EventsSince(0, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if bootEmptyHead.NextCursor != "2:0" || bootEmptyHead.HeadSeq != 2 || bootEmptyHead.HasMore || len(bootEmptyHead.Events) != 0 {
		t.Fatalf("unexpected empty-tx head bootstrap: %+v", bootEmptyHead)
	}
	if len(bootEmptyHead.RecentEvents) != 3 {
		t.Fatalf("expected 3 recent_events, got %d", len(bootEmptyHead.RecentEvents))
	}
	// Verify sensitive redaction + 180-rune truncation kept exact cursors 1:0, 1:1, 1:2.
	if bootEmptyHead.RecentEvents[0].Cursor != "1:0" || bootEmptyHead.RecentEvents[0].Summary != "Clean task" {
		t.Fatalf("unexpected recent[0]: %+v", bootEmptyHead.RecentEvents[0])
	}
	if bootEmptyHead.RecentEvents[1].Cursor != "1:1" || bootEmptyHead.RecentEvents[1].Summary != "[redacted]" {
		t.Fatalf("unexpected recent[1]: %+v", bootEmptyHead.RecentEvents[1])
	}
	if bootEmptyHead.RecentEvents[2].Cursor != "1:2" || utf8.RuneCountInString(bootEmptyHead.RecentEvents[2].Summary) != 180 || !strings.HasSuffix(bootEmptyHead.RecentEvents[2].Summary, "…") {
		t.Fatalf("unexpected recent[2]: %+v", bootEmptyHead.RecentEvents[2])
	}

	// Cursor bounds checks against seq=1 (k=3) and seq=2 (k=0) and head_seq=2.
	for _, bad := range []notify.Cursor{
		{Seq: 0, Idx: 1},
		{Seq: 1, Idx: 3}, // seq:k for k=3
		{Seq: 2, Idx: 1}, // seq:1 for k=0
		{Seq: 3, Idx: 0}, // head_seq+1:0
	} {
		if _, err := b.EventsSince(bad.Seq, bad.Idx, 50); !errors.Is(err, notify.ErrInvalidCursor) {
			t.Fatalf("EventsSince(%s) got %v, want ErrInvalidCursor", bad, err)
		}
		if _, _, err := b.InspectCursor(bad.Seq, bad.Idx); !errors.Is(err, notify.ErrInvalidCursor) {
			t.Fatalf("InspectCursor(%s) got %v, want ErrInvalidCursor", bad, err)
		}
	}

	// InspectCursor on valid cursors.
	headSeq, bootCur, err := b.InspectCursor(2, 0)
	if err != nil || headSeq != 2 || bootCur != (notify.Cursor{Seq: 2, Idx: 0}) {
		t.Fatalf("InspectCursor(2,0) = (%d, %s, %v)", headSeq, bootCur, err)
	}

	// Caught-up non-bootstrap at 1:2 (even though head_seq is 2!) keeps next_cursor == "1:2".
	caughtUp, err := b.EventsSince(1, 2, 50)
	if err != nil {
		t.Fatal(err)
	}
	if caughtUp.NextCursor != "1:2" || caughtUp.HeadSeq != 2 || caughtUp.HasMore || len(caughtUp.Events) != 0 || len(caughtUp.RecentEvents) != 0 {
		t.Fatalf("unexpected caught-up response: %+v", caughtUp)
	}

	// Caught-up non-bootstrap at empty-tx head 2:0 keeps next_cursor == "2:0".
	caughtUpEmpty, err := b.EventsSince(2, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if caughtUpEmpty.NextCursor != "2:0" || caughtUpEmpty.HasMore || len(caughtUpEmpty.Events) != 0 {
		t.Fatalf("unexpected caught-up empty-tx response: %+v", caughtUpEmpty)
	}

	// 3. Add seq 3 with 3 events in a single transaction, then paginate with limit=1 from 2:0.
	if err := b.Change(3000, "triple", func(x *Tx) error {
		x.Put(Task{ID: "T10", Project: "p1", Title: "First", Status: "done"})
		x.Put(Task{ID: "T11", Project: "p1", Title: "Second", Status: "done"})
		x.Put(Task{ID: "T12", Project: "p1", Title: "Third", Status: "done"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	p1, err := b.EventsSince(2, 0, 1)
	if err != nil || len(p1.Events) != 1 || p1.Events[0].Cursor != "3:0" || p1.NextCursor != "3:0" || !p1.HasMore {
		t.Fatalf("limit=1 page 1: resp=%+v err=%v", p1, err)
	}
	p2, err := b.EventsSince(3, 0, 1)
	if err != nil || len(p2.Events) != 1 || p2.Events[0].Cursor != "3:1" || p2.NextCursor != "3:1" || !p2.HasMore {
		t.Fatalf("limit=1 page 2: resp=%+v err=%v", p2, err)
	}
	p3, err := b.EventsSince(3, 1, 1)
	if err != nil || len(p3.Events) != 1 || p3.Events[0].Cursor != "3:2" || p3.NextCursor != "3:2" || p3.HasMore {
		t.Fatalf("limit=1 page 3: resp=%+v err=%v", p3, err)
	}
	p4, err := b.EventsSince(3, 2, 1)
	if err != nil || len(p4.Events) != 0 || p4.NextCursor != "3:2" || p4.HasMore {
		t.Fatalf("limit=1 page 4 (caught up): resp=%+v err=%v", p4, err)
	}

	// Bootstrap on non-empty head (seq 3 has 3 events -> next_cursor="3:2").
	bootNonEmpty, err := b.EventsSince(0, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if bootNonEmpty.NextCursor != "3:2" || len(bootNonEmpty.RecentEvents) != 2 || bootNonEmpty.RecentEvents[0].Cursor != "3:1" || bootNonEmpty.RecentEvents[1].Cursor != "3:2" {
		t.Fatalf("unexpected non-empty head bootstrap with limit=2: %+v", bootNonEmpty)
	}

	// 4. Add 22 more single-event transactions (total 28 events) and verify bootstrap recent_events clamps at 20 latest ascending events even with limit=50.
	for i := range 22 {
		tid := fmt.Sprintf("TB%02d", i+1)
		if err := b.Change(int64(4000+i), "extra", func(x *Tx) error {
			x.Put(Task{ID: tid, Project: "p1", Title: "Extra " + tid, Status: "done"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	bootCap20, err := b.EventsSince(0, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if bootCap20.HeadSeq != 25 || bootCap20.NextCursor != "25:0" || len(bootCap20.RecentEvents) != 20 {
		t.Fatalf("expected 20 latest recent_events at head 25, got head=%d next=%s len=%d", bootCap20.HeadSeq, bootCap20.NextCursor, len(bootCap20.RecentEvents))
	}
	if bootCap20.RecentEvents[0].Cursor != "6:0" || bootCap20.RecentEvents[19].Cursor != "25:0" {
		t.Fatalf("expected ascending latest range 6:0..25:0, got %s..%s", bootCap20.RecentEvents[0].Cursor, bootCap20.RecentEvents[19].Cursor)
	}
}

func TestEventsSinceQuestionOnlyFallbackAndBlockAndFeedbackFallbacks(t *testing.T) {
	b, _ := openTestEventsBook(t)
	shaOrig := strings.Repeat("7", 40)

	// seq 1: project + running tasks (0 events).
	if err := b.Change(1000, "seed", func(x *Tx) error {
		x.Put(Project{ID: "df", Name: "DF", Rank: 1, Slots: 2})
		x.Put(Task{ID: "T_QONLY", Project: "df", Request: "R_ORIG", SpecReviewID: "SR1", Title: "Original QOnly", Role: "worker", Status: "running", SHA: shaOrig})
		x.Put(Task{ID: "T_FAIL_NO_FB", Project: "df", Request: "R_F", Title: "Fallback fail title", Role: "worker", Status: "running", SHA: shaOrig})
		x.Put(Task{ID: "T_WAIT_FB", Project: "df", Request: "R_W", Title: "Ignored wait title", Role: "worker", Status: "running", SHA: shaOrig})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// seq 2: SpecReview status="block" + Question-only write (Task NOT rewritten in seq 2, empty q.Project & q.SHA fall back to stateAtSeq.Tasks["T_QONLY"]).
	if err := b.Change(2000, "q-only-and-block", func(x *Tx) error {
		if _, err := x.RecordSpecReview(SpecReview{
			Project:      "df",
			CaseID:       "case-block",
			Round:        1,
			SpecPath:     "docs/block.md",
			Status:       "block",
			OpenFindings: 1,
			Findings:     []SpecFinding{{ID: "B1", Status: "open"}},
			Summary:      "Security block",
		}); err != nil {
			return err
		}
		x.Put(Question{ID: "Q_ONLY", Task: "T_QONLY", Project: "", Kind: "red_stop", Text: "Stop from stateAtSeq", SHA: "", Status: "open", At: 2000})
		tFail := x.Tasks["T_FAIL_NO_FB"]
		tFail.Status = "failed"
		tFail.Feedback = ""
		x.Put(tFail)
		tWait := x.Tasks["T_WAIT_FB"]
		tWait.Status = "waiting_owner"
		tWait.Feedback = "Explicit wait feedback"
		x.Put(tWait)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	before, err := b.EventsSince(1, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Events) != 4 {
		t.Fatalf("got %d events, want 4: %+v", len(before.Events), before.Events)
	}
	// Ordered by (project="df", kind_rank, entity_id):
	// 0: spec_review_completed (SR1, status=block)
	// 1: task_failed (T_FAIL_NO_FB, summary="Fallback fail title")
	// 2: red_stop (T_QONLY, project="df", request="R_ORIG", spec_review="SR1", sha=shaOrig)
	// 3: task_waiting_owner (T_WAIT_FB, summary="Explicit wait feedback")
	if before.Events[0].Kind != notify.KindSpecReviewCompleted || before.Events[0].Status != "block" {
		t.Fatalf("event[0] mismatch: %+v", before.Events[0])
	}
	if before.Events[1].Kind != notify.KindTaskFailed || before.Events[1].Summary != "Fallback fail title" {
		t.Fatalf("event[1] mismatch: %+v", before.Events[1])
	}
	if before.Events[2].Kind != notify.KindRedStop || before.Events[2].Project != "df" || before.Events[2].Request != "R_ORIG" || before.Events[2].SpecReview != "SR1" || before.Events[2].SHA != shaOrig {
		t.Fatalf("event[2] question-only stateAtSeq fallback mismatch: %+v", before.Events[2])
	}
	if before.Events[3].Kind != notify.KindTaskWaitingOwner || before.Events[3].Summary != "Explicit wait feedback" {
		t.Fatalf("event[3] mismatch: %+v", before.Events[3])
	}

	// seq 3: mutate T_QONLY post-seq and verify seq 2 event still reflects stateAtSeq (seq 2), never seq 3.
	if err := b.Change(3000, "post-seq-mutate", func(x *Tx) error {
		tk := x.Tasks["T_QONLY"]
		tk.Project = "mutated-proj"
		tk.Request = "R_FUTURE"
		tk.SpecReviewID = "SR_FUTURE"
		tk.SHA = strings.Repeat("9", 40)
		x.Put(tk)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after, err := b.EventsSince(1, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after.Events, before.Events) {
		t.Fatalf("post-seq mutation altered Question-only projection:\nbefore: %+v\nafter:  %+v", before.Events, after.Events)
	}
}

func TestEventsSince64KiBEventBoundaryPagination(t *testing.T) {
	b, _ := openTestEventsBook(t)

	// seq 1: anchor tx (0 events).
	if err := b.Change(1000, "seed", func(x *Tx) error {
		x.Put(Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// seq 2..101: 100 events with 180-rune 4-byte emoji summaries (~95 KiB total > 64 KiB).
	const totalEvents = 100
	baseTitle := strings.Repeat("🔥", 174)
	for i := range totalEvents {
		tid := fmt.Sprintf("T%03d", i+1)
		title := fmt.Sprintf("%s#%04d", baseTitle, i+1)
		if err := b.Change(int64(2000+i), "bulk", func(x *Tx) error {
			x.Put(Task{
				ID:           tid,
				Project:      "darkfactory",
				Request:      "R1",
				SpecReviewID: "SR1",
				SHA:          strings.Repeat("a", 40),
				Title:        title,
				Status:       "done",
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	var all []notify.Event
	cur := notify.Cursor{Seq: 1, Idx: 0}
	pages := 0
	for {
		resp, err := b.EventsSince(cur.Seq, cur.Idx, 100)
		if err != nil {
			t.Fatalf("page %d after %s: %v", pages, cur, err)
		}
		raw, err := json.Marshal(resp)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > notify.MaxPayloadBytes {
			t.Fatalf("page %d exceeded 64 KiB: %d bytes", pages, len(raw))
		}
		if len(resp.Events) == 0 {
			t.Fatalf("page %d returned 0 events before finishing", pages)
		}
		all = append(all, resp.Events...)
		pages++
		nextCur, err := notify.ParseCursor(resp.NextCursor)
		if err != nil {
			t.Fatalf("invalid next_cursor %q: %v", resp.NextCursor, err)
		}
		if nextCur.String() != resp.Events[len(resp.Events)-1].Cursor {
			t.Fatalf("next_cursor=%q != last event cursor=%q", nextCur, resp.Events[len(resp.Events)-1].Cursor)
		}
		cur = nextCur
		if !resp.HasMore {
			break
		}
		if pages > 10 {
			t.Fatalf("too many pages (%d)", pages)
		}
	}

	if pages < 2 {
		t.Fatalf("expected 64 KiB cap to split 100 events into >=2 pages, got %d", pages)
	}
	if len(all) != totalEvents {
		t.Fatalf("got %d total events across %d pages, want %d", len(all), pages, totalEvents)
	}
	for i, ev := range all {
		wantCur := fmt.Sprintf("%d:0", i+2)
		wantTask := fmt.Sprintf("T%03d", i+1)
		if ev.Cursor != wantCur || ev.Task != wantTask {
			t.Fatalf("event[%d] mismatch: got (%s, %s), want (%s, %s)", i, ev.Cursor, ev.Task, wantCur, wantTask)
		}
	}
}

func TestEventsSinceIndexIncrementalParity(t *testing.T) {
	b, path := openTestEventsBook(t)
	if err := b.Change(1000, "seed", func(x *Tx) error {
		x.Put(Task{ID: "T1", Status: "done", FastTrack: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if head, cur, err := b.InspectCursor(1, 1); err != nil || head != 1 || cur != (notify.Cursor{Seq: 1, Idx: 1}) {
		t.Fatalf("cold inspection: %d %v %v", head, cur, err)
	}
	warm := b.events
	if warm == nil || warm.s.Seq != 1 || len(warm.events) != 2 {
		t.Fatal("InspectCursor did not populate the projection")
	}

	// Another connection appends a silent transaction, an unchanged task
	// (neither fast-track nor done should re-emit), and two new transitions.
	writer, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := writer.Change(2000, "heartbeat", func(x *Tx) error {
		x.Put(Signal{ID: "hb", At: x.At})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Change(3000, "tasks", func(x *Tx) error {
		x.Put(x.Tasks["T1"])
		x.Put(Task{ID: "T2", Status: "done"})
		x.Put(Task{ID: "T3", Status: "failed"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	check := func(seq int64, idx, limit int) notify.Response {
		t.Helper()
		got, err := b.EventsSince(seq, idx, limit)
		want, wantErr := EventsSinceFile(context.Background(), path, seq, idx, limit)
		if !errors.Is(err, wantErr) || !reflect.DeepEqual(got, want) {
			t.Fatalf("after %d:%d limit %d: cached %+v %v; file %+v %v", seq, idx, limit, got, err, want, wantErr)
		}
		return got
	}
	boot := check(0, 0, 50)
	page := check(1, 0, 1)
	if len(boot.RecentEvents) != 4 || len(page.Events) != 1 || !page.HasMore {
		t.Fatalf("unexpected projection: %+v %+v", boot, page)
	}
	boot.RecentEvents[0] = notify.Event{}
	page.Events[0] = notify.Event{}
	for _, c := range []notify.Cursor{{}, {Seq: 1}, {Seq: 1, Idx: 1}, {Seq: 2}, {Seq: 3}, {Seq: 3, Idx: 1},
		{Seq: 1, Idx: 2}, {Seq: 2, Idx: 1}, {Seq: 4}, {Seq: -1}, {Idx: 1}} {
		for _, limit := range []int{0, 1, notify.MaxLimit + 1} {
			check(c.Seq, c.Idx, limit)
		}
	}
	if head, cur, err := b.InspectCursor(2, 1); !errors.Is(err, notify.ErrInvalidCursor) || head != 3 || cur != (notify.Cursor{Seq: 3, Idx: 1}) {
		t.Fatalf("out-of-range inspection: %d %v %v", head, cur, err)
	}
	if b.events != warm || warm.s.Seq != 3 || warm.last != 3000 || len(warm.events) != 4 || !reflect.DeepEqual(warm.counts, map[int64]int{1: 2, 3: 2}) {
		t.Fatal("expected a single shared index extended only by the new rows")
	}
}

func appendDoneEvent(b *Book, n int) error {
	return b.Change(int64(n*1000), "done", func(x *Tx) error {
		x.Put(Task{ID: fmt.Sprintf("T%d", n), Status: "done"})
		return nil
	})
}

func TestEventsSinceIndexRejectsCorruptTail(t *testing.T) {
	for _, tc := range []struct{ name, payload string }{
		{"digest", `{}`}, {"decode", `{`}, {"apply", `{"Decisions":{"D1":{"ID":"D2"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := openTestEventsBook(t)
			if err := appendDoneEvent(b, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := b.EventsSince(0, 0, 1); err != nil {
				t.Fatal(err)
			}
			// A valid new event fills the page before the corrupt row.
			if err := appendDoneEvent(b, 2); err != nil {
				t.Fatal(err)
			}
			var prev string
			if err := b.db.QueryRow(`SELECT sha256 FROM book_events WHERE seq=2`).Scan(&prev); err != nil {
				t.Fatal(err)
			}
			m := Mark{At: 3000, Kind: "step", ID: "T3"}
			p := []byte(tc.payload)
			hash := digest(3, m, "book.Task", prev, p)
			if tc.name == "digest" {
				hash = "invalid"
			}
			if _, err := b.db.Exec(`INSERT INTO book_events VALUES(?,?,?,?,?,?,?,?)`, 3, m.At, "book.Task", m.ID, m.Kind, p, prev, hash); err != nil {
				t.Fatal(err)
			}
			if _, err := b.EventsSince(-1, 0, 0); !errors.Is(err, notify.ErrInvalidLimit) {
				t.Fatalf("limit precedence: %v", err)
			}
			if _, err := b.EventsSince(0, 1, 1); !errors.Is(err, notify.ErrInvalidCursor) {
				t.Fatalf("cursor syntax precedence: %v", err)
			}
			if _, _, err := b.InspectCursor(1, -1); !errors.Is(err, notify.ErrInvalidCursor) {
				t.Fatalf("inspection syntax precedence: %v", err)
			}
			if _, err := b.EventsSince(1, 0, 1); !errors.Is(err, notify.ErrBookCorrupt) || b.events != nil {
				t.Fatalf("corrupt tail: err=%v, retained cache=%v", err, b.events != nil)
			}
			if _, _, err := b.InspectCursor(99, 0); !errors.Is(err, notify.ErrBookCorrupt) || b.events != nil {
				t.Fatalf("corruption must precede cursor bounds: %v", err)
			}
		})
	}
}

func TestInspectCursorIndexRechecksHistory(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"restored_trigger", "", `DROP TRIGGER immutable; UPDATE book_events SET payload_json='{}' WHERE seq=1`},
		{"already_unprotected", `DROP TRIGGER immutable`, `UPDATE book_events SET ts=ts+1 WHERE seq=1`},
		{"gap", "", `DROP TRIGGER permanent; DELETE FROM book_events WHERE seq=2`},
		{"head_hash", "", `DROP TRIGGER immutable; UPDATE book_events SET sha256='changed' WHERE seq=3`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, path := openTestEventsBook(t)
			for i := 1; i <= 3; i++ {
				if err := appendDoneEvent(b, i); err != nil {
					t.Fatal(err)
				}
			}
			other, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			if tc.before != "" {
				if _, err := other.Exec(tc.before); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := b.EventsSince(0, 0, 1); err != nil {
				t.Fatal(err)
			}
			if _, err := other.Exec(tc.after); err != nil {
				t.Fatal(err)
			}
			if tc.name == "restored_trigger" {
				if err := ensureBookObjects(other); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := b.InspectCursor(3, 0); !errors.Is(err, notify.ErrBookCorrupt) || b.events != nil {
				t.Fatalf("tampered history: err=%v, retained cache=%v", err, b.events != nil)
			}
			if _, err := b.EventsSince(3, 0, 1); !errors.Is(err, notify.ErrBookCorrupt) {
				t.Fatalf("retry after tamper: %v", err)
			}
		})
	}
}

func TestEventsSinceIndexReplacedChain(t *testing.T) {
	b, path := openTestEventsBook(t)
	for i := 1; i <= 3; i++ {
		if err := appendDoneEvent(b, i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.EventsSince(0, 0, 50); err != nil {
		t.Fatal(err)
	}
	// Replace the chain in place. Only the reader may have pinned the old
	// head; open the replacement writer on a complete, canonical genesis.
	if _, err := b.db.Exec(`DROP TRIGGER permanent; DELETE FROM book_events`); err != nil {
		t.Fatal(err)
	}
	p, err := marshalProjection(State{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec(`UPDATE book_state SET format=?,seq=0,head_sha256='',state_json=?,state_sha256=?,updated_at_ms=0 WHERE singleton=1`,
		projectionFormat, p, projectionDigest(projectionFormat, 0, "", 0, p)); err != nil {
		t.Fatal(err)
	}
	if err := ensureBookObjects(b.db); err != nil {
		t.Fatal(err)
	}
	writer, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	for i := 1; i <= 3; i++ {
		if err := writer.Change(int64(i*1000), "done", func(x *Tx) error {
			x.Put(Task{ID: fmt.Sprintf("R%d", i), Status: "done", FastTrack: true})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A write after the first row must not leak into the replacement replay.
	var writeErr error
	b.afterEventsPrefixRow = sync.OnceFunc(func() { writeErr = appendDoneEvent(writer, 4) })
	if head, cur, err := b.InspectCursor(1, 1); err != nil || head != 3 || cur != (notify.Cursor{Seq: 3, Idx: 1}) {
		t.Fatalf("replacement cursor: %d %v %v", head, cur, err)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	got, err := b.EventsSince(0, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	want, err := EventsSinceFile(t.Context(), path, 0, 0, 50)
	if err != nil || got.HeadSeq != 4 || len(got.RecentEvents) != 7 || !reflect.DeepEqual(got, want) || len(b.events.s.Tasks) != 4 {
		t.Fatalf("after replacement: cached %+v; file %+v %v", got, want, err)
	}
}

func TestEventsSinceIndexTruncatedHead(t *testing.T) {
	b, path := openTestEventsBook(t)
	for i := 1; i <= 3; i++ {
		if err := appendDoneEvent(b, i); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := b.InspectCursor(3, 0); err != nil {
		t.Fatal(err)
	}
	// A shortened but otherwise valid prefix must not expose stale events.
	if _, err := b.db.Exec(`DROP TRIGGER permanent; DELETE FROM book_events WHERE seq >= 2`); err != nil {
		t.Fatal(err)
	}
	got, err := b.EventsSince(0, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	want, err := EventsSinceFile(context.Background(), path, 0, 0, 50)
	if err != nil || got.HeadSeq != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("after truncation: cached %+v; file %+v %v", got, want, err)
	}
}

func TestEventsSinceReaderLifecycle(t *testing.T) {
	b, path := openTestEventsBook(t)
	existing, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer existing.Close()
	for _, reader := range []*Book{b, existing} {
		if reader.eventsDB != nil || reader.path != path {
			t.Fatal("expected a lazy events reader bound to the Book path")
		}
		if _, _, err := reader.InspectCursorContext(t.Context(), 0, 0); err != nil {
			t.Fatal(err)
		}
		db := reader.eventsDB
		if db == nil || db == reader.db || db.Stats().MaxOpenConnections != 1 {
			t.Fatal("expected a separate single-connection pool")
		}
		var queryOnly int
		if err := db.QueryRow(`PRAGMA query_only`).Scan(&queryOnly); err != nil || queryOnly != 1 {
			t.Fatalf("query_only=%d: %v", queryOnly, err)
		}
		reader.Close()
		if reader.eventsDB != nil || db.Stats().OpenConnections != 0 {
			t.Fatal("events pool still open after Close")
		}
		if _, err := reader.EventsSince(0, 0, 1); !errors.Is(err, ErrDenied) {
			t.Fatalf("EventsSince after Close: %v", err)
		}
		if _, _, err := reader.InspectCursor(0, 0); !errors.Is(err, ErrDenied) {
			t.Fatalf("InspectCursor after Close: %v", err)
		}
	}
}

func TestEventsSinceReaderRejectsDifferentBook(t *testing.T) {
	b, _ := openTestEventsBook(t)
	other, otherPath := openTestEventsBook(t)
	// Simulate a different SQLite handle at lazy open despite a matching path.
	var err error
	b.eventsDB, err = openEventsDB(otherPath, other.fileID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.EventsSince(0, 0, 50); !errors.Is(err, ErrDenied) {
		t.Fatalf("read through a mismatched Book connection: %v", err)
	}
	if b.eventsDB.Stats().OpenConnections != 0 {
		t.Fatal("mismatched checkout returned to the idle pool")
	}
}

func TestEventsSinceReaderFailsClosedBeforePooling(t *testing.T) {
	b, _ := openTestEventsBook(t)
	probeFD, probeRO := inspectSQLiteConnMainFD, inspectSQLiteConnReadOnly
	defer func() { inspectSQLiteConnMainFD, inspectSQLiteConnReadOnly = probeFD, probeRO }()
	rejected := func() {
		t.Helper()
		if _, err := b.EventsSince(0, 0, 1); !errors.Is(err, ErrDenied) {
			t.Fatalf("unverified physical reader: %v", err)
		}
		if b.eventsDB.Stats().OpenConnections != 0 {
			t.Fatal("rejected reader entered the pool")
		}
	}
	// A driver claiming read-only cannot make an O_RDWR descriptor safe.
	inspectSQLiteConnReadOnly = func(driver.Conn) (bool, error) { return true, nil }
	rw, err := b.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = rw.Raw(func(raw any) error {
		_, _, err := verifyEventsConn(raw.(driver.Conn), b.fileID)
		return err
	})
	_ = rw.Close()
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("O_RDWR passed verification: %v", err)
	}
	inspectSQLiteConnReadOnly = func(driver.Conn) (bool, error) { return false, nil }
	rejected()
	inspectSQLiteConnReadOnly = probeRO
	inspectSQLiteConnMainFD = func(dc driver.Conn) (int, bool, error) {
		fd, _, err := probeFD(dc)
		return fd, true, err
	}
	rejected()
	inspectSQLiteConnMainFD = nil
	rejected()
	bookFDState.mu.Lock()
	unknown := len(bookFDState.unknownDeferredClosers)
	bookFDState.mu.Unlock()
	if unknown != 1 {
		t.Fatalf("unknown reader was not parked: %d", unknown)
	}
	inspectSQLiteConnMainFD = probeFD
	if _, _, err := b.InspectCursor(0, 0); err != nil {
		t.Fatal(err)
	}
	var timeout int
	if err := b.eventsDB.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil || timeout != 5000 {
		t.Fatalf("busy_timeout=%d: %v", timeout, err)
	}
	b.Close()
	assertNoEventsBookFD(t, b.fileID)
	assertCleanBookFDState(t, "rejected readers")
}

// Signal when a waiter starts deriving or waiting on its scan context.
type eventsWaitContext struct {
	context.Context
	waiting func()
}

func (c eventsWaitContext) Done() <-chan struct{} {
	c.waiting()
	return c.Context.Done()
}

func awaitEventsTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for events test barrier")
		var zero T
		return zero
	}
}

func assertNoEventsBookFD(t *testing.T, id fileIdentity) {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		fd, err := strconv.Atoi(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); errors.Is(err, unix.EBADF) {
			continue // ReadDir's own descriptor
		} else if err != nil {
			t.Fatal(err)
		}
		if (fileIdentity{dev: uint64(st.Dev), ino: uint64(st.Ino)}) == id {
			t.Errorf("fd %d still open on book inode %+v", fd, id)
		}
	}
}

func TestEventsSinceCloseWaitsForActiveScan(t *testing.T) {
	b, _ := openTestEventsBook(t)
	paused, resume := make(chan context.Context, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	b.beforeEventsScan = func(ctx context.Context) {
		paused <- ctx
		<-resume
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.EventsSinceContext(t.Context(), 0, 0, 1)
		done <- err
	}()
	scan := awaitEventsTest(t, paused)
	db := b.eventsDB
	if db.Stats().InUse != 1 {
		t.Fatal("expected a checked-out reader")
	}
	waiting, inspected := make(chan struct{}), make(chan error, 1)
	go func() {
		ctx := eventsWaitContext{t.Context(), sync.OnceFunc(func() { close(waiting) })}
		_, _, err := b.InspectCursorContext(ctx, 0, 0)
		inspected <- err
	}()
	awaitEventsTest(t, waiting)
	closed := make(chan struct{})
	go func() { b.Close(); close(closed) }()
	awaitEventsTest(t, scan.Done())
	if err := awaitEventsTest(t, inspected); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued inspection: %v", err)
	}
	select {
	case <-closed:
		t.Fatal("Close returned while the scan was paused")
	case <-time.After(30 * time.Millisecond):
	}
	if b.db.Stats().OpenConnections != 1 || db.Stats().InUse != 1 {
		t.Fatal("pool closed before the scan returned its connection")
	}
	if _, err := b.EventsSince(0, 0, 1); !errors.Is(err, ErrDenied) {
		t.Fatalf("admission while closing: %v", err)
	}
	release()
	awaitEventsTest(t, closed)
	if err := awaitEventsTest(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("active scan: %v", err)
	}
	if _, _, err := b.InspectCursor(0, 0); !errors.Is(err, ErrDenied) {
		t.Fatalf("admission after close: %v", err)
	}
	if db.Stats().OpenConnections != 0 {
		t.Fatal("reader pool did not drain")
	}
	assertNoEventsBookFD(t, b.fileID)
	assertCleanBookFDState(t, "closed scan")
}

func TestEventsSincePOSIXLockSurvivesClose(t *testing.T) {
	if os.Getenv("MODERNC_SQLITE_OFD_LOCK") != "0" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestEventsSincePOSIXLockSurvivesClose$", "-test.v")
		cmd.Env = append(os.Environ(), "MODERNC_SQLITE_OFD_LOCK=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("POSIX event reader: %v\n%s", err, out)
		}
		return
	}
	if sqlite.OFDLockingEnabled() {
		t.Fatal("expected POSIX locks")
	}
	a, path := openTestEventsBook(t)
	tx, err := a.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM book_events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if held, known := processHoldsPOSIXLock(a.fileID); !known || !held {
		t.Fatal("missing initial SQLite lock")
	}
	b, err := OpenExisting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.EventsSince(0, 0, 1); err != nil {
		t.Fatal(err)
	}
	// A discarded connection must take the same retirement path as pool shutdown.
	conn, err := b.eventsDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("forcing discard: %v", err)
	}
	_ = conn.Close()
	if _, err := b.EventsSince(0, 0, 1); err != nil {
		t.Fatal(err)
	}
	b.Close()
	bookFDState.mu.Lock()
	parked := len(bookFDState.deferredClosers[a.fileID])
	bookFDState.mu.Unlock()
	if parked != 2 {
		t.Fatalf("parked readers = %d, want discard and shutdown", parked)
	}
	if held, known := processHoldsPOSIXLock(a.fileID); !known || !held {
		t.Fatal("second Book's Close dropped the first Book's POSIX lock")
	}
	// File polls and short-lived Books may reuse the healthy reader, not the
	// discarded one. A live handle must not exhaust the retirement budget.
	for i := range maxDeferredBookFDsPerInode + 2 {
		if i%2 == 0 {
			if _, err := EventsSinceFile(t.Context(), path, 0, 0, 1); err != nil {
				t.Fatal(err)
			}
			continue
		}
		reader, err := OpenExisting(path)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = reader.InspectCursor(0, 0)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Simulate a path swap at physical open: park on the actual inode, not
	// the expected one, before any PRAGMA or query runs on the wrong Book.
	other, _ := openTestEventsBook(t)
	wrong, err := openEventsDB(path, other.fileID)
	if err != nil {
		t.Fatal(err)
	}
	err = wrong.PingContext(t.Context())
	_ = wrong.Close()
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("mismatched physical open: %v", err)
	}
	bookFDState.mu.Lock()
	actual, expected := len(bookFDState.deferredClosers[a.fileID]), len(bookFDState.deferredClosers[other.fileID])
	bookFDState.mu.Unlock()
	if actual != 3 || expected != 0 {
		t.Fatalf("parked readers: actual inode=%d, expected inode=%d", actual, expected)
	}
	other.Close()
	if held, known := processHoldsPOSIXLock(a.fileID); !known || !held {
		t.Fatal("reader reuse or rejection dropped the first Book's POSIX lock")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$")
	cmd.Env = append(os.Environ(), "DF_BOOK_DURABILITY_HELPER=try_lock_range", "DF_BOOK_DURABILITY_PATH="+path,
		"DF_BOOK_DURABILITY_LOCK_START="+strconv.Itoa(0x40000000), "DF_BOOK_DURABILITY_LOCK_LEN=512")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("external write-lock probe: %v\n%s", err, out)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	a.Close()
	assertNoEventsBookFD(t, a.fileID)
	assertCleanBookFDState(t, "last POSIX close")
}

func TestEventsSinceScanIsolationAndCancellation(t *testing.T) {
	b, _ := openTestEventsBook(t)
	for i := 1; i <= 3; i++ {
		if err := appendDoneEvent(b, i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.EventsSince(0, 0, 50); err != nil {
		t.Fatal(err)
	}
	warm := b.events
	if err := appendDoneEvent(b, 4); err != nil {
		t.Fatal(err)
	}
	paused, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	b.afterEventsPrefixRow = sync.OnceFunc(func() {
		close(paused)
		<-resume
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scanDone := make(chan error, 1)
	go func() {
		_, err := b.EventsSinceContext(ctx, 0, 0, 50)
		scanDone <- err
	}()
	awaitEventsTest(t, paused)

	// Both the scan slot and the SQLite read transaction are still held.
	viewDone := make(chan error, 1)
	go func() {
		_, err := b.View(0)
		viewDone <- err
	}()
	if err := awaitEventsTest(t, viewDone); err != nil {
		t.Fatal(err)
	}
	for _, wait := range []func(context.Context) error{
		func(ctx context.Context) error { _, err := b.EventsSinceContext(ctx, 0, 0, 1); return err },
		func(ctx context.Context) error { _, _, err := b.InspectCursorContext(ctx, 1, 0); return err },
	} {
		waiting, done := make(chan struct{}), make(chan error, 1)
		wctx, stop := context.WithCancel(t.Context())
		go func() { done <- wait(eventsWaitContext{wctx, sync.OnceFunc(func() { close(waiting) })}) }()
		awaitEventsTest(t, waiting)
		stop()
		if err := awaitEventsTest(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting for scan slot: %v", err)
		}
	}
	cancel()
	release()
	if err := awaitEventsTest(t, scanDone); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel during prefix verification: %v", err)
	}
	if b.events != warm || warm.s.Seq != 3 {
		t.Fatal("prefix cancellation evicted or mutated the warm cache")
	}
	if resp, err := b.EventsSince(1, 0, 50); err != nil || len(resp.Events) != 3 || b.events != warm {
		t.Fatalf("retry after cancellation: %+v %v", resp, err)
	}
}

func TestEventsSinceCanceledHTTPRequests(t *testing.T) {
	t.Parallel() // independent Go subprocess, no parent Book or FD hooks
	// Both HTTP packages import book. Compile the probe as an external test
	// via an overlay, without introducing an import cycle in this package.
	const probe = `package book_test

import (
	"context"
	"crypto/rand"
	"df3/internal/api"
	"df3/internal/book"
	"df3/internal/bridge"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFactoryEventsRequestCanceled(t *testing.T) {
	b, err := book.Open(filepath.Join(t.TempDir(), "store", "book.db"))
	if err != nil { t.Fatal(err) }
	defer b.Close()
	key := rand.Text() + rand.Text()
	apiServer := api.Server{Host: "example.com", Live: b, Secret: key}
	bridgeServer := bridge.Server{Book: b, Token: key, Write: true}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Time{})
	defer stop()
	for _, tc := range []struct {
		server http.Handler
		method, path, body string
	}{
		{apiServer, "GET", "/api/factory-events", ""},
		{bridgeServer, "GET", "/api/factory-events", ""},
		{bridgeServer, "POST", "/api/factory-events/ack", "{\"consumer\":\"default\",\"cursor\":\"0:0\"}"},
	} {
		for _, ctx := range []context.Context{canceled, expired} {
			r := httptest.NewRequestWithContext(ctx, tc.method, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Authorization", "Bearer "+key)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			w.Code = 0
			tc.server.ServeHTTP(w, r)
			if w.Code != 0 || w.Body.Len() != 0 {
				t.Errorf("%T %s (%v) wrote %d %q", tc.server, tc.path, ctx.Err(), w.Code, w.Body.String())
			}
		}
	}
}
`
	dir := t.TempDir()
	source, overlay := filepath.Join(dir, "http_test.go"), filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(source, []byte(probe), 0600); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]map[string]string{"Replace": {"events_test.go": source}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlay, data, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "test", "-race", "-count=1", "-overlay="+overlay, "events_test.go")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("factory-events HTTP probe: %v\n%s", err, out)
	}
}

func TestEventsSinceIndexConcurrent(t *testing.T) {
	b, _ := openTestEventsBook(t)
	if err := appendDoneEvent(b, 1); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 12 {
				resp, err := b.EventsSince(1, 0, 50)
				if err != nil || int64(len(resp.Events)) != resp.HeadSeq-1 {
					t.Errorf("inconsistent page: %+v %v", resp, err)
					return
				}
				head, cur, err := b.InspectCursor(resp.HeadSeq, 0)
				if err != nil || head < resp.HeadSeq || cur != (notify.Cursor{Seq: head}) {
					t.Errorf("inconsistent inspection: %d %v %v", head, cur, err)
					return
				}
				clear(resp.Events)
			}
		})
	}
	for i := 2; i <= 12; i++ {
		if err := appendDoneEvent(b, i); err != nil {
			t.Error(err)
			break
		}
	}
	wg.Wait()
}

// Run with DF_LIVE_BOOK and -benchtime=2x. Never use the read-write Open on
// the live Book; both pools here are read-only and query-only.
func BenchmarkEventsSinceLive(b *testing.B) {
	path := os.Getenv("DF_LIVE_BOOK")
	if path == "" {
		path = os.Getenv("DF_BOOK_EVENTS_BENCH_DB")
	}
	if path == "" {
		b.Skip("set DF_LIVE_BOOK to an existing Book")
	}
	id, err := validateExistingFilePath(path, nil)
	if err != nil {
		b.Fatal(err)
	}
	dirID, err := validateExistingDirPath(filepath.Dir(path), nil)
	if err != nil {
		b.Fatal(err)
	}
	db, err := openEventsDB(path, id)
	if err != nil {
		b.Fatal(err)
	}
	acquireBookFDRef(id)
	live := &Book{db: db, path: path, dirID: dirID, fileID: id, tracked: true}
	defer live.Close()
	start := time.Now()
	resp, err := live.EventsSince(0, 0, notify.DefaultLimit)
	if err != nil {
		b.Fatal(err)
	}
	b.Logf("cold=%v head=%d projected=%d", time.Since(start), resp.HeadSeq, len(live.events.events))
	warm := make([]time.Duration, 0, 2)
	for b.Loop() {
		start := time.Now()
		if _, err := live.EventsSince(0, 0, notify.DefaultLimit); err != nil {
			b.Fatal(err)
		}
		if len(warm) < cap(warm) {
			warm = append(warm, time.Since(start))
		}
	}
	b.Logf("warm=%v head=%d projected=%d", warm, live.events.s.Seq, len(live.events.events))
}

func TestOpenExisting(t *testing.T) {
	assertDirEntries := func(t *testing.T, dir string, want ...string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		got := make([]string, 0, len(entries))
		for _, e := range entries {
			got = append(got, e.Name())
		}
		if len(want) == 0 {
			want = []string{}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("dir %s entries = %v, want %v", dir, got, want)
		}
	}

	t.Run("opens_initialized_book_rw_and_preserves_chain", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "store")
		path := filepath.Join(dir, "book.db")
		b, err := Open(path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := b.Change(1000, "seed", func(x *Tx) error {
			x.Put(Project{ID: "darkfactory", Name: "Darkfactory", Rank: 1, Slots: 2})
			return nil
		}); err != nil {
			b.Close()
			t.Fatalf("seed Change: %v", err)
		}
		b.Close()

		b2, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting: %v", err)
		}
		defer b2.Close()

		s, err := b2.View(0)
		if err != nil {
			t.Fatalf("View: %v", err)
		}
		if s.Seq != 1 || s.Projects["darkfactory"].Name != "Darkfactory" {
			t.Fatalf("unexpected initial state: seq=%d projects=%+v", s.Seq, s.Projects)
		}
		if err := b2.Change(2000, "intake", func(x *Tx) error {
			x.Put(Request{ID: "R1", Project: "darkfactory", Title: "After OpenExisting", Status: "intake"})
			return nil
		}); err != nil {
			t.Fatalf("Change via OpenExisting: %v", err)
		}
		s2, err := b2.View(0)
		if err != nil {
			t.Fatalf("View after write: %v", err)
		}
		if s2.Seq != 2 || s2.Requests["R1"].Title != "After OpenExisting" {
			t.Fatalf("unexpected state after write: seq=%d reqs=%+v", s2.Seq, s2.Requests)
		}
		var mode string
		if err := b2.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
			t.Fatalf("PRAGMA journal_mode: %v", err)
		}
		if !strings.EqualFold(mode, "wal") {
			t.Fatalf("journal_mode = %q, want wal", mode)
		}
	})

	t.Run("missing_parent_dir_creates_nothing", func(t *testing.T) {
		root := t.TempDir()
		missingDir := filepath.Join(root, "df-live")
		path := filepath.Join(missingDir, "nested", "book.db")
		b, err := OpenExisting(path)
		if err == nil {
			b.Close()
			t.Fatal("expected error for missing parent dir")
		}
		if _, statErr := os.Lstat(missingDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected missing parent dir to remain absent, Lstat err=%v", statErr)
		}
	})

	t.Run("missing_file_in_0700_dir_creates_nothing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "book.db")
		b, err := OpenExisting(path)
		if err == nil {
			b.Close()
			t.Fatal("expected error for missing book.db")
		}
		assertDirEntries(t, dir)
	})

	t.Run("removed_right_before_open_creates_nothing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		path := filepath.Join(dir, "book.db")
		b, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		b.Close()
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			_ = os.Remove(p)
		}
		b2, err := OpenExisting(path)
		if err == nil {
			b2.Close()
			t.Fatal("expected error after book.db removal")
		}
		assertDirEntries(t, dir)
	})

	t.Run("pre_open_sqlite_disappearance_race_creates_nothing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		path := filepath.Join(dir, "book.db")
		b, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		b.Close()

		hookCalled := false
		t.Cleanup(func() { beforeOpenExistingSQLite = nil })
		beforeOpenExistingSQLite = func(abs string) {
			hookCalled = true
			for _, p := range []string{abs, abs + "-wal", abs + "-shm"} {
				_ = os.Remove(p)
			}
		}

		b2, err := OpenExisting(path)
		if err == nil {
			b2.Close()
			t.Fatal("expected error when book.db disappears before SQLite open")
		}
		if !hookCalled {
			t.Fatal("expected pre-SQLite disappearance hook to run")
		}
		assertDirEntries(t, dir)
	})

	seedInitializedBook := func(t *testing.T, path, projectID string) []byte {
		t.Helper()
		b, err := Open(path)
		if err != nil {
			t.Fatalf("Open(%s): %v", path, err)
		}
		if err := b.Change(1000, "seed", func(x *Tx) error {
			x.Put(Project{ID: projectID, Name: projectID, Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			b.Close()
			t.Fatalf("seed Change(%s): %v", path, err)
		}
		b.Close()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", path, err)
		}
		return raw
	}

	t.Run("pre_open_sqlite_replacement_with_0644_book_fails_closed_without_mutation", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "df-live")
		path := filepath.Join(dir, "book.db")
		seedInitializedBook(t, path, "orig")

		otherPath := filepath.Join(root, "other", "book.db")
		otherBefore := seedInitializedBook(t, otherPath, "other")
		if err := os.Chmod(otherPath, 0644); err != nil {
			t.Fatal(err)
		}

		hookCalled := false
		t.Cleanup(func() { beforeOpenExistingSQLite = nil })
		beforeOpenExistingSQLite = func(abs string) {
			hookCalled = true
			if err := os.Rename(otherPath, abs); err != nil {
				t.Errorf("Rename(%s -> %s): %v", otherPath, abs, err)
			}
		}

		b2, err := OpenExisting(path)
		if err == nil {
			_ = b2.Change(2000, "intake", func(x *Tx) error {
				x.Put(Request{ID: "R_WRONG", Project: "other", Title: "Should never commit", Status: "intake"})
				return nil
			})
			b2.Close()
			t.Fatal("expected error when 0644 book.db replaces verified 0600 book.db before SQLite open")
		}
		if !hookCalled {
			t.Fatal("expected pre-SQLite replacement hook to run")
		}
		assertDirEntries(t, dir, "book.db")
		fi, statErr := os.Lstat(path)
		if statErr != nil {
			t.Fatalf("Lstat(%s): %v", path, statErr)
		}
		if fi.Mode().Perm() != 0644 {
			t.Fatalf("replaced file mode = %#o, want 0644", fi.Mode().Perm())
		}
		afterBytes, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("ReadFile(%s): %v", path, readErr)
		}
		if !bytes.Equal(afterBytes, otherBefore) {
			t.Fatal("replaced 0644 book.db was mutated before failing closed")
		}
	})

	t.Run("pre_open_sqlite_replacement_with_0600_book_fails_closed_without_mutation", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "df-live")
		path := filepath.Join(dir, "book.db")
		seedInitializedBook(t, path, "orig")

		otherPath := filepath.Join(root, "other", "book.db")
		otherBefore := seedInitializedBook(t, otherPath, "other")

		hookCalled := false
		t.Cleanup(func() { beforeOpenExistingSQLite = nil })
		beforeOpenExistingSQLite = func(abs string) {
			hookCalled = true
			if err := os.Rename(otherPath, abs); err != nil {
				t.Errorf("Rename(%s -> %s): %v", otherPath, abs, err)
			}
		}

		b2, err := OpenExisting(path)
		if err == nil {
			b2.Close()
			t.Fatal("expected error when different 0600 book.db replaces verified book.db before SQLite open")
		}
		if !hookCalled {
			t.Fatal("expected pre-SQLite replacement hook to run")
		}
		assertDirEntries(t, dir, "book.db")
		afterBytes, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("ReadFile(%s): %v", path, readErr)
		}
		if !bytes.Equal(afterBytes, otherBefore) {
			t.Fatal("replaced 0600 book.db was mutated before failing closed")
		}
	})

	t.Run("pre_open_sqlite_unlink_and_recreate_prevents_inode_reuse_and_fails_closed", func(t *testing.T) {
		root := t.TempDir()
		attackerPath := filepath.Join(root, "attacker", "book.db")
		attackerBytes := seedInitializedBook(t, attackerPath, "attacker")

		// Positive control on the same filesystem: without an open FD pinning
		// the original file, unlink+recreate can immediately reuse the inode.
		ctrlDir := filepath.Join(root, "ctrl")
		if err := os.Mkdir(ctrlDir, 0700); err != nil {
			t.Fatal(err)
		}
		ctrlPath := filepath.Join(ctrlDir, "book.db")
		reusedWithoutPin := false
		for range 20 {
			if err := os.WriteFile(ctrlPath, attackerBytes, 0600); err != nil {
				t.Fatal(err)
			}
			fi1, err := os.Lstat(ctrlPath)
			if err != nil {
				t.Fatal(err)
			}
			id1, ok1 := fileIdentityFromInfo(fi1)
			if !ok1 {
				t.Fatal("failed to read control file identity")
			}
			if err := os.Remove(ctrlPath); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ctrlPath, attackerBytes, 0600); err != nil {
				t.Fatal(err)
			}
			fi2, err := os.Lstat(ctrlPath)
			if err != nil {
				t.Fatal(err)
			}
			id2, ok2 := fileIdentityFromInfo(fi2)
			if !ok2 {
				t.Fatal("failed to read recreated control file identity")
			}
			_ = os.Remove(ctrlPath)
			if id1 == id2 {
				reusedWithoutPin = true
				break
			}
		}
		t.Logf("unpinned unlink+recreate inode reuse observed on test fs: %v", reusedWithoutPin)

		t.Run("before_sqlite_open", func(t *testing.T) {
			dir := filepath.Join(root, "df-live-before")
			path := filepath.Join(dir, "book.db")
			seedInitializedBook(t, path, "orig")

			origFI, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			origID, ok := fileIdentityFromInfo(origFI)
			if !ok {
				t.Fatal("failed to read orig file identity")
			}

			hookCalled := false
			var recreatedID fileIdentity
			t.Cleanup(func() { beforeOpenExistingSQLite = nil })
			beforeOpenExistingSQLite = func(abs string) {
				hookCalled = true
				if err := os.Remove(abs); err != nil {
					t.Errorf("Remove(%s): %v", abs, err)
					return
				}
				if err := os.WriteFile(abs, attackerBytes, 0600); err != nil {
					t.Errorf("WriteFile(%s): %v", abs, err)
					return
				}
				fi, statErr := os.Lstat(abs)
				if statErr != nil {
					t.Errorf("Lstat(%s): %v", abs, statErr)
					return
				}
				id, ok := fileIdentityFromInfo(fi)
				if !ok {
					t.Errorf("fileIdentityFromInfo(%s) failed", abs)
					return
				}
				recreatedID = id
			}

			b2, err := OpenExisting(path)
			if err == nil {
				b2.Close()
				t.Fatal("expected OpenExisting to fail closed when original is unlinked and recreated before SQLite open")
			}
			if !hookCalled {
				t.Fatal("expected pre-SQLite unlink+recreate hook to run")
			}
			if recreatedID == origID {
				t.Fatalf("recreated file reused original inode %+v; OpenExisting failed to pin original file across SQLite open", origID)
			}
			assertDirEntries(t, dir, "book.db")
			afterBytes, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("ReadFile(%s): %v", path, readErr)
			}
			if !bytes.Equal(afterBytes, attackerBytes) {
				t.Fatal("recreated replacement book.db was mutated before failing closed")
			}
		})

		t.Run("after_sqlite_open", func(t *testing.T) {
			dir := filepath.Join(root, "df-live-after")
			path := filepath.Join(dir, "book.db")
			seedInitializedBook(t, path, "orig")

			origFI, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			origID, ok := fileIdentityFromInfo(origFI)
			if !ok {
				t.Fatal("failed to read orig file identity")
			}

			hookCalled := false
			var recreatedID fileIdentity
			t.Cleanup(func() { afterOpenExistingSQLiteOpen = nil })
			afterOpenExistingSQLiteOpen = func(abs string) {
				hookCalled = true
				if err := os.Remove(abs); err != nil {
					t.Errorf("Remove(%s): %v", abs, err)
					return
				}
				if err := os.WriteFile(abs, attackerBytes, 0600); err != nil {
					t.Errorf("WriteFile(%s): %v", abs, err)
					return
				}
				fi, statErr := os.Lstat(abs)
				if statErr != nil {
					t.Errorf("Lstat(%s): %v", abs, statErr)
					return
				}
				id, ok := fileIdentityFromInfo(fi)
				if !ok {
					t.Errorf("fileIdentityFromInfo(%s) failed", abs)
					return
				}
				recreatedID = id
			}

			b2, err := OpenExisting(path)
			if err == nil {
				b2.Close()
				t.Fatal("expected OpenExisting to fail closed when original is unlinked and recreated after SQLite open")
			}
			if !hookCalled {
				t.Fatal("expected post-SQLite unlink+recreate hook to run")
			}
			if recreatedID == origID {
				t.Fatalf("recreated file reused original inode %+v after SQLite open", origID)
			}
			assertDirEntries(t, dir, "book.db")
			afterBytes, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("ReadFile(%s): %v", path, readErr)
			}
			if !bytes.Equal(afterBytes, attackerBytes) {
				t.Fatal("recreated replacement book.db was mutated before failing closed")
			}
		})
	})

	t.Run("pre_open_sqlite_double_swap_race_fails_closed_without_mutation", func(t *testing.T) {
		t.Run("basic_double_swap", func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "df-live")
			path := filepath.Join(dir, "book.db")
			origBefore := seedInitializedBook(t, path, "orig")

			backupDir := filepath.Join(root, "backup")
			if err := os.Mkdir(backupDir, 0700); err != nil {
				t.Fatal(err)
			}
			origBackup := filepath.Join(backupDir, "orig.db")

			otherPath := filepath.Join(root, "other", "book.db")
			otherBefore := seedInitializedBook(t, otherPath, "other")
			otherKeep := filepath.Join(backupDir, "other.db")

			beforeCalled, afterCalled := false, false
			t.Cleanup(func() {
				beforeOpenExistingSQLite = nil
				afterOpenExistingSQLiteOpen = nil
			})
			beforeOpenExistingSQLite = func(abs string) {
				beforeCalled = true
				if err := os.Rename(abs, origBackup); err != nil {
					t.Errorf("Rename(%s -> %s): %v", abs, origBackup, err)
					return
				}
				if err := os.Rename(otherPath, abs); err != nil {
					t.Errorf("Rename(%s -> %s): %v", otherPath, abs, err)
				}
			}
			afterOpenExistingSQLiteOpen = func(abs string) {
				afterCalled = true
				if err := os.Rename(abs, otherKeep); err != nil {
					t.Errorf("Rename(%s -> %s): %v", abs, otherKeep, err)
					return
				}
				if err := os.Rename(origBackup, abs); err != nil {
					t.Errorf("Rename(%s -> %s): %v", origBackup, abs, err)
				}
			}

			b2, err := OpenExisting(path)
			if err == nil {
				b2.Close()
				t.Fatal("expected error when double-swap replaces book.db across SQLite open")
			}
			if !beforeCalled || !afterCalled {
				t.Fatalf("expected both hooks to run, got before=%v after=%v", beforeCalled, afterCalled)
			}
			assertDirEntries(t, dir, "book.db")
			afterBytes, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("ReadFile(%s): %v", path, readErr)
			}
			if !bytes.Equal(afterBytes, origBefore) {
				t.Fatal("original book.db was mutated during rejected double-swap")
			}
			otherAfter, readErr := os.ReadFile(otherKeep)
			if readErr != nil {
				t.Fatalf("ReadFile(%s): %v", otherKeep, readErr)
			}
			if !bytes.Equal(otherAfter, otherBefore) {
				t.Fatal("replacement book.db was mutated during rejected double-swap")
			}
		})

		t.Run("concurrent_open_existing_and_matching_fd_on_restored_original", func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "df-live")
			path := filepath.Join(dir, "book.db")
			origBefore := seedInitializedBook(t, path, "orig")

			backupDir := filepath.Join(root, "backup")
			if err := os.Mkdir(backupDir, 0700); err != nil {
				t.Fatal(err)
			}
			origBackup := filepath.Join(backupDir, "orig.db")

			otherPath := filepath.Join(root, "other", "book.db")
			otherBefore := seedInitializedBook(t, otherPath, "other")
			if err := os.Chmod(otherPath, 0644); err != nil {
				t.Fatal(err)
			}
			otherKeep := filepath.Join(backupDir, "other.db")

			var (
				beforeDone, afterDone atomic.Bool
				rawOrig               *os.File
				wg                    sync.WaitGroup
				concurrentErr         error
			)
			concurrentReady := make(chan struct{})
			releaseConcurrent := make(chan struct{})

			t.Cleanup(func() {
				select {
				case <-releaseConcurrent:
				default:
					close(releaseConcurrent)
				}
				wg.Wait()
				if rawOrig != nil {
					_ = rawOrig.Close()
				}
				beforeOpenExistingSQLite = nil
				afterOpenExistingSQLiteOpen = nil
			})

			beforeOpenExistingSQLite = func(abs string) {
				if !beforeDone.CompareAndSwap(false, true) {
					return
				}
				if err := os.Rename(abs, origBackup); err != nil {
					t.Errorf("Rename(%s -> %s): %v", abs, origBackup, err)
					return
				}
				if err := os.Rename(otherPath, abs); err != nil {
					t.Errorf("Rename(%s -> %s): %v", otherPath, abs, err)
				}
			}
			afterOpenExistingSQLiteOpen = func(abs string) {
				if !afterDone.CompareAndSwap(false, true) {
					return
				}
				if err := os.Rename(abs, otherKeep); err != nil {
					t.Errorf("Rename(%s -> %s): %v", abs, otherKeep, err)
					return
				}
				if err := os.Rename(origBackup, abs); err != nil {
					t.Errorf("Rename(%s -> %s): %v", origBackup, abs, err)
					return
				}
				// Pin the restored original directly AND via a concurrent
				// OpenExisting while the outer OpenExisting still holds the
				// swapped 0644 replacement connection.
				var openErr error
				rawOrig, openErr = os.OpenFile(abs, os.O_RDWR, 0)
				if openErr != nil {
					t.Errorf("OpenFile(%s): %v", abs, openErr)
					return
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					cb, err := OpenExisting(abs)
					if err != nil {
						concurrentErr = fmt.Errorf("concurrent OpenExisting failed: %w", err)
						close(concurrentReady)
						return
					}
					st, viewErr := cb.View(0)
					if viewErr != nil {
						concurrentErr = fmt.Errorf("concurrent View failed: %w", viewErr)
					} else if st.Seq != 1 || st.Projects["orig"].ID != "orig" {
						concurrentErr = fmt.Errorf("concurrent unexpected state: seq=%d projects=%+v", st.Seq, st.Projects)
					}
					close(concurrentReady)
					<-releaseConcurrent
					cb.Close()
				}()
				<-concurrentReady
			}

			b2, err := OpenExisting(path)
			close(releaseConcurrent)
			wg.Wait()
			if rawOrig != nil {
				_ = rawOrig.Close()
				rawOrig = nil
			}
			if err == nil {
				b2.Close()
				t.Fatal("expected error when double-swap races with concurrent OpenExisting on restored original")
			}
			if !beforeDone.Load() || !afterDone.Load() {
				t.Fatalf("expected both hooks to run, got before=%v after=%v", beforeDone.Load(), afterDone.Load())
			}
			if concurrentErr != nil {
				t.Fatal(concurrentErr)
			}
			assertDirEntries(t, dir, "book.db")
			origAfter, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("ReadFile(%s): %v", path, readErr)
			}
			if !bytes.Equal(origAfter, origBefore) {
				t.Fatal("original book.db was mutated during concurrent double-swap")
			}
			otherAfter, readErr := os.ReadFile(otherKeep)
			if readErr != nil {
				t.Fatalf("ReadFile(%s): %v", otherKeep, readErr)
			}
			if !bytes.Equal(otherAfter, otherBefore) {
				t.Fatal("0644 replacement book.db was mutated during concurrent double-swap")
			}
			if fi, statErr := os.Lstat(otherKeep); statErr != nil || fi.Mode().Perm() != 0644 {
				t.Fatalf("replacement mode changed: err=%v mode=%#o", statErr, fi.Mode().Perm())
			}
		})

		t.Run("byte_identical_0644_copy_with_preexisting_open_connections", func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "df-live")
			path := filepath.Join(dir, "book.db")
			origBefore := seedInitializedBook(t, path, "orig")

			backupDir := filepath.Join(root, "backup")
			if err := os.Mkdir(backupDir, 0700); err != nil {
				t.Fatal(err)
			}
			origBackup := filepath.Join(backupDir, "orig.db")

			// Create a byte-for-byte identical copy on a distinct inode with 0644 mode.
			otherDir := filepath.Join(root, "other")
			if err := os.Mkdir(otherDir, 0700); err != nil {
				t.Fatal(err)
			}
			otherPath := filepath.Join(otherDir, "book.db")
			if err := os.WriteFile(otherPath, origBefore, 0644); err != nil {
				t.Fatal(err)
			}
			otherKeep := filepath.Join(backupDir, "other-copy.db")

			// Keep a pre-existing valid OpenExisting handle on orig AND a pre-existing
			// SQLite connection on other so both inodes already exist in /proc/self/fd.
			existingOrig, err := OpenExisting(path)
			if err != nil {
				t.Fatalf("pre-existing OpenExisting(orig): %v", err)
			}
			defer existingOrig.Close()

			otherURI := url.URL{Scheme: "file", Path: otherPath, RawQuery: "mode=ro"}
			otherDB, err := sql.Open("sqlite", otherURI.String())
			if err != nil {
				t.Fatalf("sql.Open(other): %v", err)
			}
			defer otherDB.Close()
			if err := otherDB.Ping(); err != nil {
				t.Fatalf("Ping(other): %v", err)
			}

			var beforeDone, afterDone atomic.Bool
			t.Cleanup(func() {
				beforeOpenExistingSQLite = nil
				afterOpenExistingSQLiteOpen = nil
			})
			beforeOpenExistingSQLite = func(abs string) {
				if !beforeDone.CompareAndSwap(false, true) {
					return
				}
				if err := os.Rename(abs, origBackup); err != nil {
					t.Errorf("Rename(%s -> %s): %v", abs, origBackup, err)
					return
				}
				if err := os.Rename(otherPath, abs); err != nil {
					t.Errorf("Rename(%s -> %s): %v", otherPath, abs, err)
				}
			}
			afterOpenExistingSQLiteOpen = func(abs string) {
				if !afterDone.CompareAndSwap(false, true) {
					return
				}
				if err := os.Rename(abs, otherKeep); err != nil {
					t.Errorf("Rename(%s -> %s): %v", abs, otherKeep, err)
					return
				}
				if err := os.Rename(origBackup, abs); err != nil {
					t.Errorf("Rename(%s -> %s): %v", origBackup, abs, err)
				}
			}

			b2, err := OpenExisting(path)
			if err == nil {
				b2.Close()
				t.Fatal("expected error when double-swap substitutes byte-identical 0644 copy")
			}
			if !beforeDone.Load() || !afterDone.Load() {
				t.Fatalf("expected both hooks to run, got before=%v after=%v", beforeDone.Load(), afterDone.Load())
			}
			otherAfter, readErr := os.ReadFile(otherKeep)
			if readErr != nil {
				t.Fatalf("ReadFile(%s): %v", otherKeep, readErr)
			}
			if !bytes.Equal(otherAfter, origBefore) {
				t.Fatal("byte-identical 0644 copy was mutated during rejected double-swap")
			}
		})
	})

	t.Run("fails_closed_on_unavailable_or_ambiguous_connection_identity", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		path := filepath.Join(dir, "book.db")
		origBefore := seedInitializedBook(t, path, "orig")

		otherPath := filepath.Join(t.TempDir(), "other", "book.db")
		seedInitializedBook(t, otherPath, "other")

		t.Run("nil_probe", func(t *testing.T) {
			origProbe := inspectSQLiteConnMainFD
			t.Cleanup(func() { inspectSQLiteConnMainFD = origProbe })
			inspectSQLiteConnMainFD = nil

			if b, err := OpenExisting(path); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to fail closed when connection identity probe is nil")
			}
			assertDirEntries(t, dir, "book.db")
		})

		t.Run("probe_error", func(t *testing.T) {
			origProbe := inspectSQLiteConnMainFD
			t.Cleanup(func() { inspectSQLiteConnMainFD = origProbe })
			inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
				return -1, false, errors.New("connection identity unavailable")
			}

			if b, err := OpenExisting(path); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to fail closed when connection identity probe errors")
			}
			assertDirEntries(t, dir, "book.db")
		})

		t.Run("has_moved_reported", func(t *testing.T) {
			origProbe := inspectSQLiteConnMainFD
			t.Cleanup(func() { inspectSQLiteConnMainFD = origProbe })
			inspectSQLiteConnMainFD = func(conn driver.Conn) (int, bool, error) {
				fd, _, err := origProbe(conn)
				return fd, true, err
			}

			if b, err := OpenExisting(path); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to fail closed when SQLite reports HAS_MOVED")
			}
			assertDirEntries(t, dir, "book.db")
		})

		t.Run("invalid_fd", func(t *testing.T) {
			origProbe := inspectSQLiteConnMainFD
			t.Cleanup(func() { inspectSQLiteConnMainFD = origProbe })
			inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
				return -1, false, nil
			}

			if b, err := OpenExisting(path); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to fail closed on invalid connection FD")
			}
			assertDirEntries(t, dir, "book.db")
		})

		t.Run("mismatched_fd", func(t *testing.T) {
			otherFile, err := os.OpenFile(otherPath, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer otherFile.Close()

			origProbe := inspectSQLiteConnMainFD
			t.Cleanup(func() { inspectSQLiteConnMainFD = origProbe })
			inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
				return int(otherFile.Fd()), false, nil
			}

			if b, err := OpenExisting(path); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to fail closed when connection FD points to another Book")
			}
			assertDirEntries(t, dir, "book.db")
		})

		t.Run("readonly_fd_on_same_inode", func(t *testing.T) {
			roFile, err := os.OpenFile(path, os.O_RDONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer roFile.Close()

			origProbe := inspectSQLiteConnMainFD
			t.Cleanup(func() { inspectSQLiteConnMainFD = origProbe })
			inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
				return int(roFile.Fd()), false, nil
			}

			if b, err := OpenExisting(path); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to fail closed when connection FD is not O_RDWR")
			}
			assertDirEntries(t, dir, "book.db")
		})

		t.Run("nil_driver_conn_fails_closed", func(t *testing.T) {
			if _, _, err := defaultInspectSQLiteConnMainFD(nil); err == nil {
				t.Fatal("expected defaultInspectSQLiteConnMainFD(nil) to fail closed")
			}
		})

		t.Run("excluded_pinned_fd_rejected", func(t *testing.T) {
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			fi, err := f.Stat()
			if err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			id, ok := fileIdentityFromInfo(fi)
			if !ok {
				_ = f.Close()
				t.Fatal("fileIdentityFromInfo failed")
			}
			defer retirePinnedBookFile(f, id)

			origProbe := inspectSQLiteConnMainFD
			t.Cleanup(func() { inspectSQLiteConnMainFD = origProbe })
			inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
				return int(f.Fd()), false, nil
			}
			if err := verifySQLiteConnIdentity(nil, id, int(f.Fd())); err == nil {
				t.Fatal("expected verifySQLiteConnIdentity to reject FD equal to pinned validation FD")
			}
		})

		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, origBefore) {
			t.Fatalf("book.db mutated during failed identity checks: err=%v", err)
		}
	})

	t.Run("pre_open_sqlite_permission_and_symlink_races_fail_closed", func(t *testing.T) {
		t.Run("chmod_file_0644", func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "df-live")
			path := filepath.Join(dir, "book.db")
			before := seedInitializedBook(t, path, "orig")

			t.Cleanup(func() { beforeOpenExistingSQLite = nil })
			beforeOpenExistingSQLite = func(abs string) {
				if err := os.Chmod(abs, 0644); err != nil {
					t.Errorf("Chmod(%s, 0644): %v", abs, err)
				}
			}

			if b2, err := OpenExisting(path); err == nil {
				b2.Close()
				t.Fatal("expected error when book.db becomes 0644 before SQLite open")
			}
			assertDirEntries(t, dir, "book.db")
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("book.db mutated during chmod race: err=%v", err)
			}
		})

		t.Run("chmod_dir_0755", func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "df-live")
			path := filepath.Join(dir, "book.db")
			before := seedInitializedBook(t, path, "orig")

			t.Cleanup(func() { beforeOpenExistingSQLite = nil })
			beforeOpenExistingSQLite = func(abs string) {
				if err := os.Chmod(filepath.Dir(abs), 0755); err != nil {
					t.Errorf("Chmod(dir, 0755): %v", err)
				}
			}

			if b2, err := OpenExisting(path); err == nil {
				b2.Close()
				t.Fatal("expected error when parent dir becomes 0755 before SQLite open")
			}
			assertDirEntries(t, dir, "book.db")
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("book.db mutated during dir chmod race: err=%v", err)
			}
		})

		t.Run("replace_with_symlink", func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "df-live")
			path := filepath.Join(dir, "book.db")
			seedInitializedBook(t, path, "orig")

			target := filepath.Join(root, "target", "book.db")
			targetBefore := seedInitializedBook(t, target, "target")

			t.Cleanup(func() { beforeOpenExistingSQLite = nil })
			beforeOpenExistingSQLite = func(abs string) {
				if err := os.Remove(abs); err != nil {
					t.Errorf("Remove(%s): %v", abs, err)
				}
				if err := os.Symlink(target, abs); err != nil {
					t.Errorf("Symlink(%s -> %s): %v", target, abs, err)
				}
			}

			if b2, err := OpenExisting(path); err == nil {
				b2.Close()
				t.Fatal("expected error when book.db is replaced by symlink before SQLite open")
			}
			assertDirEntries(t, dir, "book.db")
			targetAfter, err := os.ReadFile(target)
			if err != nil || !bytes.Equal(targetAfter, targetBefore) {
				t.Fatalf("symlink target book.db mutated: err=%v", err)
			}
		})
	})

	t.Run("concurrent_open_existing_and_close_succeeds", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		path := filepath.Join(dir, "book.db")
		seedInitializedBook(t, path, "concurrent")

		var wg sync.WaitGroup
		errs := make(chan error, 32)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 4 {
					b, err := OpenExisting(path)
					if err != nil {
						errs <- err
						return
					}
					s, err := b.View(0)
					b.Close()
					if err != nil {
						errs <- err
						return
					}
					if s.Seq != 1 || s.Projects["concurrent"].ID != "concurrent" {
						errs <- fmt.Errorf("unexpected state: seq=%d projects=%+v", s.Seq, s.Projects)
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	})

	t.Run("rejects_empty_file_without_initializing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "book.db")
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		b, err := OpenExisting(path)
		if err == nil {
			b.Close()
			t.Fatal("expected error for empty 0-byte file")
		}
		fi, statErr := os.Lstat(path)
		if statErr != nil {
			t.Fatalf("Lstat(%s): %v", path, statErr)
		}
		if fi.Size() != 0 {
			t.Fatalf("empty file was mutated to size %d", fi.Size())
		}
		assertDirEntries(t, dir, "book.db")
	})

	t.Run("rejects_uninitialized_sqlite_without_book_events", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "book.db")
		uri := url.URL{Scheme: "file", Path: path}
		rawDB, err := sql.Open("sqlite", uri.String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec(`CREATE TABLE other(id INTEGER PRIMARY KEY)`); err != nil {
			rawDB.Close()
			t.Fatal(err)
		}
		rawDB.Close()
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}

		b, err := OpenExisting(path)
		if err == nil {
			b.Close()
			t.Fatal("expected error for SQLite DB lacking book_events")
		}
		assertDirEntries(t, dir, "book.db")
	})

	t.Run("rejects_bogus_book_events_schema_without_sidecars", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "book.db")
		uri := url.URL{Scheme: "file", Path: path}
		rawDB, err := sql.Open("sqlite", uri.String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.Exec(`CREATE TABLE book_events(id INTEGER PRIMARY KEY)`); err != nil {
			rawDB.Close()
			t.Fatal(err)
		}
		rawDB.Close()
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}

		b, err := OpenExisting(path)
		if err == nil {
			b.Close()
			t.Fatal("expected error for book_events table with invalid schema")
		}
		assertDirEntries(t, dir, "book.db")
	})

	t.Run("rejects_non_sqlite_garbage_file", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "book.db")
		const garbage = "not a sqlite database\n"
		if err := os.WriteFile(path, []byte(garbage), 0600); err != nil {
			t.Fatal(err)
		}
		b, err := OpenExisting(path)
		if err == nil {
			b.Close()
			t.Fatal("expected error for non-SQLite file")
		}
		got, readErr := os.ReadFile(path)
		if readErr != nil || string(got) != garbage {
			t.Fatalf("garbage file modified: got=%q err=%v", string(got), readErr)
		}
		assertDirEntries(t, dir, "book.db")
	})

	t.Run("rejects_unsafe_modes_and_symlinks", func(t *testing.T) {
		root := t.TempDir()
		validDir := filepath.Join(root, "valid")
		validPath := filepath.Join(validDir, "book.db")
		b, err := Open(validPath)
		if err != nil {
			t.Fatal(err)
		}
		b.Close()

		// Symlinked file inside 0700 dir.
		linkDir := filepath.Join(root, "link-file-dir")
		if err := os.Mkdir(linkDir, 0700); err != nil {
			t.Fatal(err)
		}
		fileLink := filepath.Join(linkDir, "book.db")
		if err := os.Symlink(validPath, fileLink); err != nil {
			t.Fatal(err)
		}
		if b2, err := OpenExisting(fileLink); err == nil {
			b2.Close()
			t.Fatal("expected error for symlinked book.db")
		}

		// Symlinked parent directory.
		dirLink := filepath.Join(root, "link-dir")
		if err := os.Symlink(validDir, dirLink); err != nil {
			t.Fatal(err)
		}
		if b2, err := OpenExisting(filepath.Join(dirLink, "book.db")); err == nil {
			b2.Close()
			t.Fatal("expected error for symlinked parent dir")
		}

		// Non-0600 file permissions (0644 and 0400).
		if err := os.Chmod(validPath, 0644); err != nil {
			t.Fatal(err)
		}
		if b2, err := OpenExisting(validPath); err == nil {
			b2.Close()
			t.Fatal("expected error for 0644 book.db")
		}
		if err := os.Chmod(validPath, 0400); err != nil {
			t.Fatal(err)
		}
		if b2, err := OpenExisting(validPath); err == nil {
			b2.Close()
			t.Fatal("expected error for 0400 book.db")
		}
		if err := os.Chmod(validPath, 0600); err != nil {
			t.Fatal(err)
		}

		// Non-0700 parent directory permissions (0755).
		if err := os.Chmod(validDir, 0755); err != nil {
			t.Fatal(err)
		}
		if b2, err := OpenExisting(validPath); err == nil {
			b2.Close()
			t.Fatal("expected error for 0755 parent dir")
		}
	})

	t.Run("rejects_hard_linked_database_on_open_race_and_reconnect", func(t *testing.T) {
		t.Run("hard_link_before_open", func(t *testing.T) {
			root := t.TempDir()
			primaryDir := filepath.Join(root, "primary")
			primaryPath := filepath.Join(primaryDir, "book.db")
			before := seedInitializedBook(t, primaryPath, "orig")

			altDir := filepath.Join(root, "alternate")
			if err := os.Mkdir(altDir, 0700); err != nil {
				t.Fatal(err)
			}
			altPath := filepath.Join(altDir, "book.db")
			if err := os.Link(primaryPath, altPath); err != nil {
				t.Fatal(err)
			}

			if b, err := OpenExisting(altPath); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to reject hard-linked alias")
			}
			if b, err := OpenExisting(primaryPath); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to reject multiply-linked primary path")
			}
			assertDirEntries(t, altDir, "book.db")
			assertDirEntries(t, primaryDir, "book.db")
			after, err := os.ReadFile(primaryPath)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("primary book.db mutated during rejected hard-link opens: err=%v", err)
			}

			if err := os.Remove(altPath); err != nil {
				t.Fatal(err)
			}
			b, err := OpenExisting(primaryPath)
			if err != nil {
				t.Fatalf("OpenExisting after removing hard link: %v", err)
			}
			b.Close()
		})

		t.Run("hard_link_before_sqlite_open_race", func(t *testing.T) {
			root := t.TempDir()
			primaryDir := filepath.Join(root, "primary")
			primaryPath := filepath.Join(primaryDir, "book.db")
			before := seedInitializedBook(t, primaryPath, "orig")

			altDir := filepath.Join(root, "alternate")
			if err := os.Mkdir(altDir, 0700); err != nil {
				t.Fatal(err)
			}
			altPath := filepath.Join(altDir, "book.db")

			hookCalled := false
			t.Cleanup(func() { beforeOpenExistingSQLite = nil })
			beforeOpenExistingSQLite = func(abs string) {
				hookCalled = true
				if err := os.Link(abs, altPath); err != nil {
					t.Errorf("Link(%s -> %s): %v", abs, altPath, err)
				}
			}

			if b, err := OpenExisting(primaryPath); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to fail closed when hard link appears before SQLite open")
			}
			if !hookCalled {
				t.Fatal("expected pre-SQLite hard-link hook to run")
			}
			assertDirEntries(t, primaryDir, "book.db")
			assertDirEntries(t, altDir, "book.db")
			after, err := os.ReadFile(primaryPath)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("book.db mutated during pre-SQLite hard-link race: err=%v", err)
			}
		})

		t.Run("hard_link_after_sqlite_open_race", func(t *testing.T) {
			root := t.TempDir()
			primaryDir := filepath.Join(root, "primary")
			primaryPath := filepath.Join(primaryDir, "book.db")
			before := seedInitializedBook(t, primaryPath, "orig")

			altDir := filepath.Join(root, "alternate")
			if err := os.Mkdir(altDir, 0700); err != nil {
				t.Fatal(err)
			}
			altPath := filepath.Join(altDir, "book.db")

			hookCalled := false
			t.Cleanup(func() { afterOpenExistingSQLiteOpen = nil })
			afterOpenExistingSQLiteOpen = func(abs string) {
				hookCalled = true
				if err := os.Link(abs, altPath); err != nil {
					t.Errorf("Link(%s -> %s): %v", abs, altPath, err)
				}
			}

			if b, err := OpenExisting(primaryPath); err == nil {
				b.Close()
				t.Fatal("expected OpenExisting to fail closed when hard link appears after SQLite open")
			}
			if !hookCalled {
				t.Fatal("expected post-SQLite hard-link hook to run")
			}
			assertDirEntries(t, primaryDir, "book.db")
			assertDirEntries(t, altDir, "book.db")
			after, err := os.ReadFile(primaryPath)
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("book.db mutated during post-SQLite hard-link race: err=%v", err)
			}
		})

		t.Run("hard_link_before_reconnect_fails_closed", func(t *testing.T) {
			root := t.TempDir()
			primaryDir := filepath.Join(root, "primary")
			primaryPath := filepath.Join(primaryDir, "book.db")
			seedInitializedBook(t, primaryPath, "orig")

			altDir := filepath.Join(root, "alternate")
			if err := os.Mkdir(altDir, 0700); err != nil {
				t.Fatal(err)
			}
			altPath := filepath.Join(altDir, "book.db")

			b, err := OpenExisting(primaryPath)
			if err != nil {
				t.Fatalf("OpenExisting: %v", err)
			}
			defer b.Close()

			if st, err := b.View(0); err != nil || st.Seq != 1 {
				t.Fatalf("initial View: seq=%d err=%v", st.Seq, err)
			}

			if err := os.Link(primaryPath, altPath); err != nil {
				t.Fatal(err)
			}

			b.db.SetConnMaxLifetime(time.Nanosecond)
			time.Sleep(2 * time.Millisecond)

			if _, err := b.View(0); err == nil {
				t.Fatal("expected reconnect View to fail closed while book.db has multiple hard links")
			}
			if err := b.Change(2000, "after-hardlink", func(x *Tx) error {
				x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
				return nil
			}); err == nil {
				t.Fatal("expected reconnect Change to fail closed while book.db has multiple hard links")
			}
			assertDirEntries(t, altDir, "book.db")

			if err := os.Remove(altPath); err != nil {
				t.Fatal(err)
			}
			b.db.SetConnMaxLifetime(0)
			st, err := b.View(0)
			if err != nil || st.Seq != 1 {
				t.Fatalf("View after removing hard link: seq=%d err=%v", st.Seq, err)
			}
		})
	})
}

func TestOpenRejectsReadOnlySQLiteConnection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "df-live", "book.db")
	seed, err := Open(path)
	if err != nil {
		t.Fatalf("Open(seed): %v", err)
	}
	if err := seed.Change(1000, "seed", func(x *Tx) error {
		x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
		return nil
	}); err != nil {
		seed.Close()
		t.Fatalf("seed Change: %v", err)
	}
	seed.Close()

	origOpen := openBookSQLite
	t.Cleanup(func() { openBookSQLite = origOpen })
	openBookSQLite = func(string) (*sql.DB, error) {
		u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
		return sql.Open("sqlite", u.String())
	}

	bad, err := Open(path)
	if err == nil {
		if bad != nil {
			bad.Close()
		}
		t.Fatal("expected Open to reject a read-only SQLite connection")
	}
	if !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected read-only rejection error, got %v", err)
	}

	bookFDState.mu.Lock()
	active := len(bookFDState.active)
	deferred := len(bookFDState.deferred)
	deferredClosers := len(bookFDState.deferredClosers)
	pins := len(bookFDState.pins)
	unknown := len(bookFDState.unknownDeferred)
	unknownClosers := len(bookFDState.unknownDeferredClosers)
	bookFDState.mu.Unlock()
	if active != 0 || deferred != 0 || deferredClosers != 0 || pins != 0 || unknown != 0 || unknownClosers != 0 {
		t.Fatalf("expected clean bookFDState after read-only Open rejection, got active=%d deferred=%d deferredClosers=%d pins=%d unknown=%d unknownClosers=%d", active, deferred, deferredClosers, pins, unknown, unknownClosers)
	}

	openBookSQLite = origOpen
	good, err := Open(path)
	if err != nil {
		t.Fatalf("Open after restoring writable opener: %v", err)
	}
	st, err := good.View(0)
	if err != nil {
		good.Close()
		t.Fatalf("View: %v", err)
	}
	good.Close()
	if st.Seq != 1 || st.Projects["p1"].ID != "p1" {
		t.Fatalf("unexpected state after read-only rejection: seq=%d projects=%+v", st.Seq, st.Projects)
	}
}

func assertCleanBookFDState(t *testing.T, label string) {
	t.Helper()
	bookFDState.mu.Lock()
	active := len(bookFDState.active)
	deferred := len(bookFDState.deferred)
	deferredClosers := len(bookFDState.deferredClosers)
	readers := len(bookFDState.eventsReaders)
	pins := len(bookFDState.pins)
	opening := len(bookFDState.opening)
	unknown := len(bookFDState.unknownDeferred)
	unknownClosers := len(bookFDState.unknownDeferredClosers)
	unknownInFlight := bookFDState.unknownInFlight
	deferredInFlight := len(bookFDState.deferredInFlight)
	totalInFlight := bookFDState.totalInFlight
	bookFDState.mu.Unlock()
	if active != 0 || deferred != 0 || deferredClosers != 0 || readers != 0 || pins != 0 || opening != 0 ||
		unknown != 0 || unknownClosers != 0 || unknownInFlight != 0 || deferredInFlight != 0 || totalInFlight != 0 {
		t.Fatalf("%s: expected clean bookFDState, got active=%d deferred=%d deferredClosers=%d readers=%d pins=%d opening=%d unknown=%d unknownClosers=%d unknownInFlight=%d deferredInFlight=%d totalInFlight=%d",
			label, active, deferred, deferredClosers, readers, pins, opening, unknown, unknownClosers, unknownInFlight, deferredInFlight, totalInFlight)
	}
}

func TestOpenCloses0644CreationRace(t *testing.T) {
	t.Run("disappears_after_create_does_not_create_0644", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		path := filepath.Join(dir, "book.db")

		hookCalled := false
		t.Cleanup(func() { beforeOpenSQLite = nil })
		beforeOpenSQLite = func(abs string) {
			hookCalled = true
			fi, err := os.Lstat(abs)
			if err != nil {
				t.Errorf("expected O_CREATE|O_EXCL file before SQLite open: %v", err)
				return
			}
			if fi.Mode() != 0600 {
				t.Errorf("expected created file mode 0600, got %o", fi.Mode())
			}
			if err := os.Remove(abs); err != nil {
				t.Errorf("Remove(%s): %v", abs, err)
			}
		}

		b, err := Open(path)
		if err == nil {
			b.Close()
			t.Fatal("expected Open to fail closed when newly created file disappears before SQLite open")
		}
		if !hookCalled {
			t.Fatal("expected beforeOpenSQLite hook to run")
		}
		if fi, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no file recreated by SQLite (e.g. 0644), got fi=%v err=%v", fi, statErr)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty directory after disappearance race, got %d entries", len(entries))
		}
		assertCleanBookFDState(t, "disappears_after_create")
	})

	t.Run("disappears_after_existing_lstat_does_not_create_0644", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "df-live")
		path := filepath.Join(dir, "book.db")
		seed, err := Open(path)
		if err != nil {
			t.Fatalf("Open(seed): %v", err)
		}
		seed.Close()

		hookCalled := false
		t.Cleanup(func() { beforeOpenSQLite = nil })
		beforeOpenSQLite = func(abs string) {
			hookCalled = true
			if err := os.Remove(abs); err != nil {
				t.Errorf("Remove(%s): %v", abs, err)
			}
		}

		b, err := Open(path)
		if err == nil {
			b.Close()
			t.Fatal("expected Open to fail closed when existing file disappears before SQLite open")
		}
		if !hookCalled {
			t.Fatal("expected beforeOpenSQLite hook to run")
		}
		if fi, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected SQLite mode=rw not to recreate file, got fi=%v err=%v", fi, statErr)
		}
		assertCleanBookFDState(t, "disappears_after_existing_lstat")
	})

	t.Run("replaced_before_sqlite_open_fails_closed", func(t *testing.T) {
		cases := []struct {
			name    string
			replace func(t *testing.T, root, abs string) (checkPath string, wantContent []byte)
		}{
			{
				name: "0644_regular_file",
				replace: func(t *testing.T, _ string, abs string) (string, []byte) {
					want := []byte("foreign-0644-content")
					if err := os.Remove(abs); err != nil {
						t.Errorf("Remove(%s): %v", abs, err)
					}
					if err := os.WriteFile(abs, want, 0644); err != nil {
						t.Errorf("WriteFile(%s): %v", abs, err)
					}
					if err := os.Chmod(abs, 0644); err != nil {
						t.Errorf("Chmod(%s, 0644): %v", abs, err)
					}
					return abs, want
				},
			},
			{
				name: "symlink_to_0600_target",
				replace: func(t *testing.T, root, abs string) (string, []byte) {
					want := []byte("foreign-symlink-target")
					target := filepath.Join(root, "target.db")
					if err := os.WriteFile(target, want, 0600); err != nil {
						t.Errorf("WriteFile(%s): %v", target, err)
					}
					if err := os.Remove(abs); err != nil {
						t.Errorf("Remove(%s): %v", abs, err)
					}
					if err := os.Symlink(target, abs); err != nil {
						t.Errorf("Symlink(%s -> %s): %v", target, abs, err)
					}
					return target, want
				},
			},
			{
				name: "different_0600_inode",
				replace: func(t *testing.T, _ string, abs string) (string, []byte) {
					want := []byte("different-0600-inode")
					if err := os.Remove(abs); err != nil {
						t.Errorf("Remove(%s): %v", abs, err)
					}
					if err := os.WriteFile(abs, want, 0600); err != nil {
						t.Errorf("WriteFile(%s): %v", abs, err)
					}
					return abs, want
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				dir := filepath.Join(root, "df-live")
				path := filepath.Join(dir, "book.db")

				var checkPath string
				var wantContent []byte
				hookCalled := false
				t.Cleanup(func() { beforeOpenSQLite = nil })
				beforeOpenSQLite = func(abs string) {
					hookCalled = true
					checkPath, wantContent = tc.replace(t, root, abs)
				}

				b, err := Open(path)
				if err == nil {
					b.Close()
					t.Fatalf("expected Open to fail closed on %s replacement", tc.name)
				}
				if !hookCalled {
					t.Fatal("expected beforeOpenSQLite hook to run")
				}
				got, readErr := os.ReadFile(checkPath)
				if readErr != nil || !bytes.Equal(got, wantContent) {
					t.Fatalf("replaced file mutated during rejected Open: got=%q want=%q err=%v", got, wantContent, readErr)
				}
				if _, walErr := os.Stat(path + "-wal"); !errors.Is(walErr, os.ErrNotExist) {
					t.Fatalf("expected no -wal sidecar on rejected Open, got err=%v", walErr)
				}
				assertCleanBookFDState(t, "replaced_"+tc.name)
			})
		}
	})

	t.Run("normal_create_has_strict_0600_mode", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "df-live", "book.db")
		b, err := Open(path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if err := b.Change(1000, "init", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			b.Close()
			t.Fatalf("Change: %v", err)
		}
		b.Close()

		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("Lstat: %v", err)
		}
		if fi.Mode() != 0600 {
			t.Fatalf("expected strict 0600 file mode, got %o", fi.Mode())
		}
		assertCleanBookFDState(t, "normal_create")
	})
}

func TestFstatFailurePreservesPOSIXLockAndDrains(t *testing.T) {
	t.Parallel() // every injected failure is in a child with a private Book
	newEmptyInitializedBook := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "df-live", "book.db")
		b, err := Open(path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		b.Close()
		return path
	}
	runPOSIXHelper := func(t *testing.T, mode, path string) {
		t.Helper()
		// Each helper owns a separate Book and injects faults only in its child process.
		t.Parallel()
		if _, err := os.ReadFile("/proc/locks"); err != nil {
			t.Skipf("/proc/locks unavailable: %v", err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
		env := make([]string, 0, len(os.Environ())+3)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "MODERNC_SQLITE_OFD_LOCK=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env,
			"MODERNC_SQLITE_OFD_LOCK=0",
			"DF_BOOK_DURABILITY_HELPER="+mode,
			"DF_BOOK_DURABILITY_PATH="+path,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s failed: %v\n%s", mode, err, string(out))
		}
	}

	t.Run("readonly_open_rejection_preserves_existing_posix_lock", func(t *testing.T) {
		runPOSIXHelper(t, "readonly_open_preserves_posix_lock", newEmptyInitializedBook(t))
	})

	t.Run("fstat_failure_defers_unknown_fd_and_preserves_posix_lock", func(t *testing.T) {
		runPOSIXHelper(t, "posix_fstat_failure_preserves_locks", newEmptyInitializedBook(t))
	})

	t.Run("second_open_valid_pin_failure_after_last_close_drains_unknown_fd", func(t *testing.T) {
		runPOSIXHelper(t, "posix_fstat_second_open_valid_pin_failure_drains_unknown", newEmptyInitializedBook(t))
	})

	t.Run("fstat_failure_unknown_deferred_growth_is_bounded_and_drains", func(t *testing.T) {
		runPOSIXHelper(t, "posix_fstat_failure_bounded_unknown_deferred", newEmptyInitializedBook(t))
	})

	t.Run("valid_for_pin_false_known_deferred_growth_is_bounded_and_drains", func(t *testing.T) {
		runPOSIXHelper(t, "posix_valid_for_pin_false_bounded_deferred", newEmptyInitializedBook(t))
	})
}

func TestOpenExistingCrossProcessHelper(t *testing.T) {
	mode := os.Getenv("DF_BOOK_DURABILITY_HELPER")
	if mode == "" {
		return
	}
	path := os.Getenv("DF_BOOK_DURABILITY_PATH")
	if path == "" {
		t.Fatal("missing DF_BOOK_DURABILITY_PATH")
	}
	switch mode {
	case "sqlite_read_close":
		wantCount, err := strconv.Atoi(os.Getenv("DF_BOOK_DURABILITY_EXPECT"))
		if err != nil {
			t.Fatalf("parse DF_BOOK_DURABILITY_EXPECT: %v", err)
		}
		// Verify the parent process actually holds SQLite's POSIX lock on book.db
		// (SHARED_FIRST=0x40000002..0x40000200). If the parent closed any raw FD
		// on book.db, the kernel dropped the POSIX lock and F_GETLK returns F_UNLCK.
		probeFile, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open probeFile: %v", err)
		}
		fl := unix.Flock_t{
			Type:   unix.F_WRLCK,
			Whence: 0,
			Start:  0x40000000,
			Len:    512,
		}
		if err := unix.FcntlFlock(probeFile.Fd(), unix.F_GETLK, &fl); err != nil {
			_ = probeFile.Close()
			t.Fatalf("F_GETLK: %v", err)
		}
		_ = probeFile.Close()
		if fl.Type == unix.F_UNLCK {
			t.Fatalf("parent process lost SQLite POSIX lock on book.db (F_GETLK returned F_UNLCK)")
		}

		uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=busy_timeout(10000)"}
		db, err := sql.Open("sqlite", uri.String())
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		var got int
		if err := db.QueryRow(`SELECT count(*) FROM book_events`).Scan(&got); err != nil {
			_ = db.Close()
			t.Fatalf("SELECT count(*): %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("db.Close: %v", err)
		}
		if got != wantCount {
			t.Fatalf("count(*) = %d, want %d", got, wantCount)
		}
	case "readonly_open_preserves_posix_lock":
		if sqlite.OFDLockingEnabled() {
			t.Fatal("expected OFD locking to be disabled under MODERNC_SQLITE_OFD_LOCK=0")
		}
		a, err := Open(path)
		if err != nil {
			t.Fatalf("Open(a): %v", err)
		}
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev1: %v", err)
		}

		origOpen := openBookSQLite
		openBookSQLite = func(string) (*sql.DB, error) {
			u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
			return sql.Open("sqlite", u.String())
		}
		bad, badErr := Open(path)
		openBookSQLite = origOpen
		if badErr == nil {
			if bad != nil {
				bad.Close()
			}
			a.Close()
			t.Fatal("expected Open to reject read-only SQLite connection while A active")
		}
		if !strings.Contains(badErr.Error(), "read-only") {
			a.Close()
			t.Fatalf("expected read-only rejection error, got %v", badErr)
		}

		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"DF_BOOK_DURABILITY_HELPER=probe_lock_range",
			"DF_BOOK_DURABILITY_PATH="+path,
			"DF_BOOK_DURABILITY_LOCK_START="+strconv.FormatInt(0x40000000, 10),
			"DF_BOOK_DURABILITY_LOCK_LEN=512",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			a.Close()
			t.Fatalf("POSIX lock dropped after read-only Open rejection: %v\n%s", err, string(out))
		}

		if err := a.Change(2000, "ev2", func(x *Tx) error {
			x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev2 after read-only Open rejection: %v", err)
		}
		a.Close()

		bookFDState.mu.Lock()
		remDef := len(bookFDState.deferred)
		remPins := len(bookFDState.pins)
		remAct := len(bookFDState.active)
		remUnknown := len(bookFDState.unknownDeferred)
		bookFDState.mu.Unlock()
		if remDef != 0 || remPins != 0 || remAct != 0 || remUnknown != 0 {
			t.Fatalf("expected clean bookFDState after read-only rejection, got deferred=%d pins=%d active=%d unknown=%d", remDef, remPins, remAct, remUnknown)
		}
	case "posix_fstat_failure_preserves_locks":
		if sqlite.OFDLockingEnabled() {
			t.Fatal("expected OFD locking to be disabled under MODERNC_SQLITE_OFD_LOCK=0")
		}
		a, err := Open(path)
		if err != nil {
			t.Fatalf("Open(a): %v", err)
		}
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev1: %v", err)
		}

		origFstat := fstatBookFD
		fstatBookFD = func(int, *unix.Stat_t) error {
			return errors.New("injected fstat failure")
		}
		bad, badErr := OpenExisting(path)
		fstatBookFD = origFstat
		if badErr == nil {
			if bad != nil {
				bad.Close()
			}
			a.Close()
			t.Fatal("expected OpenExisting to fail on injected Fstat error")
		}
		if bad != nil {
			bad.Close()
			a.Close()
			t.Fatal("expected nil Book on injected Fstat failure")
		}

		bookFDState.mu.Lock()
		unknownWhileActive := len(bookFDState.unknownDeferred)
		bookFDState.mu.Unlock()
		if unknownWhileActive != 1 {
			a.Close()
			t.Fatalf("expected 1 deferred unknown-identity FD while A active, got %d", unknownWhileActive)
		}

		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"DF_BOOK_DURABILITY_HELPER=probe_lock_range",
			"DF_BOOK_DURABILITY_PATH="+path,
			"DF_BOOK_DURABILITY_LOCK_START="+strconv.FormatInt(0x40000000, 10),
			"DF_BOOK_DURABILITY_LOCK_LEN=512",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			a.Close()
			t.Fatalf("existing SQLite POSIX lock dropped by Fstat failure: %v\n%s", err, string(out))
		}

		if err := a.Change(2000, "ev2", func(x *Tx) error {
			x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev2 after Fstat failure: %v", err)
		}
		a.Close()

		bookFDState.mu.Lock()
		remDef := len(bookFDState.deferred)
		remPins := len(bookFDState.pins)
		remAct := len(bookFDState.active)
		remUnknown := len(bookFDState.unknownDeferred)
		bookFDState.mu.Unlock()
		if remDef != 0 || remPins != 0 || remAct != 0 || remUnknown != 0 {
			t.Fatalf("expected unknown-identity FD and handles to drain after A.Close, got deferred=%d pins=%d active=%d unknown=%d", remDef, remPins, remAct, remUnknown)
		}

		verify, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("final OpenExisting: %v", err)
		}
		st, err := verify.View(0)
		verify.Close()
		if err != nil {
			t.Fatalf("final View: %v", err)
		}
		if st.Seq != 2 || st.Projects["p1"].ID != "p1" || st.Projects["p2"].ID != "p2" {
			t.Fatalf("unexpected final state after Fstat failure: seq=%d projects=%+v", st.Seq, st.Projects)
		}
	case "posix_fstat_second_open_valid_pin_failure_drains_unknown":
		if sqlite.OFDLockingEnabled() {
			t.Fatal("expected OFD locking to be disabled under MODERNC_SQLITE_OFD_LOCK=0")
		}
		a, err := Open(path)
		if err != nil {
			t.Fatalf("Open(a): %v", err)
		}
		defer a.Close()
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			t.Fatalf("Change ev1: %v", err)
		}

		origFstat := fstatBookFD
		fstatBookFD = func(int, *unix.Stat_t) error {
			return errors.New("injected fstat failure")
		}
		first, firstErr := OpenExisting(path)
		fstatBookFD = origFstat
		if first != nil {
			first.Close()
		}
		if firstErr == nil {
			t.Fatal("expected first OpenExisting to fail on injected Fstat error")
		}

		bookFDState.mu.Lock()
		if len(bookFDState.unknownDeferred) != 1 {
			n := len(bookFDState.unknownDeferred)
			bookFDState.mu.Unlock()
			t.Fatalf("expected 1 parked unknown FD while A active, got %d", n)
		}
		savedFD := int(bookFDState.unknownDeferred[0].Fd())
		bookFDState.mu.Unlock()

		closedA := false
		fstatBookFD = func(fd int, st *unix.Stat_t) error {
			if err := unix.Fstat(fd, st); err != nil {
				return err
			}
			// Force validForPin failure after closing A inside the Fstat hook.
			st.Mode = st.Mode&^0o7777 | 0o644
			if !closedA {
				closedA = true
				a.Close()
			}
			return nil
		}
		second, secondErr := OpenExisting(path)
		fstatBookFD = origFstat
		if second != nil {
			second.Close()
		}
		if secondErr == nil {
			t.Fatal("expected second OpenExisting to fail validForPin after A.Close")
		}
		if !closedA {
			t.Fatal("expected second OpenExisting Fstat hook to close A")
		}

		bookFDState.mu.Lock()
		remainingUnknown := len(bookFDState.unknownDeferred)
		remainingActive := len(bookFDState.active)
		remainingOpening := len(bookFDState.opening)
		remainingInFlight := bookFDState.unknownInFlight
		bookFDState.mu.Unlock()
		if remainingUnknown != 0 || remainingActive != 0 || remainingOpening != 0 || remainingInFlight != 0 {
			t.Fatalf("expected failed second OpenExisting to drain state, got unknown=%d active=%d opening=%d inFlight=%d", remainingUnknown, remainingActive, remainingOpening, remainingInFlight)
		}
		if _, err := unix.FcntlInt(uintptr(savedFD), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
			t.Fatalf("expected parked unknown FD %d to be closed (EBADF), got err=%v", savedFD, err)
		}
	case "posix_fstat_failure_bounded_unknown_deferred":
		if sqlite.OFDLockingEnabled() {
			t.Fatal("expected OFD locking to be disabled under MODERNC_SQLITE_OFD_LOCK=0")
		}
		a, err := Open(path)
		if err != nil {
			t.Fatalf("Open(a): %v", err)
		}
		defer a.Close()
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			t.Fatalf("Change ev1: %v", err)
		}

		origFstat := fstatBookFD
		fstatBookFD = func(int, *unix.Stat_t) error {
			return errors.New("injected fstat failure")
		}
		for i := range maxUnknownDeferredBookFDs + 10 {
			bad, badErr := OpenExisting(path)
			if bad != nil {
				bad.Close()
			}
			if badErr == nil {
				fstatBookFD = origFstat
				t.Fatalf("attempt %d: expected OpenExisting to fail closed", i)
			}
			bookFDState.mu.Lock()
			pending := len(bookFDState.unknownDeferred)
			inFlight := bookFDState.unknownInFlight
			bookFDState.mu.Unlock()
			if pending > maxUnknownDeferredBookFDs {
				fstatBookFD = origFstat
				t.Fatalf("attempt %d: unknownDeferred=%d exceeds cap %d", i, pending, maxUnknownDeferredBookFDs)
			}
			if inFlight != 0 {
				fstatBookFD = origFstat
				t.Fatalf("attempt %d: leaked unknownInFlight=%d", i, inFlight)
			}
		}
		fstatBookFD = origFstat

		bookFDState.mu.Lock()
		parkedCount := len(bookFDState.unknownDeferred)
		if parkedCount != maxUnknownDeferredBookFDs {
			bookFDState.mu.Unlock()
			t.Fatalf("expected parked unknown FDs at cap %d, got %d", maxUnknownDeferredBookFDs, parkedCount)
		}
		parkedFDs := make([]int, 0, parkedCount)
		for _, f := range bookFDState.unknownDeferred {
			parkedFDs = append(parkedFDs, int(f.Fd()))
		}
		bookFDState.mu.Unlock()

		if held, known := processHoldsPOSIXLock(a.fileID); !known || !held {
			t.Fatalf("expected A POSIX lock to remain intact after Fstat failure burst (known=%v held=%v)", known, held)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"DF_BOOK_DURABILITY_HELPER=probe_lock_range",
			"DF_BOOK_DURABILITY_PATH="+path,
			"DF_BOOK_DURABILITY_LOCK_START="+strconv.FormatInt(0x40000000, 10),
			"DF_BOOK_DURABILITY_LOCK_LEN=512",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("POSIX lock dropped after Fstat failure burst: %v\n%s", err, string(out))
		}
		if err := a.Change(2000, "ev2", func(x *Tx) error {
			x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			t.Fatalf("Change ev2 after Fstat failure burst: %v", err)
		}

		a.Close()
		bookFDState.mu.Lock()
		remainingUnknown := len(bookFDState.unknownDeferred)
		remainingDeferred := len(bookFDState.deferred)
		remainingPins := len(bookFDState.pins)
		remainingActive := len(bookFDState.active)
		remainingInFlight := bookFDState.unknownInFlight
		bookFDState.mu.Unlock()
		if remainingUnknown != 0 || remainingDeferred != 0 || remainingPins != 0 || remainingActive != 0 || remainingInFlight != 0 {
			t.Fatalf("expected all state to drain after A.Close, got unknown=%d deferred=%d pins=%d active=%d inFlight=%d", remainingUnknown, remainingDeferred, remainingPins, remainingActive, remainingInFlight)
		}
		for _, fd := range parkedFDs {
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
				t.Fatalf("expected parked unknown FD %d to be closed (EBADF), got err=%v", fd, err)
			}
		}
	case "posix_valid_for_pin_false_bounded_deferred":
		if sqlite.OFDLockingEnabled() {
			t.Fatal("expected OFD locking to be disabled under MODERNC_SQLITE_OFD_LOCK=0")
		}
		a, err := Open(path)
		if err != nil {
			t.Fatalf("Open(a): %v", err)
		}
		defer a.Close()
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			t.Fatalf("Change ev1: %v", err)
		}
		fid := a.fileID

		var fstatCalls atomic.Int32
		origFstat := fstatBookFD
		fstatBookFD = func(fd int, st *unix.Stat_t) error {
			fstatCalls.Add(1)
			if err := unix.Fstat(fd, st); err != nil {
				return err
			}
			// Known inode matches lstatID, but mode 0644 makes validForPin == false.
			st.Mode = st.Mode&^0o7777 | 0o644
			return nil
		}

		// Sequential burst exceeding maxDeferredBookFDsPerInode.
		for i := range maxDeferredBookFDsPerInode + 10 {
			bad, badErr := OpenExisting(path)
			if bad != nil {
				bad.Close()
			}
			if badErr == nil {
				fstatBookFD = origFstat
				t.Fatalf("attempt %d: expected OpenExisting to fail closed on validForPin==false", i)
			}
			bookFDState.mu.Lock()
			pending := len(bookFDState.deferred[fid])
			inFlight := bookFDState.deferredInFlight[fid]
			unkInFlight := bookFDState.unknownInFlight
			totInFlight := bookFDState.totalInFlight
			bookFDState.mu.Unlock()
			if pending > maxDeferredBookFDsPerInode {
				fstatBookFD = origFstat
				t.Fatalf("attempt %d: deferred[id]=%d exceeds cap %d", i, pending, maxDeferredBookFDsPerInode)
			}
			if inFlight != 0 || unkInFlight != 0 || totInFlight != 0 {
				fstatBookFD = origFstat
				t.Fatalf("attempt %d: leaked in-flight counters deferredInFlight=%d unknownInFlight=%d totalInFlight=%d", i, inFlight, unkInFlight, totInFlight)
			}
		}

		// Concurrent burst while already at cap must also fail closed before os.OpenFile.
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				bad, badErr := OpenExisting(path)
				if bad != nil {
					bad.Close()
				}
				if badErr == nil {
					t.Errorf("concurrent OpenExisting unexpectedly succeeded at deferred cap")
				}
			}()
		}
		wg.Wait()
		fstatBookFD = origFstat

		if gotCalls := int(fstatCalls.Load()); gotCalls != maxDeferredBookFDsPerInode {
			t.Fatalf("expected exactly %d os.OpenFile+fstat attempts before cap blocked opens, got %d", maxDeferredBookFDsPerInode, gotCalls)
		}

		bookFDState.mu.Lock()
		parkedCount := len(bookFDState.deferred[fid])
		pinsCount := len(bookFDState.pins)
		if parkedCount != maxDeferredBookFDsPerInode || pinsCount != 0 {
			bookFDState.mu.Unlock()
			t.Fatalf("expected parked deferred[id]=%d pins=0, got deferred=%d pins=%d", maxDeferredBookFDsPerInode, parkedCount, pinsCount)
		}
		parkedFDs := make([]int, 0, parkedCount)
		for _, f := range bookFDState.deferred[fid] {
			parkedFDs = append(parkedFDs, int(f.Fd()))
		}
		bookFDState.mu.Unlock()

		// A's POSIX lock must remain intact and A must still commit ev2.
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"DF_BOOK_DURABILITY_HELPER=probe_lock_range",
			"DF_BOOK_DURABILITY_PATH="+path,
			"DF_BOOK_DURABILITY_LOCK_START="+strconv.FormatInt(0x40000000, 10),
			"DF_BOOK_DURABILITY_LOCK_LEN=512",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("POSIX lock dropped during validForPin==false burst: %v\n%s", err, string(out))
		}
		if err := a.Change(2000, "ev2", func(x *Tx) error {
			x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			t.Fatalf("Change ev2 after validForPin==false burst: %v", err)
		}

		a.Close()
		assertCleanBookFDState(t, "after_valid_for_pin_false_A_close")
		for _, fd := range parkedFDs {
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
				t.Fatalf("expected parked deferred FD %d to be closed (EBADF), got err=%v", fd, err)
			}
		}

		verifyBook, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("final OpenExisting after drain: %v", err)
		}
		st, err := verifyBook.View(0)
		verifyBook.Close()
		if err != nil {
			t.Fatalf("final View: %v", err)
		}
		if st.Seq != 2 || st.Projects["p1"].ID != "p1" || st.Projects["p2"].ID != "p2" {
			t.Fatalf("unexpected final state after validForPin==false drain: seq=%d projects=%+v", st.Seq, st.Projects)
		}
	case "manual_posix_lock_identity_failure_suite":
		wantOFD := os.Getenv("DF_BOOK_DURABILITY_EXPECT_OFD") == "1"
		if sqlite.OFDLockingEnabled() != wantOFD {
			t.Fatalf("OFDLockingEnabled() = %v, want %v", sqlite.OFDLockingEnabled(), wantOFD)
		}
		const lockStart = 0x50000000
		const lockLen = 1
		probeManualLock := func(stage string) {
			t.Helper()
			cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
			cmd.Env = append(os.Environ(),
				"DF_BOOK_DURABILITY_HELPER=probe_lock_range",
				"DF_BOOK_DURABILITY_PATH="+path,
				"DF_BOOK_DURABILITY_LOCK_START="+strconv.FormatInt(lockStart, 10),
				"DF_BOOK_DURABILITY_LOCK_LEN="+strconv.FormatInt(lockLen, 10),
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: manual POSIX lock dropped (F_GETLK failed): %v\n%s", stage, err, string(out))
			}
		}

		lockFile, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open lockFile: %v", err)
		}
		defer lockFile.Close()
		fl := unix.Flock_t{
			Type:   unix.F_WRLCK,
			Whence: 0,
			Start:  lockStart,
			Len:    lockLen,
		}
		if err := unix.FcntlFlock(lockFile.Fd(), unix.F_SETLK, &fl); err != nil {
			t.Fatalf("F_SETLK manual POSIX lock: %v", err)
		}

		// 1. Injected SQLite identity-verification failure (with NO active Book)
		// must NOT drop the process's pre-existing manual POSIX lock.
		origProbe := inspectSQLiteConnMainFD
		probeCalled := false
		inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
			probeCalled = true
			return -1, false, errors.New("injected identity probe failure")
		}
		bad, badErr := OpenExisting(path)
		inspectSQLiteConnMainFD = origProbe
		if bad != nil {
			bad.Close()
		}
		if badErr == nil || !probeCalled {
			t.Fatalf("expected OpenExisting identity probe failure (probeCalled=%v, err=%v)", probeCalled, badErr)
		}
		probeManualLock("after_injected_identity_probe_failure")

		// 2. Post-open chmod failure (known inode, failed verifySQLiteConnIdentity / verifyPostOpen)
		// must ALSO preserve the pre-existing manual POSIX lock.
		hookCalled := false
		afterOpenExistingSQLiteOpen = func(abs string) {
			hookCalled = true
			if err := os.Chmod(abs, 0644); err != nil {
				t.Errorf("Chmod(0644): %v", err)
			}
		}
		bad2, bad2Err := OpenExisting(path)
		afterOpenExistingSQLiteOpen = nil
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatalf("restore Chmod(0600): %v", err)
		}
		if bad2 != nil {
			bad2.Close()
		}
		if bad2Err == nil || !hookCalled {
			t.Fatalf("expected post-open chmod failure (hookCalled=%v, err=%v)", hookCalled, bad2Err)
		}
		probeManualLock("after_post_open_chmod_failure")

		// 3. Repeated identity-probe failures while manual POSIX lock held must stay
		// bounded by maxUnknownDeferredBookFDs and still preserve the lock.
		inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
			return -1, false, errors.New("injected burst identity failure")
		}
		for i := range maxUnknownDeferredBookFDs + 5 {
			b, err := OpenExisting(path)
			if b != nil {
				b.Close()
			}
			if err == nil {
				inspectSQLiteConnMainFD = origProbe
				t.Fatalf("burst %d: expected OpenExisting to fail closed", i)
			}
			bookFDState.mu.Lock()
			unk := len(bookFDState.unknownDeferred) + len(bookFDState.unknownDeferredClosers)
			bookFDState.mu.Unlock()
			if unk > maxUnknownDeferredBookFDs {
				inspectSQLiteConnMainFD = origProbe
				t.Fatalf("burst %d: unknown deferred closers=%d exceeds cap %d", i, unk, maxUnknownDeferredBookFDs)
			}
		}
		inspectSQLiteConnMainFD = origProbe
		probeManualLock("after_identity_failure_burst")

		// 4. Release manual POSIX lock and verify a subsequent OpenExisting+Close
		// succeeds on the very first attempt and drains all parked resources cleanly.
		if err := lockFile.Close(); err != nil {
			t.Fatalf("lockFile.Close: %v", err)
		}
		okBook, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting after manual POSIX lock released: %v", err)
		}
		if _, err := okBook.View(0); err != nil {
			okBook.Close()
			t.Fatalf("View after manual POSIX lock released: %v", err)
		}
		okBook.Close()
		assertCleanBookFDState(t, "after_manual_posix_lock_released")
	case "unreadable_proc_locks_fails_safe_suite":
		wantOFD := os.Getenv("DF_BOOK_DURABILITY_EXPECT_OFD") == "1"
		if sqlite.OFDLockingEnabled() != wantOFD {
			t.Fatalf("OFDLockingEnabled() = %v, want %v", sqlite.OFDLockingEnabled(), wantOFD)
		}
		const lockStart = 0x50000000
		const lockLen = 1
		probeManualLock := func(stage string) {
			t.Helper()
			cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
			cmd.Env = append(os.Environ(),
				"DF_BOOK_DURABILITY_HELPER=probe_lock_range",
				"DF_BOOK_DURABILITY_PATH="+path,
				"DF_BOOK_DURABILITY_LOCK_START="+strconv.FormatInt(lockStart, 10),
				"DF_BOOK_DURABILITY_LOCK_LEN="+strconv.FormatInt(lockLen, 10),
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: manual POSIX lock dropped while /proc/locks unreadable: %v\n%s", stage, err, string(out))
			}
		}

		lockFile, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open lockFile: %v", err)
		}
		defer lockFile.Close()
		stLock, err := lockFile.Stat()
		if err != nil {
			t.Fatalf("Stat(lockFile): %v", err)
		}
		fid, ok := fileIdentityFromInfo(stLock)
		if !ok {
			t.Fatal("fileIdentityFromInfo failed")
		}
		fl := unix.Flock_t{
			Type:   unix.F_WRLCK,
			Whence: 0,
			Start:  lockStart,
			Len:    lockLen,
		}
		if err := unix.FcntlFlock(lockFile.Fd(), unix.F_SETLK, &fl); err != nil {
			t.Fatalf("F_SETLK manual POSIX lock: %v", err)
		}

		origReadProcLocks := readProcLocks
		readProcLocks = func() ([]byte, error) {
			return nil, errors.New("injected /proc/locks unreadable")
		}
		defer func() { readProcLocks = origReadProcLocks }()

		if held, known := processHoldsPOSIXLock(fid); held || known {
			t.Fatalf("expected processHoldsPOSIXLock=(false,false) when /proc/locks unreadable, got (%v,%v)", held, known)
		}

		// 1. retirePinnedBookFile must NOT treat unreadable /proc/locks as lock-free.
		rawFDFile, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open rawFDFile: %v", err)
		}
		rawFDNum := int(rawFDFile.Fd())
		retirePinnedBookFile(rawFDFile, fid)
		if _, err := unix.FcntlInt(uintptr(rawFDNum), unix.F_GETFD, 0); err != nil {
			t.Fatalf("expected rawFDFile %d to remain parked (not closed) when /proc/locks unreadable, got err=%v", rawFDNum, err)
		}
		probeManualLock("after_retirePinnedBookFile_unreadable_proc_locks")

		// 2. Explicit drain attempts must fail safe while /proc/locks is unreadable.
		bookFDState.mu.Lock()
		drainAndCloseDeferredBookFDsLocked(fid)
		drainAllDeferredBookFDsLocked(nil)
		drainUnknownBookFDsLocked()
		defCount := len(bookFDState.deferred[fid])
		bookFDState.mu.Unlock()
		if defCount == 0 {
			t.Fatal("expected deferred[fid] NOT to drain when /proc/locks is unreadable")
		}
		if _, err := unix.FcntlInt(uintptr(rawFDNum), unix.F_GETFD, 0); err != nil {
			t.Fatalf("expected rawFDFile %d still open after drain attempt under unreadable /proc/locks: %v", rawFDNum, err)
		}
		probeManualLock("after_drain_attempts_unreadable_proc_locks")

		// 3. Injected identity failure in OpenExisting under unreadable /proc/locks
		// must park SQLite closer and preserve manual POSIX lock.
		origProbe := inspectSQLiteConnMainFD
		inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
			return -1, false, errors.New("injected identity failure under unreadable /proc/locks")
		}
		bad, badErr := OpenExisting(path)
		inspectSQLiteConnMainFD = origProbe
		if bad != nil {
			bad.Close()
		}
		if badErr == nil {
			t.Fatal("expected OpenExisting to fail on injected identity error")
		}
		probeManualLock("after_open_existing_failure_unreadable_proc_locks")

		// 4. Valid OpenExisting while /proc/locks unreadable must reuse the parked pin
		// without closing rawFDFile or dropping the manual POSIX lock.
		liveBook, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting while /proc/locks unreadable: %v", err)
		}
		if _, err := liveBook.View(0); err != nil {
			liveBook.Close()
			t.Fatalf("liveBook.View: %v", err)
		}
		probeManualLock("after_valid_open_existing_unreadable_proc_locks")

		// 5. Restore /proc/locks, release Book and manual POSIX lock, and verify clean drain.
		readProcLocks = origReadProcLocks
		liveBook.Close()
		if err := lockFile.Close(); err != nil {
			t.Fatalf("lockFile.Close: %v", err)
		}
		finalBook, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("final OpenExisting after restoring /proc/locks: %v", err)
		}
		finalBook.Close()
		assertCleanBookFDState(t, "after_unreadable_proc_locks_recovered")
		if _, err := unix.FcntlInt(uintptr(rawFDNum), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
			t.Fatalf("expected parked rawFDFile %d to be closed (EBADF) after recovery, got err=%v", rawFDNum, err)
		}
	case "book_open_verify_and_write":
		wantSeq, err := strconv.Atoi(os.Getenv("DF_BOOK_DURABILITY_EXPECT"))
		if err != nil {
			t.Fatalf("parse DF_BOOK_DURABILITY_EXPECT: %v", err)
		}
		ts, err := strconv.ParseInt(os.Getenv("DF_BOOK_DURABILITY_TS"), 10, 64)
		if err != nil {
			t.Fatalf("parse DF_BOOK_DURABILITY_TS: %v", err)
		}
		projID := os.Getenv("DF_BOOK_DURABILITY_PROJECT")
		b, err := Open(path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer b.Close()
		s, err := b.View(0)
		if err != nil {
			t.Fatalf("View: %v", err)
		}
		if s.Seq != wantSeq {
			t.Fatalf("external book.Open saw seq=%d, want %d (projects=%+v)", s.Seq, wantSeq, s.Projects)
		}
		if err := b.Change(ts, "cross-proc", func(x *Tx) error {
			x.Put(Project{ID: projID, Name: projID, Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			t.Fatalf("Change(%s): %v", projID, err)
		}
	case "probe_lock_range", "try_lock_range":
		start, err := strconv.ParseInt(os.Getenv("DF_BOOK_DURABILITY_LOCK_START"), 10, 64)
		if err != nil {
			t.Fatalf("parse DF_BOOK_DURABILITY_LOCK_START: %v", err)
		}
		length, err := strconv.ParseInt(os.Getenv("DF_BOOK_DURABILITY_LOCK_LEN"), 10, 64)
		if err != nil {
			t.Fatalf("parse DF_BOOK_DURABILITY_LOCK_LEN: %v", err)
		}
		probeFile, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open probeFile: %v", err)
		}
		fl := unix.Flock_t{
			Type:   unix.F_WRLCK,
			Whence: 0,
			Start:  start,
			Len:    length,
		}
		if mode == "try_lock_range" {
			defer probeFile.Close()
			err := unix.FcntlFlock(probeFile.Fd(), unix.F_SETLK, &fl)
			if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EACCES) {
				t.Fatalf("expected conflicting write lock to be denied, got %v", err)
			}
			return
		}
		if err := unix.FcntlFlock(probeFile.Fd(), unix.F_GETLK, &fl); err != nil {
			_ = probeFile.Close()
			t.Fatalf("F_GETLK: %v", err)
		}
		_ = probeFile.Close()
		if fl.Type == unix.F_UNLCK {
			t.Fatalf("parent process lost POSIX lock on [%#x,+%d] (F_GETLK returned F_UNLCK)", start, length)
		}
	case "posix_mode_durability_suite":
		if sqlite.OFDLockingEnabled() {
			t.Fatal("expected OFD locking to be disabled under MODERNC_SQLITE_OFD_LOCK=0")
		}
		runChild := func(subMode string, expect int, ts int64, projID string) {
			t.Helper()
			cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
			cmd.Env = append(os.Environ(),
				"DF_BOOK_DURABILITY_HELPER="+subMode,
				"DF_BOOK_DURABILITY_PATH="+path,
				"DF_BOOK_DURABILITY_EXPECT="+strconv.Itoa(expect),
				"DF_BOOK_DURABILITY_TS="+strconv.FormatInt(ts, 10),
				"DF_BOOK_DURABILITY_PROJECT="+projID,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child helper %s failed: %v\n%s", subMode, err, string(out))
			}
		}

		a, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting(a): %v", err)
		}
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev1: %v", err)
		}

		b, err := OpenExisting(path)
		if err != nil {
			a.Close()
			t.Fatalf("OpenExisting(b): %v", err)
		}
		if st, err := b.View(0); err != nil || st.Seq != 1 {
			b.Close()
			a.Close()
			t.Fatalf("b.View: seq=%d err=%v", st.Seq, err)
		}
		b.Close()

		b2, err := Open(path)
		if err != nil {
			a.Close()
			t.Fatalf("Open(b2): %v", err)
		}
		if st, err := b2.View(0); err != nil || st.Seq != 1 {
			b2.Close()
			a.Close()
			t.Fatalf("b2.View: seq=%d err=%v", st.Seq, err)
		}
		b2.Close()

		b3, err := OpenExisting(path)
		if err != nil {
			a.Close()
			t.Fatalf("OpenExisting(b3): %v", err)
		}
		b3.db.SetConnMaxLifetime(time.Nanosecond)
		time.Sleep(2 * time.Millisecond)
		if st, err := b3.View(0); err != nil || st.Seq != 1 {
			b3.Close()
			a.Close()
			t.Fatalf("b3.View after reconnect: seq=%d err=%v", st.Seq, err)
		}
		b3.Close()

		origProbe := inspectSQLiteConnMainFD
		inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
			return -1, false, errors.New("injected probe failure")
		}
		bad, badErr := OpenExisting(path)
		inspectSQLiteConnMainFD = origProbe
		if badErr == nil {
			bad.Close()
			a.Close()
			t.Fatal("expected injected OpenExisting failure")
		}

		runChild("sqlite_read_close", 1, 0, "")
		if _, err := os.Stat(path + "-wal"); err != nil {
			a.Close()
			t.Fatalf("external reader unlinked live -wal under POSIX locking mode: %v", err)
		}

		if err := a.Change(2000, "ev2", func(x *Tx) error {
			x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev2: %v", err)
		}

		runChild("book_open_verify_and_write", 2, 3000, "p3")
		a.Close()

		bookFDState.mu.Lock()
		remainingDeferred := len(bookFDState.deferred)
		remainingActive := len(bookFDState.active)
		bookFDState.mu.Unlock()
		if remainingDeferred != 0 || remainingActive != 0 {
			t.Fatalf("expected all deferred book FDs drained after last Close, got deferred=%d active=%d", remainingDeferred, remainingActive)
		}

		verifyBook, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("final OpenExisting: %v", err)
		}
		defer verifyBook.Close()
		st, err := verifyBook.View(0)
		if err != nil {
			t.Fatalf("final View: %v", err)
		}
		if st.Seq != 3 {
			t.Fatalf("final seq = %d, want 3 (projects=%+v)", st.Seq, st.Projects)
		}
		for _, id := range []string{"p1", "p2", "p3"} {
			if st.Projects[id].ID != id {
				t.Fatalf("missing persisted project %q in POSIX-mode final state: %+v", id, st.Projects)
			}
		}
	case "posix_last_close_concurrent_reopen_suite":
		if sqlite.OFDLockingEnabled() {
			t.Fatal("expected OFD locking to be disabled under MODERNC_SQLITE_OFD_LOCK=0")
		}
		runChild := func(subMode string, expect int, ts int64, projID string) {
			t.Helper()
			cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
			cmd.Env = append(os.Environ(),
				"DF_BOOK_DURABILITY_HELPER="+subMode,
				"DF_BOOK_DURABILITY_PATH="+path,
				"DF_BOOK_DURABILITY_EXPECT="+strconv.Itoa(expect),
				"DF_BOOK_DURABILITY_TS="+strconv.FormatInt(ts, 10),
				"DF_BOOK_DURABILITY_PROJECT="+projID,
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child helper %s failed: %v\n%s", subMode, err, string(out))
			}
		}
		runExternalReadClose := func(expect int) {
			t.Helper()
			runChild("sqlite_read_close", expect, 0, "")
			if pyPath, err := exec.LookPath("python3"); err == nil {
				pyCmd := exec.Command(pyPath, "-c",
					`import sqlite3, sys
c = sqlite3.connect(sys.argv[1])
n = c.execute("SELECT count(*) FROM book_events").fetchone()[0]
c.close()
assert n == int(sys.argv[2]), f"count={n} want={sys.argv[2]}"`,
					path, strconv.Itoa(expect),
				)
				if out, err := pyCmd.CombinedOutput(); err != nil {
					t.Fatalf("python3 sqlite3 read/close failed: %v\n%s", err, string(out))
				}
			}
		}
		countOpenFDs := func() int {
			entries, err := os.ReadDir("/proc/self/fd")
			if err != nil {
				return -1
			}
			return len(entries)
		}

		// 1. Keep A=Open alive across 256 concurrent+sequential OpenExisting/Close
		// cycles and verify deferred FDs stay bounded at 1 (no unbounded FD growth).
		a, err := Open(path)
		if err != nil {
			t.Fatalf("Open(a): %v", err)
		}
		fid := a.fileID

		// Warm up once to establish the single reusable pin, then record baseline open FDs.
		warm, err := OpenExisting(path)
		if err != nil {
			a.Close()
			t.Fatalf("warmup OpenExisting: %v", err)
		}
		warm.Close()
		baselineFDs := countOpenFDs()

		// Concurrent burst of 16 goroutines x 12 cycles (192 cycles).
		var burstWG sync.WaitGroup
		burstErrs := make(chan error, 16)
		for range 16 {
			burstWG.Add(1)
			go func() {
				defer burstWG.Done()
				for range 12 {
					b, err := OpenExisting(path)
					if err != nil {
						burstErrs <- err
						return
					}
					b.Close()
				}
			}()
		}
		burstWG.Wait()
		close(burstErrs)
		for err := range burstErrs {
			a.Close()
			t.Fatalf("concurrent OpenExisting burst: %v", err)
		}

		// Additional 64 sequential cycles (256 total across A's lifetime).
		for i := range 64 {
			b, err := OpenExisting(path)
			if err != nil {
				a.Close()
				t.Fatalf("OpenExisting cycle %d: %v", i, err)
			}
			b.Close()
		}

		bookFDState.mu.Lock()
		deferredAfterBurst := len(bookFDState.deferred[fid])
		pinsAfterBurst := len(bookFDState.pins)
		activeAfterBurst := bookFDState.active[fid]
		bookFDState.mu.Unlock()
		if deferredAfterBurst != 1 || pinsAfterBurst != 1 || activeAfterBurst != 1 {
			a.Close()
			t.Fatalf("expected bounded 1 deferred pin after 256 cycles, got deferred=%d pins=%d active=%d", deferredAfterBurst, pinsAfterBurst, activeAfterBurst)
		}
		if afterFDs := countOpenFDs(); baselineFDs > 0 && afterFDs > baselineFDs+16 {
			a.Close()
			t.Fatalf("unbounded FD growth across 256 OpenExisting/Close cycles: baseline=%d after=%d", baselineFDs, afterFDs)
		}

		// 2. Deterministic last-close vs concurrent reopen serialization:
		// verify releaseBookFDRef (for B=Open and B=OpenExisting) and
		// retirePinnedBookFile both serialize actual closes with same-inode
		// acquisition and never lose POSIX locks or WAL durability.
		nextSeq := 0
		nextTS := int64(1000)
		runSerializedCloseReopen := func(label, reopenKind string, triggerClose func()) {
			t.Helper()
			aboutToClose := make(chan struct{})
			allowClose := make(chan struct{})
			var hookOnce sync.Once
			beforeCloseDeferredBookFD = func(id fileIdentity) {
				if id != fid {
					return
				}
				hookOnce.Do(func() {
					close(aboutToClose)
					<-allowClose
				})
			}

			closeDone := make(chan struct{})
			go func() {
				defer close(closeDone)
				triggerClose()
			}()

			select {
			case <-aboutToClose:
			case <-time.After(5 * time.Second):
				beforeCloseDeferredBookFD = nil
				close(allowClose)
				<-closeDone
				t.Fatalf("%s: timed out waiting for deferred FD close hook", label)
			}

			var (
				b    *Book
				bErr error
			)
			bDone := make(chan struct{})
			go func() {
				defer close(bDone)
				if reopenKind == "Open" {
					b, bErr = Open(path)
				} else {
					b, bErr = OpenExisting(path)
				}
			}()

			select {
			case <-bDone:
				close(allowClose)
				<-closeDone
				beforeCloseDeferredBookFD = nil
				if b != nil {
					b.Close()
				}
				t.Fatalf("%s: %s bypassed deferred-FD close serialization while close was in progress", label, reopenKind)
			case <-time.After(30 * time.Millisecond):
			}

			close(allowClose)
			<-closeDone
			<-bDone
			beforeCloseDeferredBookFD = nil
			if bErr != nil {
				t.Fatalf("%s: %s failed after serialized close: %v", label, reopenKind, bErr)
			}

			nextSeq++
			ev1ID := fmt.Sprintf("%s_ev1_%d", label, nextSeq)
			nextTS += 1000
			if err := b.Change(nextTS, "ev1", func(x *Tx) error {
				x.Put(Project{ID: ev1ID, Name: ev1ID, Rank: 1, Slots: 1})
				return nil
			}); err != nil {
				b.Close()
				t.Fatalf("%s Change ev1: %v", label, err)
			}
			if _, err := os.Stat(path + "-wal"); err != nil {
				b.Close()
				t.Fatalf("%s expected live -wal after ev1: %v", label, err)
			}

			runExternalReadClose(nextSeq)
			if _, err := os.Stat(path + "-wal"); err != nil {
				b.Close()
				t.Fatalf("%s external reader unlinked live -wal after concurrent reopen: %v", label, err)
			}

			nextSeq++
			ev2ID := fmt.Sprintf("%s_ev2_%d", label, nextSeq)
			nextTS += 1000
			if err := b.Change(nextTS, "ev2", func(x *Tx) error {
				x.Put(Project{ID: ev2ID, Name: ev2ID, Rank: 1, Slots: 1})
				return nil
			}); err != nil {
				b.Close()
				t.Fatalf("%s Change ev2: %v", label, err)
			}

			// Fresh external reader must observe event 2 (and commit event 3).
			runExternalReadClose(nextSeq)
			nextSeq++
			ev3ID := fmt.Sprintf("%s_ev3_%d", label, nextSeq)
			nextTS += 1000
			runChild("book_open_verify_and_write", nextSeq-1, nextTS, ev3ID)
			b.Close()

			bookFDState.mu.Lock()
			remDef := len(bookFDState.deferred)
			remPins := len(bookFDState.pins)
			remAct := len(bookFDState.active)
			bookFDState.mu.Unlock()
			if remDef != 0 || remPins != 0 || remAct != 0 {
				t.Fatalf("%s expected clean drain after B.Close, got deferred=%d pins=%d active=%d", label, remDef, remPins, remAct)
			}
		}

		// 2a. releaseBookFDRef vs B=Open (consumes A directly after the 256 cycles).
		runSerializedCloseReopen("release_vs_Open", "Open", a.Close)

		// 2b. releaseBookFDRef vs B=OpenExisting.
		holder2, err := Open(path)
		if err != nil {
			t.Fatalf("setup holder2: %v", err)
		}
		tmp2, err := OpenExisting(path)
		if err != nil {
			holder2.Close()
			t.Fatalf("setup tmp2: %v", err)
		}
		tmp2.Close()
		runSerializedCloseReopen("release_vs_OpenExisting", "OpenExisting", holder2.Close)

		// 2c. retirePinnedBookFile direct close vs B=Open.
		rawF, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open rawF for retirePinnedBookFile test: %v", err)
		}
		runSerializedCloseReopen("retire_vs_Open", "Open", func() {
			retirePinnedBookFile(rawF, fid)
		})

		// 3. Unhooked concurrent last-close / reopen race stress across 4 rounds
		// alternating Open and OpenExisting.
		for round := range 4 {
			holder, err := Open(path)
			if err != nil {
				t.Fatalf("race round %d Open(holder): %v", round, err)
			}
			tmp, err := OpenExisting(path)
			if err != nil {
				holder.Close()
				t.Fatalf("race round %d OpenExisting(tmp): %v", round, err)
			}
			tmp.Close()

			start := make(chan struct{})
			var wg sync.WaitGroup
			var b *Book
			var bErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				holder.Close()
			}()
			go func() {
				defer wg.Done()
				<-start
				if round%2 == 0 {
					b, bErr = Open(path)
				} else {
					b, bErr = OpenExisting(path)
				}
			}()
			close(start)
			wg.Wait()
			if bErr != nil {
				t.Fatalf("race round %d reopen failed: %v", round, bErr)
			}

			nextSeq++
			ev1ID := fmt.Sprintf("race_%d_a", round)
			nextTS += 1000
			if err := b.Change(nextTS, "race-a", func(x *Tx) error {
				x.Put(Project{ID: ev1ID, Name: ev1ID, Rank: 1, Slots: 1})
				return nil
			}); err != nil {
				b.Close()
				t.Fatalf("race round %d Change a: %v", round, err)
			}
			runExternalReadClose(nextSeq)
			if _, err := os.Stat(path + "-wal"); err != nil {
				b.Close()
				t.Fatalf("race round %d external reader unlinked live -wal: %v", round, err)
			}
			nextSeq++
			ev2ID := fmt.Sprintf("race_%d_b", round)
			nextTS += 1000
			if err := b.Change(nextTS, "race-b", func(x *Tx) error {
				x.Put(Project{ID: ev2ID, Name: ev2ID, Rank: 1, Slots: 1})
				return nil
			}); err != nil {
				b.Close()
				t.Fatalf("race round %d Change b: %v", round, err)
			}
			runExternalReadClose(nextSeq)
			b.Close()

			bookFDState.mu.Lock()
			remDef := len(bookFDState.deferred)
			remPins := len(bookFDState.pins)
			remAct := len(bookFDState.active)
			bookFDState.mu.Unlock()
			if remDef != 0 || remPins != 0 || remAct != 0 {
				t.Fatalf("race round %d expected clean drain, got deferred=%d pins=%d active=%d", round, remDef, remPins, remAct)
			}
		}

		verifyBook, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("final OpenExisting: %v", err)
		}
		defer verifyBook.Close()
		st, err := verifyBook.View(0)
		if err != nil {
			t.Fatalf("final View: %v", err)
		}
		if st.Seq != nextSeq {
			t.Fatalf("final seq = %d, want %d", st.Seq, nextSeq)
		}
	case "hard_link_alias_open_existing_fails_closed":
		b, err := OpenExisting(path)
		if err == nil {
			_ = b.Change(2000, "divergent", func(x *Tx) error {
				x.Put(Project{ID: "divergent", Name: "divergent", Rank: 1, Slots: 1})
				return nil
			})
			b.Close()
			t.Fatalf("OpenExisting unexpectedly succeeded on hard-linked alias %s", path)
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", filepath.Dir(path), err)
		}
		got := make([]string, 0, len(entries))
		for _, e := range entries {
			got = append(got, e.Name())
		}
		if !reflect.DeepEqual(got, []string{filepath.Base(path)}) {
			t.Fatalf("alias dir entries = %v, want [%s]", got, filepath.Base(path))
		}
	case "hard_link_alias_cross_process_suite":
		wantOFD := os.Getenv("DF_BOOK_DURABILITY_EXPECT_OFD") == "1"
		if sqlite.OFDLockingEnabled() != wantOFD {
			t.Fatalf("OFDLockingEnabled() = %v, want %v", sqlite.OFDLockingEnabled(), wantOFD)
		}
		runChild := func(subMode, targetPath string, expect int) {
			t.Helper()
			cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
			cmd.Env = append(os.Environ(),
				"DF_BOOK_DURABILITY_HELPER="+subMode,
				"DF_BOOK_DURABILITY_PATH="+targetPath,
				"DF_BOOK_DURABILITY_EXPECT="+strconv.Itoa(expect),
			)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child helper %s failed: %v\n%s", subMode, err, string(out))
			}
		}

		// Initialize and close Book in primary/book.db.
		initBook, err := Open(path)
		if err != nil {
			t.Fatalf("Open(init): %v", err)
		}
		initBook.Close()

		// Process A opens primary/book.db via OpenExisting, commits event 1, and stays open.
		a, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting(primary): %v", err)
		}
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev1: %v", err)
		}
		if _, err := os.Stat(path + "-wal"); err != nil {
			a.Close()
			t.Fatalf("expected live primary -wal after ev1: %v", err)
		}

		// Open a second handle while Nlink == 1 so we can also verify reconnect fails closed
		// once the hard link appears.
		reconn, err := OpenExisting(path)
		if err != nil {
			a.Close()
			t.Fatalf("OpenExisting(reconn): %v", err)
		}

		// Hard-link primary/book.db into another 0700 directory as alternate/book.db.
		altDir := filepath.Join(filepath.Dir(filepath.Dir(path)), "alternate")
		if err := os.Mkdir(altDir, 0700); err != nil {
			reconn.Close()
			a.Close()
			t.Fatalf("Mkdir(%s): %v", altDir, err)
		}
		altPath := filepath.Join(altDir, "book.db")
		if err := os.Link(path, altPath); err != nil {
			reconn.Close()
			a.Close()
			t.Fatalf("Link(%s -> %s): %v", path, altPath, err)
		}

		// Process B attempts OpenExisting on alternate/book.db: must fail closed and
		// never accept a divergent seq=1 write or create sidecars in alternate/.
		runChild("hard_link_alias_open_existing_fails_closed", altPath, 0)

		// In-process OpenExisting on either alias or primary and forced reconnect must also
		// fail closed without dropping Process A's SQLite lock or unlinking primary -wal.
		if badAlt, err := OpenExisting(altPath); err == nil {
			badAlt.Close()
			reconn.Close()
			a.Close()
			t.Fatal("in-process OpenExisting unexpectedly succeeded on hard-linked alias")
		}
		if badPrimary, err := OpenExisting(path); err == nil {
			badPrimary.Close()
			reconn.Close()
			a.Close()
			t.Fatal("in-process OpenExisting unexpectedly succeeded on multiply-linked primary")
		}
		reconn.db.SetConnMaxLifetime(time.Nanosecond)
		time.Sleep(2 * time.Millisecond)
		if _, err := reconn.View(0); err == nil {
			reconn.Close()
			a.Close()
			t.Fatal("reconnect View unexpectedly succeeded while primary was multiply linked")
		}
		reconn.Close()

		// External reader on primary must observe Process A's lock intact and event 1 live.
		runChild("sqlite_read_close", path, 1)
		if _, err := os.Stat(path + "-wal"); err != nil {
			a.Close()
			t.Fatalf("primary -wal lost after rejected hard-link opens: %v", err)
		}

		// Even a live pooled connection must refuse the multiply-linked file.
		if err := a.Change(2000, "ev2", func(*Tx) error {
			t.Fatal("writer admitted alias")
			return nil
		}); !errors.Is(err, ErrDenied) {
			a.Close()
			t.Fatalf("expected hard-link rejection on live writer: %v", err)
		}
		if err := os.Remove(altPath); err != nil {
			a.Close()
			t.Fatalf("Remove(%s): %v", altPath, err)
		}
		// Process A can commit event 2 once the alias is gone.
		if err := a.Change(2000, "ev2", func(x *Tx) error {
			x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev2: %v", err)
		}
		a.Close()

		// A cold open must also reject an alias, without relying on any live pins.
		if err := os.Link(path, altPath); err != nil {
			t.Fatal(err)
		}
		if stillBad, err := OpenExisting(path); err == nil {
			stillBad.Close()
			t.Fatal("OpenExisting(primary) unexpectedly succeeded while alias still existed")
		}

		// After removing the alias, reopening primary succeeds with the exact intact event chain.
		if err := os.Remove(altPath); err != nil {
			t.Fatalf("Remove(%s): %v", altPath, err)
		}
		verifyBook, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("final OpenExisting(primary): %v", err)
		}
		st, err := verifyBook.View(0)
		verifyBook.Close()
		if err != nil {
			t.Fatalf("final View: %v", err)
		}
		if st.Seq != 2 || st.Projects["p1"].ID != "p1" || st.Projects["p2"].ID != "p2" || st.Projects["divergent"].ID != "" {
			t.Fatalf("unexpected final state after hard-link alias rejection: seq=%d projects=%+v", st.Seq, st.Projects)
		}

		bookFDState.mu.Lock()
		remDef := len(bookFDState.deferred)
		remPins := len(bookFDState.pins)
		remAct := len(bookFDState.active)
		bookFDState.mu.Unlock()
		if remDef != 0 || remPins != 0 || remAct != 0 {
			t.Fatalf("expected clean bookFDState drain, got deferred=%d pins=%d active=%d", remDef, remPins, remAct)
		}
	default:
		t.Fatalf("unknown DF_BOOK_DURABILITY_HELPER=%q", mode)
	}
}

func TestOpenExistingCrossProcessDurability(t *testing.T) {
	runHelper := func(t *testing.T, mode, path string, expect int, ts int64, projID string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"DF_BOOK_DURABILITY_HELPER="+mode,
			"DF_BOOK_DURABILITY_PATH="+path,
			"DF_BOOK_DURABILITY_EXPECT="+strconv.Itoa(expect),
			"DF_BOOK_DURABILITY_TS="+strconv.FormatInt(ts, 10),
			"DF_BOOK_DURABILITY_PROJECT="+projID,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("helper %s failed: %v\n%s", mode, err, string(out))
		}
	}

	newEmptyInitializedBook := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "df-live", "book.db")
		b, err := Open(path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		b.Close()
		return path
	}

	assertThreeEventsSurvive := func(t *testing.T, path string) {
		t.Helper()
		verifyBook, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("final OpenExisting: %v", err)
		}
		defer verifyBook.Close()
		st, err := verifyBook.View(0)
		if err != nil {
			t.Fatalf("final View: %v", err)
		}
		if st.Seq != 3 {
			t.Fatalf("final seq = %d, want 3 (projects=%+v)", st.Seq, st.Projects)
		}
		for _, id := range []string{"p1", "p2", "p3"} {
			if st.Projects[id].ID != id {
				t.Fatalf("missing persisted project %q in final state: %+v", id, st.Projects)
			}
		}
	}

	runExternalReadClose := func(t *testing.T, path string, expect int) {
		t.Helper()
		runHelper(t, "sqlite_read_close", path, expect, 0, "")
		if pyPath, err := exec.LookPath("python3"); err == nil {
			pyCmd := exec.Command(pyPath, "-c",
				`import sqlite3, sys
c = sqlite3.connect(sys.argv[1])
n = c.execute("SELECT count(*) FROM book_events").fetchone()[0]
c.close()
assert n == int(sys.argv[2]), f"count={n} want={sys.argv[2]}"`,
				path, strconv.Itoa(expect),
			)
			if out, err := pyCmd.CombinedOutput(); err != nil {
				t.Fatalf("python3 sqlite3 read/close failed: %v\n%s", err, string(out))
			}
		}
	}

	t.Run("single_open_existing_preserves_wal_across_external_reader_and_writer", func(t *testing.T) {
		t.Parallel()
		path := newEmptyInitializedBook(t)

		a, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting: %v", err)
		}
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev1: %v", err)
		}
		if _, err := os.Stat(path + "-wal"); err != nil {
			a.Close()
			t.Fatalf("expected -wal after ev1: %v", err)
		}

		// External process reads and closes; must NOT unlink live -wal while A is open.
		runExternalReadClose(t, path, 1)
		if _, err := os.Stat(path + "-wal"); err != nil {
			a.Close()
			t.Fatalf("external reader unlinked live -wal while OpenExisting handle was open: %v", err)
		}

		if err := a.Change(2000, "ev2", func(x *Tx) error {
			x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev2: %v", err)
		}

		// External Go book.Open must observe both events 1 and 2 and commit event 3.
		runHelper(t, "book_open_verify_and_write", path, 2, 3000, "p3")
		a.Close()

		assertThreeEventsSurvive(t, path)
	})

	t.Run("additional_in_process_handles_and_failed_open_preserve_locks", func(t *testing.T) {
		path := newEmptyInitializedBook(t)

		a, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting(a): %v", err)
		}
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev1: %v", err)
		}

		// Open and close another OpenExisting handle, a book.Open handle, and a
		// failing OpenExisting handle in the same process while A holds locks.
		b, err := OpenExisting(path)
		if err != nil {
			a.Close()
			t.Fatalf("OpenExisting(b): %v", err)
		}
		if st, err := b.View(0); err != nil || st.Seq != 1 {
			b.Close()
			a.Close()
			t.Fatalf("b.View: seq=%d err=%v", st.Seq, err)
		}
		b.Close()

		b2, err := Open(path)
		if err != nil {
			a.Close()
			t.Fatalf("Open(b2): %v", err)
		}
		if st, err := b2.View(0); err != nil || st.Seq != 1 {
			b2.Close()
			a.Close()
			t.Fatalf("b2.View: seq=%d err=%v", st.Seq, err)
		}
		b2.Close()

		origProbe := inspectSQLiteConnMainFD
		inspectSQLiteConnMainFD = func(driver.Conn) (int, bool, error) {
			return -1, false, errors.New("injected probe failure")
		}
		bad, badErr := OpenExisting(path)
		inspectSQLiteConnMainFD = origProbe
		if badErr == nil {
			bad.Close()
			a.Close()
			t.Fatal("expected injected OpenExisting failure")
		}

		runExternalReadClose(t, path, 1)
		if _, err := os.Stat(path + "-wal"); err != nil {
			a.Close()
			t.Fatalf("external reader unlinked live -wal after in-process opens/closes: %v", err)
		}

		if err := a.Change(2000, "ev2", func(x *Tx) error {
			x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev2: %v", err)
		}

		runHelper(t, "book_open_verify_and_write", path, 2, 3000, "p3")
		a.Close()

		assertThreeEventsSurvive(t, path)
	})

	t.Run("reconnect_on_open_existing_preserves_locks", func(t *testing.T) {
		t.Parallel()
		path := newEmptyInitializedBook(t)

		a, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting(a): %v", err)
		}
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev1: %v", err)
		}

		b, err := OpenExisting(path)
		if err != nil {
			a.Close()
			t.Fatalf("OpenExisting(b): %v", err)
		}
		b.db.SetConnMaxLifetime(time.Nanosecond)
		time.Sleep(2 * time.Millisecond)
		if st, err := b.View(0); err != nil || st.Seq != 1 {
			b.Close()
			a.Close()
			t.Fatalf("b.View after forced reconnect: seq=%d err=%v", st.Seq, err)
		}
		if closed := b.db.Stats().MaxLifetimeClosed; closed < 1 {
			b.Close()
			a.Close()
			t.Fatalf("expected forced reconnect on b, got MaxLifetimeClosed=%d", closed)
		}
		b.Close()

		runExternalReadClose(t, path, 1)
		if _, err := os.Stat(path + "-wal"); err != nil {
			a.Close()
			t.Fatalf("external reader unlinked live -wal after reconnect: %v", err)
		}

		if err := a.Change(2000, "ev2", func(x *Tx) error {
			x.Put(Project{ID: "p2", Name: "p2", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			a.Close()
			t.Fatalf("Change ev2: %v", err)
		}

		runHelper(t, "book_open_verify_and_write", path, 2, 3000, "p3")
		a.Close()

		assertThreeEventsSurvive(t, path)
	})

	// Only parallelize suites with isolated helper processes and private paths.
	// Keep tests that modify this process's FD hooks or locks serial.
	t.Run("posix_lock_mode_preserves_locks_and_drains_deferred_fds", func(t *testing.T) {
		t.Parallel()
		path := newEmptyInitializedBook(t)
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
		env := make([]string, 0, len(os.Environ())+3)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "MODERNC_SQLITE_OFD_LOCK=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env,
			"MODERNC_SQLITE_OFD_LOCK=0",
			"DF_BOOK_DURABILITY_HELPER=posix_mode_durability_suite",
			"DF_BOOK_DURABILITY_PATH="+path,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("posix_mode_durability_suite failed: %v\n%s", err, string(out))
		}
	})

	t.Run("posix_last_close_concurrent_reopen_and_bounded_fds", func(t *testing.T) {
		t.Parallel()
		path := newEmptyInitializedBook(t)
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
		env := make([]string, 0, len(os.Environ())+3)
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "MODERNC_SQLITE_OFD_LOCK=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env,
			"MODERNC_SQLITE_OFD_LOCK=0",
			"DF_BOOK_DURABILITY_HELPER=posix_last_close_concurrent_reopen_suite",
			"DF_BOOK_DURABILITY_PATH="+path,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("posix_last_close_concurrent_reopen_suite failed: %v\n%s", err, string(out))
		}
	})

	t.Run("ofd_mode_closes_pinned_fds_immediately_without_deferral", func(t *testing.T) {
		if !sqlite.OFDLockingEnabled() {
			t.Skip("OFD locking not enabled on this platform/environment")
		}
		path := newEmptyInitializedBook(t)

		a, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting(a): %v", err)
		}
		defer a.Close()
		if err := a.Change(1000, "ev1", func(x *Tx) error {
			x.Put(Project{ID: "p1", Name: "p1", Rank: 1, Slots: 1})
			return nil
		}); err != nil {
			t.Fatalf("Change ev1: %v", err)
		}

		for range 5 {
			b, err := OpenExisting(path)
			if err != nil {
				t.Fatalf("OpenExisting(b): %v", err)
			}
			if st, err := b.View(0); err != nil || st.Seq != 1 {
				b.Close()
				t.Fatalf("b.View: seq=%d err=%v", st.Seq, err)
			}
			b.Close()
		}

		bookFDState.mu.Lock()
		deferredCount := len(bookFDState.deferred[a.fileID])
		bookFDState.mu.Unlock()
		if deferredCount != 0 {
			t.Fatalf("expected 0 deferred pinned FDs under OFD locking while handle is active, got %d", deferredCount)
		}

		runExternalReadClose(t, path, 1)
		if _, err := os.Stat(path + "-wal"); err != nil {
			t.Fatalf("external reader unlinked live -wal under OFD locking: %v", err)
		}
	})

	t.Run("manual_posix_lock_in_same_process_preserved", func(t *testing.T) {
		if _, err := os.ReadFile("/proc/locks"); err != nil {
			t.Skipf("/proc/locks unavailable: %v", err)
		}
		path := newEmptyInitializedBook(t)

		lockFile, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open lockFile: %v", err)
		}
		const lockStart = 0x50000000
		const lockLen = 1
		fl := unix.Flock_t{
			Type:   unix.F_WRLCK,
			Whence: 0,
			Start:  lockStart,
			Len:    lockLen,
		}
		if err := unix.FcntlFlock(lockFile.Fd(), unix.F_SETLK, &fl); err != nil {
			_ = lockFile.Close()
			t.Fatalf("F_SETLK manual POSIX lock: %v", err)
		}

		b, err := OpenExisting(path)
		if err != nil {
			_ = lockFile.Close()
			t.Fatalf("OpenExisting while manual POSIX lock held: %v", err)
		}
		if _, err := b.View(0); err != nil {
			b.Close()
			_ = lockFile.Close()
			t.Fatalf("b.View: %v", err)
		}

		// Repeated OpenExisting/Close while the manual POSIX lock is held
		// must reuse a single deferred pin rather than accumulating FDs.
		for range 10 {
			extra, err := OpenExisting(path)
			if err != nil {
				b.Close()
				_ = lockFile.Close()
				t.Fatalf("extra OpenExisting while manual POSIX lock held: %v", err)
			}
			extra.Close()
		}
		bookFDState.mu.Lock()
		deferredWhileLocked := len(bookFDState.deferred[b.fileID])
		bookFDState.mu.Unlock()
		if deferredWhileLocked != 1 {
			b.Close()
			_ = lockFile.Close()
			t.Fatalf("expected 1 bounded deferred pin while manual POSIX lock held, got %d", deferredWhileLocked)
		}

		// Verify from a child process that OpenExisting did not drop the
		// caller's pre-existing POSIX F_SETLK lock on book.db.
		cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
		cmd.Env = append(os.Environ(),
			"DF_BOOK_DURABILITY_HELPER=probe_lock_range",
			"DF_BOOK_DURABILITY_PATH="+path,
			"DF_BOOK_DURABILITY_LOCK_START="+strconv.FormatInt(lockStart, 10),
			"DF_BOOK_DURABILITY_LOCK_LEN="+strconv.FormatInt(lockLen, 10),
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			b.Close()
			_ = lockFile.Close()
			t.Fatalf("manual POSIX lock dropped by OpenExisting: %v\n%s", err, string(out))
		}

		b.Close()
		_ = lockFile.Close()

		// Opening and closing once more after the manual POSIX lock clears
		// must drain any deferred pinned FDs cleanly.
		b2, err := OpenExisting(path)
		if err != nil {
			t.Fatalf("OpenExisting(b2): %v", err)
		}
		fid := b2.fileID
		b2.Close()

		bookFDState.mu.Lock()
		deferredCount := len(bookFDState.deferred[fid])
		bookFDState.mu.Unlock()
		if deferredCount != 0 {
			t.Fatalf("expected deferred pinned FDs to drain after manual POSIX lock cleared, got %d", deferredCount)
		}
	})

	// All parent-process hooks and manual locks above have been restored.
	// The queued private Book/child probes can now overlap other isolated tests.
	t.Parallel()
	t.Run("manual_posix_lock_survives_open_existing_identity_failure", func(t *testing.T) {
		t.Parallel()
		if _, err := os.ReadFile("/proc/locks"); err != nil {
			t.Skipf("/proc/locks unavailable: %v", err)
		}
		for _, ofdMode := range []string{"1", "0"} {
			t.Run("ofd_"+ofdMode, func(t *testing.T) {
				if ofdMode == "1" && !sqlite.OFDLockingEnabled() {
					t.Skip("OFD locking not enabled on this platform/environment")
				}
				path := newEmptyInitializedBook(t)
				cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
				env := make([]string, 0, len(os.Environ())+4)
				for _, kv := range os.Environ() {
					if strings.HasPrefix(kv, "MODERNC_SQLITE_OFD_LOCK=") {
						continue
					}
					env = append(env, kv)
				}
				cmd.Env = append(env,
					"MODERNC_SQLITE_OFD_LOCK="+ofdMode,
					"DF_BOOK_DURABILITY_HELPER=manual_posix_lock_identity_failure_suite",
					"DF_BOOK_DURABILITY_PATH="+path,
					"DF_BOOK_DURABILITY_EXPECT_OFD="+ofdMode,
				)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("manual_posix_lock_identity_failure_suite (ofd=%s) failed: %v\n%s", ofdMode, err, string(out))
				}
			})
		}
	})

	t.Run("unreadable_proc_locks_fails_safe_and_preserves_posix_lock", func(t *testing.T) {
		t.Parallel()
		if _, err := os.ReadFile("/proc/locks"); err != nil {
			t.Skipf("/proc/locks unavailable: %v", err)
		}
		for _, ofdMode := range []string{"1", "0"} {
			t.Run("ofd_"+ofdMode, func(t *testing.T) {
				if ofdMode == "1" && !sqlite.OFDLockingEnabled() {
					t.Skip("OFD locking not enabled on this platform/environment")
				}
				path := newEmptyInitializedBook(t)
				cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
				env := make([]string, 0, len(os.Environ())+4)
				for _, kv := range os.Environ() {
					if strings.HasPrefix(kv, "MODERNC_SQLITE_OFD_LOCK=") {
						continue
					}
					env = append(env, kv)
				}
				cmd.Env = append(env,
					"MODERNC_SQLITE_OFD_LOCK="+ofdMode,
					"DF_BOOK_DURABILITY_HELPER=unreadable_proc_locks_fails_safe_suite",
					"DF_BOOK_DURABILITY_PATH="+path,
					"DF_BOOK_DURABILITY_EXPECT_OFD="+ofdMode,
				)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("unreadable_proc_locks_fails_safe_suite (ofd=%s) failed: %v\n%s", ofdMode, err, string(out))
				}
			})
		}
	})

	t.Run("hard_link_alias_cannot_accept_divergent_write_cross_process", func(t *testing.T) {
		t.Parallel()
		for _, ofdMode := range []string{"1", "0"} {
			t.Run("ofd_"+ofdMode, func(t *testing.T) {
				if ofdMode == "1" && !sqlite.OFDLockingEnabled() {
					t.Skip("OFD locking not enabled on this platform/environment")
				}
				primaryPath := filepath.Join(t.TempDir(), "primary", "book.db")
				cmd := exec.Command(os.Args[0], "-test.run=^TestOpenExistingCrossProcessHelper$", "-test.v")
				env := make([]string, 0, len(os.Environ())+4)
				for _, kv := range os.Environ() {
					if strings.HasPrefix(kv, "MODERNC_SQLITE_OFD_LOCK=") {
						continue
					}
					env = append(env, kv)
				}
				cmd.Env = append(env,
					"MODERNC_SQLITE_OFD_LOCK="+ofdMode,
					"DF_BOOK_DURABILITY_HELPER=hard_link_alias_cross_process_suite",
					"DF_BOOK_DURABILITY_PATH="+primaryPath,
					"DF_BOOK_DURABILITY_EXPECT_OFD="+ofdMode,
				)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("hard_link_alias_cross_process_suite (ofd=%s) failed: %v\n%s", ofdMode, err, string(out))
				}
			})
		}
	})
}
