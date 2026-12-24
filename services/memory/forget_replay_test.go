//go:build cgo && vfs_sqlite

package memory

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

func TestM1ForgetClearsLocalCopies(t *testing.T) {
	f := setup(t)
	original := f.ev
	facts := f.ingest(t)
	f.ev.EventID, f.ev.SourceID = "independent-b", "b"
	f.ev.Text = "项目 P 的代号定为小刺猬。"
	f.ingest(t)
	w, assembly := trackedSummary(t, f, original.Text)

	d := Deletion{RequestID: "forget-a", FactID: facts[0].ID, ExpectedVersion: facts[0].Version}
	must(t, f.Forget(ctx, f.s, d))
	assertWindowCleared(t, w, assembly)
	assertRemoved(t, f, facts[0].ID)
	if got := f.recall(t, "刺猬"); len(got.Facts) != 1 || got.Facts[0].Evidence != "项目 P 的代号定为小刺猬" {
		t.Fatal("independently separable clause did not survive", got)
	}

	withdraw := Deletion{RequestID: "withdraw-a", SourceID: "a"}
	w, assembly = trackedSummary(t, f, original.Text)
	oldScope := f.s
	f.s.Version++
	must(t, f.Forget(ctx, f.s, withdraw))
	assertWindowCleared(t, w, assembly)
	f.restart(t)
	must(t, f.Forget(ctx, f.s, withdraw))
	if got := f.recall(t, "刺猬"); got.Watermark != 4 || len(got.Facts) != 1 || got.Facts[0].SourceID != "b" {
		t.Fatal("withdrawal watermark or independent evidence changed after restart", got)
	}
	if _, err := f.Recall(ctx, oldScope, Query{Text: "刺猬"}); err != ErrDenied {
		t.Fatalf("old authorization passed after restart: %v", err)
	}
	if err := f.CheckSource(ctx, f.s, "a"); err != ErrDenied {
		t.Fatalf("withdrawn source passed after restart: %v", err)
	}
	original.EventID, original.SourceID, original.TurnID = "late", "c", "new-slice"
	if got, err := f.Ingest(ctx, f.s, original); err != nil || len(got) != 1 || got[0].ID != facts[1].ID {
		t.Fatal("re-sliced replay resurrected forgotten evidence or lost the surviving fact", got, err)
	}
	assertRemoved(t, f, facts[0].ID)
	must(t, f.read(ctx, func(tx Tx) error {
		p := partition{Tx: tx, engine: f.Engine, name: f.tag("space", f.s.Subject, f.s.Workspace, f.s.Purpose)}
		rows, err := tx.Query("SELECT id FROM m1_sources WHERE space=? AND source=?", p.name, p.tag("source", "a"))
		if err == nil && len(rows) != 0 {
			t.Fatal("withdrawn source remained indexed", rows)
		}
		return err
	}))
}

func TestM1ExpiryCompactionClearsTrackedSummary(t *testing.T) {
	f := setup(t)
	facts := f.ingest(t)
	w, assembly := trackedSummary(t, f, f.ev.Text)
	f.now = f.ev.RetainUntil
	if got := f.recall(t, "报告"); len(got.Facts) != 0 {
		t.Fatal("expired fact readable before compaction", got)
	}
	stats, err := f.Compact(ctx, f.s, 8)
	must(t, err)
	if stats.Expired != 2 {
		t.Fatal(stats)
	}
	assertWindowCleared(t, w, assembly)
	for _, fact := range facts {
		assertRemoved(t, f, fact.ID)
	}
	f.restart(t)
	if got := f.recall(t, "报告"); got.Watermark != 3 || len(got.Facts) != 0 {
		t.Fatal("expiry was lost on restart", got)
	}
}

func TestM1ExpiryCompactionInvalidatesInFlightRecall(t *testing.T) {
	f := setup(t)
	f.ingest(t)
	read := f.read
	f.read = func(ctx context.Context, fn func(Tx) error) error {
		if err := read(ctx, fn); err != nil {
			return err
		}
		f.now = f.ev.RetainUntil
		_, err := f.Compact(ctx, f.s, 8)
		return err
	}
	got, err := f.Recall(ctx, f.s, Query{Text: "报告"})
	if err != ErrConflict || got.Watermark != 0 || len(got.Facts) != 0 {
		t.Fatal("recall returned a pre-compaction snapshot", got, err)
	}
}

func trackedSummary(t *testing.T, f *fixture, text string) (*Window, Assembly) {
	t.Helper()
	w := new(Window)
	t.Cleanup(f.TrackWindow(f.s, w))
	must(t, w.Push(Turn{ID: "compressed", Revision: 1, Topic: "报告", User: text}))
	for i := range maxRecent {
		must(t, w.Push(Turn{ID: fmt.Sprintf("filler-%d", i), Revision: 1, User: "另一个话题"}))
	}
	a, err := w.Assemble(ctx, Turn{ID: "current", Revision: 1, User: "报告"}, testBudget())
	must(t, err)
	if !w.Valid(a) || !slices.ContainsFunc(a.History, func(c Citation) bool { return c.ID == "compressed" && c.Hint }) {
		t.Fatal("missing initial summary or assembly")
	}
	return w, a
}

func assertWindowCleared(t *testing.T, w *Window, a Assembly) {
	t.Helper()
	view := w.View("报告")
	_, cited := w.Evidence(TurnRef{ID: "compressed", Revision: 1})
	if len(view.Summaries)+len(view.Recent)+len(view.Priority) != 0 || cited || w.Valid(a) {
		t.Fatal("old window material is still available", view)
	}
	if err := w.Push(Turn{ID: "compressed", Revision: 1, User: "旧片段"}); err != ErrConflict {
		t.Fatalf("old window revision accepted: %v", err)
	}
}

func assertRemoved(t *testing.T, f *fixture, id string) {
	t.Helper()
	must(t, f.read(ctx, func(tx Tx) error {
		rows, err := tx.Query(`SELECT state,length(blob),
 (SELECT count(*) FROM m1_words w WHERE w.space=r.space AND w.id=r.id),
 (SELECT count(*) FROM m1_sources s WHERE s.space=r.space AND s.id=r.id)
 FROM m1_records r WHERE r.id=?`, id)
		if err == nil && (len(rows) != 1 || rows[0][0] != "forgotten" || rows[0][1] != "0" || rows[0][2] != "0" || rows[0][3] != "0") {
			t.Fatal("payload or index postings survived removal", rows)
		}
		return err
	}))
}
