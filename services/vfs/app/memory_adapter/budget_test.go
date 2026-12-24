//go:build cgo

package memoryadapter

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"vfs.local/memory"
	"vfs.local/server/app/access"
	"vfs.local/server/app/store"
)

func TestBudgetForgetClearsObservedWindow(t *testing.T) {
	f := setup(t)
	a := f.attach(t)
	e := final("forget", "合成旧内容")
	a.Observe(e)
	ctx := context.Background()
	if err := f.engine.Forget(ctx, a.scope, memory.Deletion{RequestID: "synthetic-forget", SourceID: f.binding.SourceID}); err != nil {
		t.Fatal(err)
	}
	if view, err := a.Recent(e.Text); err != nil || len(view.Recent) != 0 {
		t.Fatalf("forgotten source remained in the call window: %+v, %v", view, err)
	}
}

func TestBudgetFreezeMeasuresObservedFinal(t *testing.T) {
	f := setup(t)
	a := f.attach(t)
	prior := final("prior", "不要发送合成报告。")
	a.Observe(prior)
	current := final("current", "合成报告有几项？")
	a.Observe(current)
	ref := memory.TurnRef{ID: current.TurnID, Revision: int64(current.Revision)}
	budget := memory.WindowBudget{Total: 250, Priority: 140, Recent: 100}
	budget.Measure = func(ctx context.Context, payload string) (int, error) {
		if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(current.OccurredAt.Add(80*time.Millisecond)) {
			t.Fatalf("counter deadline = %v, set = %v", deadline, ok)
		}
		return 2 * len(payload), nil
	}
	got, err := a.Freeze(context.Background(), ref, budget, nil)
	if err != nil || !got.Short.Clarify || len(got.Short.History) != 0 || !strings.Contains(got.Short.Payload, current.Text) || got.Short.Units != 2*len(got.Short.Payload) {
		t.Fatalf("counter did not exclude the over-budget restriction: %+v, %v", got, err)
	}
	budget.Measure = nil
	query := memory.Query{Text: "合成报告"}
	got, err = a.Freeze(context.Background(), ref, budget, &query)
	if err != nil || !got.Recall.Clarify || got.Short.Clarify || got.Short.Units != len(got.Short.Payload) ||
		len(got.Short.History) != 1 || got.Short.History[0].User != prior.Text {
		t.Fatalf("byte fallback did not keep the complete restriction: %+v, %v", got, err)
	}
	ref.Revision--
	got, err = a.Freeze(context.Background(), ref, budget, nil)
	if !errors.Is(err, memory.ErrConflict) || got.Short.Payload != "" {
		t.Fatalf("stale revision was frozen: %+v, %v", got, err)
	}
}

func TestBudgetFreezeRejectsRevocationDuringCount(t *testing.T) {
	f := setup(t)
	a := f.attach(t)
	current := final("current", "合成终稿。")
	a.Observe(current)
	ref := memory.TurnRef{ID: current.TurnID, Revision: int64(current.Revision)}
	budget := memory.WindowBudget{Total: 1000}
	budget.Measure = func(_ context.Context, payload string) (int, error) {
		a.Revoke(f.scope.Version + 1)
		return len(payload), nil
	}
	got, err := a.Freeze(context.Background(), ref, budget, nil)
	if !errors.Is(err, access.ErrDenied) || got.Short.Payload != "" {
		t.Fatalf("revoked final survived the count: %+v, %v", got, err)
	}
}

func TestBudgetFreezeDoesNotRestartAnExpiredDeadline(t *testing.T) {
	f := setup(t)
	a := f.attach(t)
	current := final("expired", "合成终稿。")
	current.OccurredAt = time.Now().Add(-time.Second)
	a.Observe(current)
	ref := memory.TurnRef{ID: current.TurnID, Revision: int64(current.Revision)}
	budget := memory.WindowBudget{Total: 1000}
	budget.Measure = func(_ context.Context, _ string) (int, error) {
		t.Fatal("counter ran after the final's freeze deadline")
		return 0, nil
	}
	got, err := a.Freeze(context.Background(), ref, budget, nil)
	if !errors.Is(err, context.DeadlineExceeded) || got.Short.Payload != "" {
		t.Fatalf("expired final received a new budget: %+v, %v", got, err)
	}
}

type budgetDelayedRead struct {
	*store.DB
	read    chan time.Time
	release chan struct{}
}

func (d budgetDelayedRead) Read(ctx context.Context, fn func(*store.Tx) error) error {
	err := d.DB.Read(ctx, fn)
	deadline, _ := ctx.Deadline()
	d.read <- deadline
	<-d.release
	return err
}

func TestBudgetFreezeDropsLateRecall(t *testing.T) {
	f := setup(t)
	db := budgetDelayedRead{DB: f.db, read: make(chan time.Time, 2), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(db.release) })
	defer release()
	var err error
	f.engine, err = memory.New(db, f.key)
	if err != nil {
		t.Fatal(err)
	}
	a := f.attach(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	seed := memory.Event{EventID: "seed", SourceID: f.binding.SourceID, TurnID: "seed", Revision: 1,
		Text: "我喜欢薄荷", Final: true, Confirmed: true, RetainUntil: f.binding.RetainUntil}
	if _, err := f.engine.Ingest(ctx, a.scope, seed); err != nil {
		t.Fatal(err)
	}
	current := final("first", "找一下薄荷偏好。")
	a.Observe(current)
	ref := memory.TurnRef{ID: current.TurnID, Revision: int64(current.Revision)}
	budget := memory.WindowBudget{Total: 1000, Priority: 200, Recent: 300}
	budget.Measure = func(_ context.Context, payload string) (int, error) { return len(payload), nil }
	query := memory.Query{RequestID: "first", Text: "薄荷"}
	got, err := a.Freeze(ctx, ref, budget, &query)
	if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(got.Short.Payload, current.Text) ||
		!got.Recall.Clarify || len(got.Recall.Facts) != 0 || got.Recall.RequestID != "" {
		t.Fatalf("late recall prevented local freeze or reached it: %+v, %v", got, err)
	}
	select {
	case deadline := <-db.read:
		if !deadline.Equal(current.OccurredAt.Add(80 * time.Millisecond)) {
			t.Fatalf("recall deadline = %v, final at %v", deadline, current.OccurredAt)
		}
	default:
		t.Fatal("real recall did not reach SQLite")
	}
	release()

	next := final("next", "合成新问题。")
	a.Observe(next)
	ref = memory.TurnRef{ID: next.TurnID, Revision: int64(next.Revision)}
	frozen, err := a.Freeze(ctx, ref, budget, nil)
	if err != nil || len(frozen.Recall.Facts) != 0 || strings.Contains(frozen.Short.Payload, seed.Text) {
		t.Fatalf("late recall polluted the next freeze: %+v, %v", frozen, err)
	}
	query.RequestID = "next"
	frozen, err = a.Freeze(ctx, ref, budget, &query)
	if err != nil || frozen.Recall.RequestID != query.RequestID || len(frozen.Recall.Facts) != 1 || frozen.Recall.Facts[0].EventID != seed.EventID {
		t.Fatalf("fresh authorized recall did not return the real fact: %+v, %v", frozen, err)
	}
}
