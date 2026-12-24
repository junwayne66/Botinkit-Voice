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
	"vfs.local/server/app/store"
)

type c04MemoryHost struct {
	scope   access.Scope
	change  access.AccessChanged
	actions []access.CleanupAction
	receipt access.AccessReceipt
}

func (h *c04MemoryHost) VerifiedScope(context.Context, string) (access.Scope, error) {
	return h.scope, nil
}

func (h *c04MemoryHost) AccessChange(context.Context, string) (access.AccessChanged, []access.CleanupAction, error) {
	return h.change, h.actions, nil
}

func (h *c04MemoryHost) AccessReceipt(context.Context, string, access.CleanupAction) (access.AccessReceipt, error) {
	return h.receipt, nil
}

func TestC04AdapterMemoryBlock(t *testing.T) {
	raw, err := os.ReadFile("../../../../contracts/v1/cases/C04.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Replay struct {
			Call    string
			Scope   access.Scope
			Change  access.AccessChanged
			Cleanup struct {
				Applicable []access.CleanupAction
				Steps      []struct{ Receipt access.AccessReceipt }
			}
		}
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	r := cases.Replay
	var expected access.AccessReceipt
	for _, step := range r.Cleanup.Steps {
		if step.Receipt.Target == "memory" && step.Receipt.Action == "block" {
			expected = step.Receipt
			break
		}
	}
	if expected.ProofRef == "" || expected.Status != "confirmed" {
		t.Fatal("missing memory/block contract sample")
	}
	f := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	r.Scope.Actions = append(r.Scope.Actions, "memory.read", "memory.write")
	r.Scope.ExpiresAt = time.Now().Add(time.Hour)
	r.Change.EffectiveAt = time.Now().Add(-time.Second)
	host := &c04MemoryHost{scope: r.Scope, change: r.Change, actions: r.Cleanup.Applicable}
	ingress := access.NewIngress(f.reg, host)
	if err := ingress.Bind(ctx, r.Call); err != nil {
		t.Fatal(err)
	}
	f.binding.OriginalCallKey, f.binding.SourceID = r.Call, r.Scope.Sources[0]
	a := f.attach(t)
	e := final("c04-final", "我喜欢薄荷")
	e.OriginalCallKey = r.Call
	wrong := r.Change
	wrong.Subject = "other-person"
	if receipt, err := a.Block(ctx, r.Call, wrong); !errors.Is(err, access.ErrDenied) || receipt != (access.AccessReceipt{}) {
		t.Fatal("change for another subject produced a receipt", receipt, err)
	}
	if err := f.db.Write(ctx, func(*store.Tx) error {
		a.Observe(e)
		if window, err := a.Recent(e.Text); err != nil || len(window.Recent) != 1 {
			t.Fatal("no pending evidence before block", window, err)
		}
		change, err := ingress.Revoke(ctx, r.Call)
		if err != nil {
			return err
		}
		host.change = change
		// The store lock prevents the queued final from committing before revocation.
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	receipt, err := a.Block(ctx, r.Call, host.change)
	if err != nil || receipt.ProofRef == "" {
		t.Fatal("missing block evidence", receipt, err)
	}
	expected.ProofRef = receipt.ProofRef
	if receipt != expected {
		t.Fatal("incorrect C04 receipt", receipt)
	}
	again, err := a.Block(ctx, r.Call, host.change)
	if err != nil || again != receipt {
		t.Fatal("non-idempotent block", again, err)
	}
	next := host.change
	next.EventID += "-next"
	next.ScopeVersion++
	if _, err = a.Block(ctx, r.Call, next); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Block(ctx, r.Call, host.change); !errors.Is(err, access.ErrDenied) {
		t.Fatal("stale cleanup version confirmed", err)
	}
	host.receipt = receipt
	if err := ingress.RecordReceipt(ctx, host.change.EventID, expected.CleanupAction); err != nil {
		t.Fatal(err)
	}
	progress, complete := ingress.CleanupProgress(host.change.EventID)
	if complete || progress[expected.CleanupAction] != receipt {
		t.Fatal("memory evidence did not reach C04 cleanup", progress, complete)
	}
	late := final("c04-late", "我喜欢香蕉")
	late.OriginalCallKey = r.Call
	a.Observe(late)
	if out, _ := a.Wait(ctx); out != (Outcome{Queued: 1, Dropped: 1}) {
		t.Fatal("blocked writer processed evidence", out)
	}
	if window, err := a.Recent(e.Text); !errors.Is(err, access.ErrDenied) || len(window.Recent) != 0 {
		t.Fatal("blocked context returned evidence", window, err)
	}
	if snap, err := a.Recall(ctx, memory.Query{Text: e.Text}); !errors.Is(err, access.ErrDenied) || len(snap.Facts) != 0 {
		t.Fatal("blocked recall returned evidence", snap, err)
	}
	host.scope.Version = r.Change.ScopeVersion + 1
	if err := ingress.Bind(ctx, r.Call); err != nil {
		t.Fatal(err)
	}
	fresh := f.attach(t)
	if snap, err := fresh.Recall(ctx, memory.Query{Text: "薄荷"}); err != nil || len(snap.Facts) != 0 {
		t.Fatal("queued final persisted after revocation", snap, err)
	}
}
