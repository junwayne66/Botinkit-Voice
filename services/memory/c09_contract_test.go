//go:build cgo && vfs_sqlite

package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

type c09Exchange struct {
	Request struct {
		Operation  string
		RequestID  string `json:"request_id"`
		InstanceID string `json:"instance_id"`
		Scope      Scope
		Event      Event
		Query      Query
		Correction Correction
		Deletion   Deletion
	}
	Response struct {
		Operation  string
		RequestID  string `json:"request_id"`
		InstanceID string `json:"instance_id"`
		Status     string
		Handoff    struct {
			EventID string `json:"event_id"`
			Facts   []Fact
		}
		Slice      struct{ Snapshot Snapshot }
		Fact       Fact
		Cleanup    struct{ Watermark int64 }
		Inspection struct{ Facts []Fact }
	}
}

type c09Replay struct {
	Clock     time.Time
	Exchanges map[string]c09Exchange
	Outcomes  map[string]string
}

func c09Load(t *testing.T) c09Replay {
	t.Helper()
	raw, err := os.ReadFile("../../contracts/v1/cases/C09.json")
	must(t, err)
	var cases struct{ Replay c09Replay }
	must(t, json.Unmarshal(raw, &cases))
	for name, x := range cases.Replay.Exchanges {
		if x.Request.RequestID == "" || x.Request.InstanceID == "" ||
			x.Request.Operation != x.Response.Operation || x.Request.RequestID != x.Response.RequestID ||
			x.Request.InstanceID != x.Response.InstanceID {
			t.Fatalf("%s: mismatched exchange", name)
		}
	}
	return cases.Replay
}

func c09Status(t *testing.T, err error, want string) {
	t.Helper()
	statuses := map[error]string{
		nil: "ok", ErrDenied: "denied", ErrConflict: "conflict", ErrStorage: "failed",
		context.Canceled: "canceled", context.DeadlineExceeded: "expired", ErrNoSync: "unsupported",
	}
	if got := statuses[err]; got == "" || got != want {
		t.Fatalf("got %q (%v), want %q", got, err, want)
	}
}

func c09Facts(t *testing.T, got, want []Fact) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i, f := range got {
		if f.ID == "" {
			t.Fatal("missing opaque fact ID")
		}
		f.ID = want[i].ID
		if f != want[i] {
			t.Fatalf("fact = %+v, want %+v", f, want[i])
		}
	}
}

func TestC09ProducerContract(t *testing.T) {
	r := c09Load(t)
	f := setup(t)
	f.now = r.Clock
	ingest, recall := r.Exchanges["ingest"], r.Exchanges["recall"]
	correct, forget := r.Exchanges["correct"], r.Exchanges["forget"]
	inspect, syncCall := r.Exchanges["inspect"], r.Exchanges["sync"]
	withdraw := r.Exchanges["withdraw"]

	facts, err := f.Ingest(ctx, ingest.Request.Scope, ingest.Request.Event)
	c09Status(t, err, ingest.Response.Status)
	c09Facts(t, facts, ingest.Response.Handoff.Facts)
	if facts[0].EventID != ingest.Response.Handoff.EventID {
		t.Fatal("handoff lost event correlation")
	}
	f.restart(t)
	retried, err := f.Ingest(ctx, ingest.Request.Scope, ingest.Request.Event)
	c09Status(t, err, ingest.Response.Status)
	c09Facts(t, retried, facts)
	if retried[0].ID != facts[0].ID || retried[1].ID != facts[1].ID {
		t.Fatal("retry changed fact identities")
	}
	changed := ingest.Request.Event
	changed.Text = "以后报告先列风险"
	got, err := f.Ingest(ctx, ingest.Request.Scope, changed)
	c09Status(t, err, r.Outcomes["changed_input"])
	c09Facts(t, got, nil)

	snap, err := f.Recall(ctx, recall.Request.Scope, recall.Request.Query)
	c09Status(t, err, recall.Response.Status)
	want := recall.Response.Slice.Snapshot
	c09Facts(t, snap.Facts, want.Facts)
	if snap.RequestID != want.RequestID || snap.Watermark != want.Watermark || snap.Clarify != want.Clarify || snap.Facts[0].ID != facts[0].ID {
		t.Fatal("wrong recall correlation, watermark or fact", snap)
	}

	c := correct.Request.Correction
	c.FactID = snap.Facts[0].ID
	for range 2 {
		fact, err := f.Correct(ctx, correct.Request.Scope, c)
		c09Status(t, err, correct.Response.Status)
		c09Facts(t, []Fact{fact}, []Fact{correct.Response.Fact})
		if fact.ID != c.FactID {
			t.Fatal("correction changed fact identity")
		}
	}
	corrected, err := f.Recall(ctx, recall.Request.Scope, recall.Request.Query)
	c09Status(t, err, recall.Response.Status)
	c09Facts(t, corrected.Facts, []Fact{correct.Response.Fact})
	if corrected.Facts[0].ID != c.FactID || corrected.Watermark != snap.Watermark+1 {
		t.Fatal("correction was not published exactly once", corrected)
	}
	d := forget.Request.Deletion
	d.FactID = c.FactID
	for range 2 {
		c09Status(t, f.Forget(ctx, forget.Request.Scope, d), forget.Response.Status)
	}
	snap, err = f.Recall(ctx, recall.Request.Scope, recall.Request.Query)
	must(t, err)
	if !snap.Clarify || len(snap.Facts) != 0 || snap.Watermark != forget.Response.Cleanup.Watermark {
		t.Fatal("forgotten or duplicated mutation", snap)
	}
	replay := ingest.Request.Event
	replay.EventID += "-reissued"
	b, err := f.Ingest(ctx, ingest.Request.Scope, replay)
	must(t, err)
	c09Facts(t, b, inspect.Response.Inspection.Facts)
	f.restart(t)
	got, err = f.Inspect(ctx, inspect.Request.Scope)
	c09Status(t, err, inspect.Response.Status)
	c09Facts(t, got, inspect.Response.Inspection.Facts)

	writes := 0
	write := f.write
	f.write = func(ctx context.Context, fn func(Tx) error) error {
		writes++
		return write(ctx, fn)
	}
	c09Status(t, f.Sync(ctx, syncCall.Request.Scope), syncCall.Response.Status)
	if writes != 0 {
		t.Fatal("unsupported sync performed a local transaction")
	}

	newScope := withdraw.Request.Scope
	newScope.Version++
	c09Status(t, f.Forget(ctx, newScope, withdraw.Request.Deletion), withdraw.Response.Status)
	c09Status(t, f.Forget(ctx, newScope, withdraw.Request.Deletion), withdraw.Response.Status)
	f.restart(t)
	got, err = f.Ingest(ctx, newScope, replay)
	c09Status(t, err, r.Outcomes["denied"])
	c09Facts(t, got, nil)
	got, err = f.Inspect(ctx, newScope)
	must(t, err)
	c09Facts(t, got, nil)
	snap, err = f.Recall(ctx, newScope, recall.Request.Query)
	must(t, err)
	if len(snap.Facts) != 0 || snap.Watermark != withdraw.Response.Cleanup.Watermark {
		t.Fatal("source withdrawal failed or was applied twice", snap)
	}
	_, err = f.Recall(ctx, recall.Request.Scope, recall.Request.Query)
	c09Status(t, err, r.Outcomes["stale"])
}

func TestC09ProducerDenialExpiryAndFailure(t *testing.T) {
	r := c09Load(t)
	f := setup(t)
	f.now = r.Clock
	ingest, recall := r.Exchanges["ingest"], r.Exchanges["recall"]
	s, ev, q := ingest.Request.Scope, ingest.Request.Event, recall.Request.Query
	for _, alter := range []func(*Scope){
		func(s *Scope) { s.Consent = false },
		func(s *Scope) { s.Verified = false },
		func(s *Scope) { s.Sources = []string{"ungranted"} },
	} {
		rejected := s
		alter(&rejected)
		_, err := f.Ingest(ctx, rejected, ev)
		c09Status(t, err, r.Outcomes["denied"])
	}

	checks := 0
	revocable := s
	revocable.Check = func(action string) error {
		if action != "memory.write" {
			t.Fatalf("unexpected action %s", action)
		}
		checks++
		if checks == 2 {
			return ErrDenied
		}
		return nil
	}
	_, err := f.Ingest(ctx, revocable, ev)
	c09Status(t, err, r.Outcomes["denied"])
	if checks != 2 {
		t.Fatalf("expected initial and precommit permission checks, got %d", checks)
	}

	write := f.write
	f.write = func(ctx context.Context, fn func(Tx) error) error {
		return write(ctx, func(tx Tx) error {
			if err := fn(tx); err != nil {
				return err
			}
			return errors.New("synthetic transaction failure")
		})
	}
	_, err = f.Ingest(ctx, s, ev)
	c09Status(t, err, r.Outcomes["unavailable"])
	f.write = write
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = f.Ingest(canceled, s, ev)
	c09Status(t, err, r.Outcomes["canceled"])
	snap, err := f.Recall(ctx, s, q)
	must(t, err)
	if len(snap.Facts) != 0 || snap.Watermark != 0 {
		t.Fatal("denied, failed or canceled write left state", snap)
	}

	_, err = f.Ingest(ctx, s, ev)
	must(t, err)
	withoutConsent := s
	withoutConsent.Consent = false
	snap, err = f.Recall(ctx, withoutConsent, q)
	c09Status(t, err, r.Outcomes["denied"])
	c09Facts(t, snap.Facts, nil)
	wrongEpoch := s
	wrongEpoch.AuthorityEpoch++
	_, err = f.Recall(ctx, wrongEpoch, q)
	c09Status(t, err, r.Outcomes["denied"])
	public := s
	public.Private = false
	_, err = f.Inspect(ctx, public)
	c09Status(t, err, r.Outcomes["denied"])

	f.now = ev.RetainUntil
	f.restart(t)
	snap, err = f.Recall(ctx, s, q)
	must(t, err)
	if !snap.Clarify || len(snap.Facts) != 0 {
		t.Fatal("expired evidence survived restart", snap)
	}
	f.now = s.ExpiresAt
	_, err = f.Recall(ctx, s, q)
	c09Status(t, err, r.Outcomes["denied"])
}
