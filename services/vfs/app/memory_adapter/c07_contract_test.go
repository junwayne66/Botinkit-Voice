//go:build cgo

package memoryadapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"vfs.local/memory"
	"vfs.local/server/app/access"
)

func TestC07AdapterKeepsOnlyTaskLocator(t *testing.T) {
	raw, err := os.ReadFile("../../../../contracts/v1/cases/C07.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Direct struct{ Valid, Invalid []json.RawMessage }
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	var query struct {
		Operation string
		TaskRef   TaskRef `json:"task_ref"`
	}
	if err := json.Unmarshal(cases.Direct.Valid[2], &query); err != nil {
		t.Fatal(err)
	}
	ref := query.TaskRef
	if query.Operation != "read" || ref.TaskID == "" || ref.ReportID == "" {
		t.Fatal("missing C07 read locator sample", query)
	}
	var incomplete TaskRef
	if err := json.Unmarshal(cases.Direct.Invalid[0], &incomplete); err != nil {
		t.Fatal(err)
	}

	f := setup(t)
	peer := &c09Peer{DB: f.db}
	f.engine, err = memory.New(peer, f.key)
	if err != nil {
		t.Fatal(err)
	}
	peer.writes.Store(0)
	a := f.attach(t)
	if err := a.RememberTaskRef(incomplete); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal("accepted an incomplete report locator", err)
	}
	expired := ref
	expired.RetainUntil = time.Now().Add(-time.Second)
	if err := a.RememberTaskRef(expired); !errors.Is(err, access.ErrDenied) {
		t.Fatal("accepted an expired locator", err)
	}
	noVersion := ref
	noVersion.ReportVersion = 0
	if err := a.RememberTaskRef(noVersion); !errors.Is(err, memory.ErrInvalid) {
		t.Fatal("incomplete report pin", err)
	}
	a.taskRefs = map[string]TaskRef{ref.TaskID: expired}
	if _, err := a.TaskRef(ref.TaskID); !errors.Is(err, access.ErrDenied) {
		t.Fatal("returned expired task", err)
	}
	if err := a.RememberTaskRef(ref); err != nil {
		t.Fatal(err)
	}
	if got, err := a.TaskRef(ref.TaskID); err != nil || got != ref {
		t.Fatal("locator changed in the adapter", got, err)
	}
	for _, action := range []string{"task.read", "task.approve", "task.execute"} {
		if _, err := f.reg.Resolve(f.binding.OriginalCallKey, action); !errors.Is(err, access.ErrDenied) {
			t.Fatal("locator conferred a task grant", action, err)
		}
	}
	if recent, err := a.Recent(ref.TaskID); err != nil || len(recent.Recent)+len(recent.Summaries)+len(recent.Priority) != 0 {
		t.Fatal("locator entered the conversation context as text", recent, err)
	}
	if peer.reads.Load() != 0 || peer.writes.Load() != 0 {
		t.Fatal("holding a C07 locator touched the memory store")
	}
	if snap, err := a.Recall(context.Background(), memory.Query{Text: ref.TaskID}); err != nil || len(snap.Facts) != 0 || snap.Watermark != 0 {
		t.Fatal("locator became a durable fact", snap, err)
	}
	if !a.Revoke(f.scope.Version + 1) {
		t.Fatal("failed to block the old adapter")
	}
	if got, err := a.TaskRef(ref.TaskID); !errors.Is(err, access.ErrDenied) || got != (TaskRef{}) {
		t.Fatal("locator escaped a revoked call", got, err)
	}
	f.binding.OriginalCallKey = "next-call"
	if err := f.reg.Bind(f.binding.OriginalCallKey, f.scope); err != nil {
		t.Fatal(err)
	}
	if got, err := f.attach(t).TaskRef(ref.TaskID); !errors.Is(err, access.ErrDenied) || got != (TaskRef{}) {
		t.Fatal("locator carried over to another call", got, err)
	}
}
