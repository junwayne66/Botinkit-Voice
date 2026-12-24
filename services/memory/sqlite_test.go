//go:build cgo && vfs_sqlite

// These tests use the real SQLite host through a local Go workspace which
// includes services/memory and services/vfs. No runtime dependency on the host.
package memory

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vfs.local/server/app/store"
)

var ctx = context.Background()

func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

type fixture struct {
	*Engine
	db   *store.DB
	path string
	now  time.Time
	key  []byte
	s    Scope
	ev   Event
}

func setup(t *testing.T) *fixture {
	t.Helper()
	now := time.Now().UTC()
	f := &fixture{path: filepath.Join(t.TempDir(), "memory.db"), key: bytes.Repeat([]byte{1}, 32), now: now}
	f.s = Scope{Subject: "owner-a", Workspace: "workspace-A", Purpose: "voice", Version: 1, AuthorityEpoch: 1, Verified: true, Consent: true, Private: true, ExpiresAt: now.Add(365 * 24 * time.Hour), Sources: []string{"a", "b", "c"}, Actions: []string{"memory.read", "memory.write", "memory.manage"}}
	f.ev = Event{EventID: "ev1", TurnID: "t1", SourceID: "a", Revision: 1, Final: true, Confirmed: true, RetainUntil: now.Add(300 * 24 * time.Hour), Text: "以后我的报告先列结论。无关原文。项目 P 的代号定为小刺猬。"}
	f.open(t, true)
	t.Cleanup(func() { must(t, f.db.Close()) })
	return f
}
func (f *fixture) open(t *testing.T, create bool) {
	t.Helper()
	var err error
	f.db, err = store.Open(f.path, create)
	must(t, err)
	f.Engine, err = New(f.db, f.key)
	must(t, err)
	f.Engine.now = func() time.Time { return f.now }
}
func (f *fixture) restart(t *testing.T) {
	t.Helper()
	must(t, f.db.Close())
	f.open(t, false)
}
func (f *fixture) ingest(t *testing.T) []Fact {
	t.Helper()
	facts, err := f.Ingest(ctx, f.s, f.ev)
	must(t, err)
	return facts
}
func (f *fixture) recall(t *testing.T, q string) Snapshot {
	t.Helper()
	x, err := f.Recall(ctx, f.s, Query{Text: q, RequestID: "q1"})
	must(t, err)
	if x.RequestID != "q1" {
		t.Fatal("lost correlation")
	}
	return x
}

func TestM1DurableAndProtected(t *testing.T) {
	f := setup(t)
	orig := f.ingest(t)
	if len(orig) != 2 || orig[0].Kind != "preference" || orig[1].Kind != "decision" {
		t.Fatal(orig)
	}
	f.restart(t)
	if got := f.ingest(t); len(got) != 2 || got[0].Version != orig[0].Version {
		t.Fatal("duplicate", got)
	}
	q := f.recall(t, "报告格式")
	if len(q.Facts) != 1 || q.Facts[0].Value != "先列结论" || q.Watermark != 1 {
		t.Fatal(q)
	}
	if _, err := New(f.db, bytes.Repeat([]byte{2}, 32)); err != ErrStorage {
		t.Fatal("wrong key accepted")
	}
	dup := f.ev
	dup.Text = "以后报告先列风险。"
	if _, err := f.Ingest(ctx, f.s, dup); err != ErrConflict {
		t.Fatal("different replay", err)
	}
	rows, e := f.Inspect(ctx, f.s)
	must(t, e)
	if len(rows) != 2 {
		t.Fatal(rows)
	}
	must(t, f.db.Close())
	disk, err := os.ReadFile(f.path)
	must(t, err)
	for _, v := range []string{"小刺猬", "结论", "无关原文", f.s.Subject, f.s.Workspace} {
		if bytes.Contains(disk, []byte(v)) {
			t.Fatal("plaintext at rest")
		}
	}
}

func TestM2ForgetStableIdentity(t *testing.T) {
	f := setup(t)
	orig := f.ingest(t)
	forgotten := Deletion{RequestID: "forget", FactID: orig[0].ID, ExpectedVersion: 1}
	must(t, f.Forget(ctx, f.s, forgotten))
	must(t, f.Forget(ctx, f.s, forgotten))
	f.ev.EventID = "retry-new-id"
	f.ingest(t)
	f.ev.EventID = "other-root"
	f.ev.SourceID = "b"
	f.ingest(t)
	f.restart(t)
	if q := f.recall(t, "报告"); !q.Clarify || len(q.Facts) > 0 {
		t.Fatal("resurrected", q)
	}
	if q := f.recall(t, "刺猬"); len(q.Facts) != 1 || strings.Contains(q.Facts[0].Evidence, "报告") {
		t.Fatal("lost B or leaked A", q)
	}
	must(t, f.Forget(ctx, f.s, Deletion{RequestID: "withdraw", SourceID: "a"}))
	if q := f.recall(t, "刺猬"); len(q.Facts) != 1 || q.Facts[0].SourceID != "b" {
		t.Fatal(q)
	}
	must(t, f.Forget(ctx, f.s, Deletion{RequestID: "withdraw-b", SourceID: "b"}))
	if q := f.recall(t, "刺猬"); len(q.Facts) != 0 {
		t.Fatal("source remained", q)
	}
	if _, e := f.Ingest(ctx, f.s, f.ev); e != ErrDenied {
		t.Fatal("withdrawal bypass", e)
	}
}

func TestR2CorrectionAndAmbiguity(t *testing.T) {
	f := setup(t)
	orig := f.ingest(t)
	if q := f.recall(t, "它呢"); len(q.Facts) != 1 {
		t.Fatal(q)
	}
	correction := f.ev
	correction.SourceID = "b"
	correction.EventID = "edit"
	correction.TurnID = "t2"
	correction.Text = "只在研发组叫小刺猬，对外别用"
	c := Correction{RequestID: "c1", FactID: orig[1].ID, ExpectedVersion: 1, Event: correction, Value: correction.Text}
	for i := 0; i < 2; i++ {
		fact, err := f.Correct(ctx, f.s, c)
		must(t, err)
		if fact.Version != 2 {
			t.Fatal(fact)
		}
	}
	f.restart(t)
	f.ev.EventID = "another"
	f.ingest(t)
	if q := f.recall(t, "刺猬"); len(q.Facts) != 1 || q.Facts[0].Value != correction.Text || q.Facts[0].SourceID != "b" {
		t.Fatal(q)
	}
	f.ev.EventID = "third"
	f.ev.Text = "项目 Q 叫小刺猬，组内简称刺猬。"
	f.ingest(t)
	if q := f.recall(t, "它呢"); len(q.Facts) > 0 || !q.Clarify {
		t.Fatal("ambiguous pronoun", q)
	}
}

func TestM3NoCrossUserOrGuest(t *testing.T) {
	f := setup(t)
	for _, edit := range []func(*Scope){func(s *Scope) { s.Consent = false }, func(s *Scope) { s.Verified = false }, func(s *Scope) { s.ExpiresAt = f.now }, func(s *Scope) { s.Actions = nil }, func(s *Scope) { s.Check = func(string) error { return ErrDenied } }} {
		s := f.s
		edit(&s)
		if _, e := f.Ingest(ctx, s, f.ev); e != ErrDenied {
			t.Fatal("leaked write", e)
		}
		if _, e := f.Recall(ctx, s, Query{Text: "报告"}); e != ErrDenied {
			t.Fatal("leaked read", e)
		}
	}
	ev := f.ev
	ev.Confirmed = false
	if _, e := f.Ingest(ctx, f.s, ev); e != ErrDenied {
		t.Fatal("unconfirmed")
	}
	ev = f.ev
	ev.Final = false
	if _, e := f.Ingest(ctx, f.s, ev); e != ErrDenied {
		t.Fatal("partial")
	}
	f.ingest(t)
	for _, edit := range []func(*Scope){func(s *Scope) { s.Subject = "other" }, func(s *Scope) { s.Workspace = "other" }, func(s *Scope) { s.Purpose = "other" }, func(s *Scope) { s.Sources = []string{"b"} }} {
		s := f.s
		edit(&s)
		out, e := f.Recall(ctx, s, Query{Text: "报告"})
		must(t, e)
		if len(out.Facts) > 0 {
			t.Fatal("leaked evidence", out)
		}
	}
	wrong := f.s
	wrong.AuthorityEpoch++
	if _, e := f.Recall(ctx, wrong, Query{Text: "报告"}); e != ErrDenied {
		t.Fatal("wrong authority")
	}
	current := f.s
	current.Version++
	_, e := f.Ingest(ctx, current, f.ev)
	must(t, e)
	if _, e = f.Recall(ctx, f.s, Query{Text: "报告"}); e != ErrDenied {
		t.Fatal("stale scope")
	}
	dead, stop := context.WithCancel(ctx)
	stop()
	if _, e = f.Recall(dead, current, Query{Text: "报告"}); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}

func TestM6ExpiryAndColdRecovery(t *testing.T) {
	f := setup(t)
	f.ingest(t)
	f.ev.EventID = "b1"
	f.ev.SourceID = "b"
	f.ingest(t)
	f.ev.Text = "研发代号只供组内使用，不要写进对外报告。"
	f.ev.EventID = "protected"
	f.ev.SourceID = "c"
	f.ingest(t)
	f.now = f.now.Add(120 * 24 * time.Hour)
	stats, e := f.Compact(ctx, f.s, 2)
	must(t, e)
	if stats.Cold != 2 || stats.Protected != 1 || stats.Hot != 1 {
		t.Fatal(stats)
	}
	f.restart(t)
	q := f.recall(t, "刺猬")
	if len(q.Facts) != 1 || !q.Facts[0].Cold {
		t.Fatal("cold miss", q)
	}
	must(t, f.Warm(ctx, f.s, q.Facts[0].ID))
	if q := f.recall(t, "刺猬"); q.Facts[0].Cold {
		t.Fatal("not promoted", q)
	}
	if q := f.recall(t, "代号"); len(q.Facts) != 1 || !q.Facts[0].Protected || q.Facts[0].Cold {
		t.Fatal("lost constraint", q)
	}
	f.now = f.ev.RetainUntil
	if q := f.recall(t, "代号"); len(q.Facts) > 0 {
		t.Fatal("expired", q)
	}
	stats, e = f.Compact(ctx, f.s, 2)
	must(t, e)
	if stats.Expired != 5 || stats.Hot != 0 || stats.Cold != 0 {
		t.Fatal(stats)
	}
	f.restart(t)
	if q := f.recall(t, "报告"); len(q.Facts) > 0 {
		t.Fatal("expired restart", q)
	}
}

func TestPendingAndInFlightRevocation(t *testing.T) {
	f := setup(t)
	s := f.s
	calls := 0
	s.Check = func(string) error {
		calls++
		if calls > 1 {
			return ErrDenied
		}
		return nil
	}
	if _, e := f.Ingest(ctx, s, f.ev); e != ErrDenied {
		t.Fatal("revoked write published", e)
	}
	if x := f.recall(t, "报告"); len(x.Facts) > 0 || x.Watermark != 0 {
		t.Fatal("transaction not rolled back")
	}
	orig := f.ingest(t)
	f.ev.EventID = "other"
	f.ev.TurnID = "t2"
	f.ev.Text = "以后报告先列风险"
	if got := f.ingest(t); len(got) != 0 {
		t.Fatal("conflicting preference published")
	}
	f.restart(t)
	if x := f.recall(t, "报告"); len(x.Facts) > 0 {
		t.Fatal("uncertain statement exposed")
	}
	disputed, err := f.Pending(ctx, f.s)
	must(t, err)
	if disputed[orig[0].ID] != 2 {
		t.Fatal("revision unavailable", disputed)
	}
	c := Correction{RequestID: "resolve", FactID: orig[0].ID, ExpectedVersion: 2, Event: f.ev, Value: "先列风险"}
	_, err = f.Correct(ctx, f.s, c)
	must(t, err)
	if x := f.recall(t, "报告"); len(x.Facts) != 1 || x.Facts[0].Value != "先列风险" {
		t.Fatal(x)
	}
}

func TestCorrectionDoesNotRevealPreviousValueInKey(t *testing.T) {
	f := setup(t)
	f.ev.Text = "我喜欢苹果。"
	original := f.ingest(t)[0]
	var w Window
	release := f.TrackWindow(f.s, &w)
	defer release()
	must(t, w.Push(Turn{ID: "1", Revision: 1, User: f.ev.Text}))
	f.ev.Text = "更正为香蕉"
	f.ev.EventID = "update"
	c := Correction{RequestID: "edit", FactID: original.ID, ExpectedVersion: 1, Value: "香蕉", Event: f.ev}
	fixed, err := f.Correct(ctx, f.s, c)
	must(t, err)
	if strings.Contains(fixed.Key, "苹果") || len(f.recall(t, "苹果").Facts) != 0 || len(w.View("").Recent) != 0 {
		t.Fatal("old preference or active window survived correction")
	}
	must(t, w.Push(Turn{ID: "2", Revision: 1, User: "新内容"}))
	_, err = f.Correct(ctx, f.s, c)
	must(t, err)
	if len(w.View("").Recent) != 1 {
		t.Fatal("retry evicted newer context")
	}
}
