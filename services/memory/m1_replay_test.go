//go:build cgo && vfs_sqlite

package memory

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestM1CorrectionPublicationRetry(t *testing.T) {
	f := setup(t)
	original := f.ingest(t)[0]
	edit := f.ev
	edit.EventID, edit.TurnID, edit.SourceID, edit.Text = "edit", "t2", "b", "更正为先列风险"
	c := Correction{RequestID: "edit", FactID: original.ID, ExpectedVersion: original.Version, Value: "先列风险", Event: edit}

	write := f.write
	attempt := 0
	f.write = func(ctx context.Context, fn func(Tx) error) error {
		attempt++
		return write(ctx, func(tx Tx) error {
			if err := fn(tx); err != nil {
				return err
			}
			if attempt == 2 {
				return errors.New("synthetic publication failure")
			}
			return nil
		})
	}
	if _, err := f.Correct(ctx, f.s, c); err != ErrStorage {
		t.Fatalf("publication failure: %v", err)
	}
	f.restart(t)
	if got := f.recall(t, "报告"); len(got.Facts) != 0 || !got.Clarify {
		t.Fatal("old value returned after failed publication", got)
	}
	pending, err := f.Pending(ctx, f.s)
	must(t, err)
	if pending[original.ID] != original.Version {
		t.Fatal("missing correction hold", pending)
	}
	fixed, err := f.Correct(ctx, f.s, c)
	must(t, err)
	if fixed.Value != c.Value || fixed.Version != original.Version+1 {
		t.Fatal(fixed)
	}
	if got := f.recall(t, "刺猬"); len(got.Facts) != 1 || got.Facts[0].SourceID != "a" {
		t.Fatal("independent clause disappeared", got)
	}
}

func TestM1CorrectionRetryAfterRevision(t *testing.T) {
	for _, tc := range []struct {
		name, text         string
		independentSupport bool
	}{
		{name: "reasserted", text: "以后我的报告先列风险。", independentSupport: true},
		{name: "omitted last support", text: "项目 P 的代号定为小刺猬。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			original := f.ingest(t)[0]
			if tc.independentSupport {
				extra := f.ev
				extra.EventID, extra.SourceID = "extra", "b"
				facts, err := f.Ingest(ctx, f.s, extra)
				must(t, err)
				original = facts[0]
			}
			edit := f.ev
			edit.EventID, edit.TurnID, edit.SourceID, edit.Text = "edit", "t2", "c", "更正为先列风险"
			c := Correction{RequestID: "edit", FactID: original.ID, ExpectedVersion: original.Version, Value: "先列风险", Event: edit}

			write := f.write
			attempt := 0
			f.write = func(ctx context.Context, fn func(Tx) error) error {
				attempt++
				if attempt == 2 {
					return errors.New("synthetic publication failure")
				}
				return write(ctx, fn)
			}
			if _, err := f.Correct(ctx, f.s, c); err != ErrStorage {
				t.Fatalf("publication failure: %v", err)
			}
			f.write = write
			f.ev.EventID, f.ev.Revision, f.ev.Text = "revision", 2, tc.text
			f.ingest(t)
			f.restart(t)
			if got := f.recall(t, "报告"); len(got.Facts) != 0 {
				t.Fatal("held fact became visible", got)
			}
			superseded := f.s
			superseded.Sources = []string{f.ev.SourceID}
			pending, err := f.Pending(ctx, superseded)
			must(t, err)
			if _, ok := pending[original.ID]; ok {
				t.Fatal("superseded evidence still grants access to the hold", pending)
			}
			if tc.independentSupport {
				pending, err := f.Pending(ctx, f.s)
				must(t, err)
				if pending[original.ID] != original.Version {
					t.Fatal("revision changed the held version", pending)
				}
			} else {
				other := c
				other.RequestID = "other"
				if _, err := f.Correct(ctx, f.s, other); err != ErrDenied {
					t.Fatalf("new request took over a hold without old evidence: %v", err)
				}
			}
			for i := 0; i < 2; i++ {
				got, err := f.Correct(ctx, f.s, c)
				must(t, err)
				if got.ID != original.ID || got.Version != original.Version+1 || got.Value != c.Value || got.EventID != edit.EventID {
					t.Fatal("retry did not publish the accepted correction", got)
				}
			}
		})
	}
}

func TestM1CorrectionPublicationResetsNewWindow(t *testing.T) {
	f := setup(t)
	original := f.ingest(t)[0]
	edit := f.ev
	edit.EventID, edit.TurnID, edit.SourceID, edit.Text = "edit", "t2", "b", "更正为先列风险"
	c := Correction{RequestID: "edit", FactID: original.ID, ExpectedVersion: original.Version, Value: "先列风险", Event: edit}

	var w Window
	write := f.write
	attempt := 0
	f.write = func(ctx context.Context, fn func(Tx) error) error {
		attempt++
		if attempt == 2 {
			t.Cleanup(f.TrackWindow(f.s, &w))
			must(t, w.Push(Turn{ID: f.ev.TurnID, Revision: f.ev.Revision, User: f.ev.Text}))
		}
		return write(ctx, fn)
	}
	_, err := f.Correct(ctx, f.s, c)
	must(t, err)
	if got := w.View("报告"); len(got.Recent) != 0 {
		t.Fatal("window created during the hold kept the old turn", got)
	}
	must(t, w.Push(Turn{ID: "new", Revision: 1, User: edit.Text}))
	_, err = f.Correct(ctx, f.s, c)
	must(t, err)
	if got := w.View("报告"); len(got.Recent) != 1 || got.Recent[0].ID != "new" {
		t.Fatal("a replay cleared a turn added after publication", got)
	}
}

func TestM1RevisionRemovesOnlySupersededSupport(t *testing.T) {
	f := setup(t)
	original := f.ev
	f.ingest(t)
	f.ev.SourceID, f.ev.EventID = "b", "alias-b"
	f.ev.Text = "项目 P 的代号定为小刺猬。"
	f.ingest(t)

	f.ev = original
	f.ev.EventID, f.ev.Revision = "rev-2", 2
	f.ev.Text = "以后我的报告先列风险。"
	f.ingest(t)
	f.restart(t)
	if got := f.recall(t, "报告"); len(got.Facts) != 1 || got.Facts[0].Value != "先列风险" || got.Facts[0].Revision != 2 {
		t.Fatal("old revision can still affect the report", got)
	}
	if got := f.recall(t, "刺猬"); len(got.Facts) != 1 || got.Facts[0].SourceID != "b" {
		t.Fatal("withdrawn or independent evidence was misattributed", got)
	}
	original.EventID = "stale-new-id"
	if _, err := f.Ingest(ctx, f.s, original); err != ErrConflict {
		t.Fatalf("late revision was accepted: %v", err)
	}
}

func TestM1ForgottenCorrectedPreference(t *testing.T) {
	f := setup(t)
	f.ev.Text = "我喜欢苹果。我喜欢梨子。"
	original := f.ingest(t)
	edit := f.ev
	edit.EventID, edit.TurnID, edit.SourceID, edit.Text = "edit", "t2", "b", "更正为香蕉"
	c := Correction{RequestID: "edit", FactID: original[0].ID, ExpectedVersion: original[0].Version, Value: "香蕉", Event: edit}
	fixed, err := f.Correct(ctx, f.s, c)
	must(t, err)
	must(t, f.Forget(ctx, f.s, Deletion{RequestID: "forget", FactID: fixed.ID, ExpectedVersion: fixed.Version}))
	f.restart(t)
	f.ev.EventID, f.ev.TurnID, f.ev.SourceID = "replay", "t3", "c"
	f.ev.Text = "我喜欢香蕉。我喜欢梨子。"
	got := f.ingest(t)
	if len(got) != 1 || got[0].ID != original[1].ID || got[0].Evidence != "我喜欢梨子" {
		t.Fatal("forgotten identity returned or surviving evidence changed", got)
	}
	if got := f.recall(t, "香蕉"); len(got.Facts) != 0 {
		t.Fatal("corrected spelling bypassed the tombstone", got)
	}
}

func TestM1RecallRechecksAfterTransaction(t *testing.T) {
	for _, reason := range []string{"revoked", "expired"} {
		t.Run(reason, func(t *testing.T) {
			f := setup(t)
			f.ingest(t)
			granted := true
			f.s.Check = func(string) error {
				if !granted {
					return ErrDenied
				}
				return nil
			}
			read := f.read
			f.read = func(ctx context.Context, fn func(Tx) error) error {
				err := read(ctx, fn)
				if reason == "revoked" {
					granted = false
				} else {
					f.now = f.ev.RetainUntil.Add(time.Second)
				}
				return err
			}
			got, err := f.Recall(ctx, f.s, Query{RequestID: "late", Text: "报告"})
			if len(got.Facts) != 0 || reason == "revoked" && err != ErrDenied ||
				reason == "expired" && (err != nil || !got.Clarify) {
				t.Fatal("late evidence escaped", got, err)
			}
		})
	}
}

func TestM1CorrectionDropsInFlightRead(t *testing.T) {
	f := setup(t)
	original := f.ingest(t)[0]
	edit := f.ev
	edit.EventID, edit.TurnID, edit.SourceID, edit.Text = "edit", "t2", "b", "更正为先列风险"
	c := Correction{RequestID: "edit", FactID: original.ID, ExpectedVersion: original.Version, Value: "先列风险", Event: edit}
	read := f.read
	f.read = func(ctx context.Context, fn func(Tx) error) error {
		if err := read(ctx, fn); err != nil {
			return err
		}
		_, err := f.Correct(ctx, f.s, c)
		return err
	}
	got, err := f.Recall(ctx, f.s, Query{RequestID: "old", Text: "报告"})
	if err != ErrConflict || got.RequestID != "" || len(got.Facts) != 0 {
		t.Fatal("old snapshot returned across correction", got, err)
	}
	f.read = read
	if got := f.recall(t, "报告"); len(got.Facts) != 1 || got.Facts[0].Value != c.Value {
		t.Fatal("next read missed the published correction", got)
	}
}

func TestM1UpgradeBackfillsExistingTurnRevisions(t *testing.T) {
	f := setup(t)
	f.ev.Revision = 2
	f.ingest(t)
	// Format 1 had neither derived lookup table. Keep the encrypted fact and
	// mutation history in place to exercise the upgrade on reopening.
	must(t, f.write(ctx, func(tx Tx) error {
		for _, sql := range []string{"DROP TABLE m1_turns", "DROP TABLE m1_fact_keys", "UPDATE m1_format SET version=1"} {
			if _, err := tx.Exec(sql); err != nil {
				return err
			}
		}
		return nil
	}))
	f.restart(t)
	stale := f.ev
	stale.EventID, stale.Revision, stale.Text = "stale", 1, "以后报告先列风险。"
	if _, err := f.Ingest(ctx, f.s, stale); err != ErrConflict {
		t.Fatal("upgrade lost the current source revision", err)
	}
	if got := f.recall(t, "报告"); len(got.Facts) != 1 || got.Facts[0].Revision != 2 {
		t.Fatal(got)
	}
}
