//go:build cgo

package memoryadapter

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"vfs.local/memory"
	"vfs.local/server/app/access"
	"vfs.local/server/app/session"
	"vfs.local/server/app/store"
)

type fixture struct {
	db      *store.DB
	engine  *memory.Engine
	path    string
	key     []byte
	reg     *access.Registry
	scope   access.Scope
	binding Binding
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{reg: access.NewRegistry(), path: filepath.Join(t.TempDir(), "memory.sqlite"), key: make([]byte, 32)}
	if _, err := rand.Read(f.key); err != nil {
		t.Fatal(err)
	}
	f.open(t, true)
	t.Cleanup(func() { f.db.Close() })
	f.scope = access.Scope{Subject: "owner", Workspace: "test", Device: "device", Purpose: "conversation", Verified: true, Private: true,
		Actions: []string{"memory.write", "memory.read", "memory.manage"}, Sources: []string{"voice-one"}, Version: 1, ExpiresAt: time.Now().Add(time.Hour)}
	f.binding = Binding{OriginalCallKey: "s/c", SourceID: "voice-one", AuthorityEpoch: 1, RetainUntil: time.Now().Add(time.Hour), Consent: true,
		Confirm: func(e session.Event) bool { return e.EventID != "guest" }}
	if err := f.reg.Bind(f.binding.OriginalCallKey, f.scope); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) open(t *testing.T, create bool) {
	t.Helper()
	var err error
	if f.db, err = store.Open(f.path, create); err != nil {
		t.Fatal(err)
	}
	if f.engine, err = memory.New[*store.Tx](f.db, f.key); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) attach(t *testing.T) *Adapter {
	t.Helper()
	a, err := Bind(f.engine, f.reg, f.binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		a.Close()
		deadline, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := a.Wait(deadline); errors.Is(err, context.DeadlineExceeded) {
			t.Error("adapter did not stop")
		}
	})
	return a
}

func final(id, text string) session.Event {
	return session.Event{Kind: "FinalEvent", EventID: id, SessionID: "s", ConversationID: "c", OriginalCallKey: "s/c", ConnectionID: "ws",
		TurnID: "turn-" + id, SegmentID: "seg-" + id, Revision: 2, Final: true, Text: text, Policy: "normal", OccurredAt: time.Now()}
}

func TestAttributedFinalAndDeliveryAreDifferentEvidence(t *testing.T) {
	f := setup(t)
	a := f.attach(t)
	var observed session.Observer = a.Observe
	e := final("first", "以后报告先列结论。任意未提炼的合成尾句")
	observed(e)
	observed(e)
	p := e
	p.Kind = "PlaybackPrefix"
	p.EventID = "play"
	p.Text = "我喜欢苹果"
	p.PlayedMS = 100
	p.PositionMS = 100
	p.Epoch = 1
	p.ResponseID = "response"
	p.ItemID = "item"
	p.Reason = "done"
	p.Method = "loopback"
	p.ClockSegment = "output-1"
	bound := int64(3)
	p.ErrorBoundMS = &bound
	p.Alignment = "word"
	for _, alter := range []func(*session.Event){
		func(e *session.Event) { e.Alignment = "estimated" },
		func(e *session.Event) { e.Method = "dma_lower_bound" },
		func(e *session.Event) { e.Method = "output_latency" },
		func(e *session.Event) { e.Method = "" },
		func(e *session.Event) { e.ClockSegment = "" },
		func(e *session.Event) { e.ErrorBoundMS = nil },
		func(e *session.Event) { e.PlayedMS = 0 },
		func(e *session.Event) { e.Final = false },
		func(e *session.Event) { e.Revision-- },
		func(e *session.Event) { e.TurnID = "elsewhere" },
		func(e *session.Event) { e.Reason = "interrupt" },
	} {
		bad := p
		alter(&bad)
		observed(bad)
	}
	view, err := a.Recent("报告")
	if err != nil || len(view.Recent) != 1 || view.Recent[0].Played != "" || view.Recent[0].User != e.Text {
		t.Fatal(view, err)
	}
	observed(p)
	observed(p)
	view, err = a.Recent("报告")
	if err != nil || len(view.Recent) != 1 || view.Recent[0].Played != p.Text {
		t.Fatal(view, err)
	}
	tail := final("last", "我喜欢薄荷")
	tail.Policy = "listen_only"
	observed(tail)
	observed(session.Event{Kind: "CallEnded", SessionID: "s", ConversationID: "c", OriginalCallKey: "s/c", EndConfirmed: true, Reason: "hangup"})
	observed(final("late", "我喜欢香蕉"))
	out, err := a.Wait(context.Background())
	if err != nil || !out.EndConfirmed || out.Processed != 2 {
		t.Fatal(out, err)
	}
	if _, err = a.Recent("报告"); !errors.Is(err, access.ErrDenied) {
		t.Fatal("kept old window", err)
	}
	if err = f.db.Close(); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(f.path)
	if err != nil || bytes.Contains(body, []byte("任意未提炼的合成尾句")) {
		t.Fatal("raw transcript persisted", err)
	}
	f.open(t, false)
	f.binding.OriginalCallKey = "s2/c"
	if err = f.reg.Bind("s2/c", f.scope); err != nil {
		t.Fatal(err)
	}
	b := f.attach(t)
	snap, err := b.Recall(context.Background(), memory.Query{RequestID: "q", Text: "报告"})
	if err != nil || len(snap.Facts) != 1 || snap.Facts[0].Evidence != "以后报告先列结论" || snap.Facts[0].EventID != e.EventID || snap.Watermark != 2 {
		t.Fatal(snap, err)
	}
	snap, err = b.Recall(context.Background(), memory.Query{Text: "薄荷"})
	if err != nil || len(snap.Facts) != 1 || snap.Facts[0].EventID != tail.EventID {
		t.Fatal("last approved final did not survive hangup", snap, err)
	}
	for _, q := range []string{"苹果", "香蕉"} {
		snap, err = b.Recall(context.Background(), memory.Query{Text: q})
		if err != nil || len(snap.Facts) != 0 {
			t.Fatal("played or late data reached long-term storage", err)
		}
	}
}

func TestConsentCallAndSpeakerGates(t *testing.T) {
	f := setup(t)
	for _, alter := range []func(*Binding){
		func(b *Binding) { b.Consent = false },
		func(b *Binding) { b.Confirm = nil },
		func(b *Binding) { b.SourceID = "other" },
		func(b *Binding) { b.AuthorityEpoch = 0 },
		func(b *Binding) { b.OriginalCallKey = "unverified" },
		func(b *Binding) { b.RetainUntil = time.Now() },
	} {
		b := f.binding
		alter(&b)
		if _, err := Bind(f.engine, f.reg, b); !errors.Is(err, access.ErrDenied) {
			t.Fatal("incomplete grant accepted", err)
		}
	}
	a := f.attach(t)
	e := final("x", "我喜欢苹果")
	for _, alter := range []func(*session.Event){
		func(e *session.Event) { e.EventID = "guest" },
		func(e *session.Event) { e.Kind = "partial" },
		func(e *session.Event) { e.Final = false },
		func(e *session.Event) { e.OriginalCallKey = "other/c" },
	} {
		bad := e
		alter(&bad)
		a.Observe(bad)
	}
	a.Observe(session.Event{Kind: "CallEnded", SessionID: "s", ConversationID: "c", OriginalCallKey: "s/c", Reason: "disconnect"})
	a.Close()
	out, err := a.Wait(context.Background())
	if err != nil || out.Queued != 0 || out.EndConfirmed {
		t.Fatal(out, err)
	}
}

func TestRevocationStopsPendingWrites(t *testing.T) {
	for _, mode := range []string{"memory-only", "identity-replaced"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			a := f.attach(t)
			err := f.db.Write(context.Background(), func(*store.Tx) error {
				a.Observe(final("first", "我喜欢苹果"))
				if mode == "memory-only" {
					if a.Revoke(1) || !a.Revoke(2) {
						t.Fatal("invalid revocation ordering")
					}
					if _, err := f.reg.Resolve("s/c", "memory.write"); err != nil {
						t.Fatal("other grants revoked")
					}
				} else {
					next := f.scope
					next.Subject = "other"
					next.Version++
					if err := f.reg.Bind("s/c", next); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.Recent("苹果"); !errors.Is(err, access.ErrDenied) {
				t.Fatal("stale access", err)
			}
			if _, err := a.Recall(context.Background(), memory.Query{Text: "苹果"}); !errors.Is(err, access.ErrDenied) {
				t.Fatal("stale query", err)
			}
			a.Close()
			if out, _ := a.Wait(context.Background()); out.Processed != 0 {
				t.Fatal(out)
			}
			f.binding.OriginalCallKey = "new/c"
			if err = f.reg.Bind("new/c", f.scope); err != nil {
				t.Fatal(err)
			}
			c := f.attach(t)
			snap, err := c.Recall(context.Background(), memory.Query{Text: "苹果"})
			if err != nil || len(snap.Facts) != 0 {
				t.Fatal(snap, err)
			}
		})
	}
}

func TestBackpressureNeverWaitsForSQLite(t *testing.T) {
	f := setup(t)
	a := f.attach(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := f.db.Write(ctx, func(*store.Tx) error {
		for i := 0; i < 48; i++ {
			a.Observe(final(fmt.Sprint(i), "我喜欢苹果"))
		}
		a.Close()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := a.Wait(ctx)
	if !errors.Is(err, memory.ErrCapacity) || out.Dropped == 0 || out.Queued > 17 || out.Processed != out.Queued || out.Dropped+out.Queued != 48 {
		t.Fatal(out, err)
	}
}
