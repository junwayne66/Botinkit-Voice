//go:build cgo

package actions

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"vfs.local/server/app/access"
)

func TestC06Consumer(t *testing.T) {
	var cases struct {
		Direct struct {
			Valid []json.RawMessage
		}
	}
	actionContract(t, "C06", &cases)
	var unknown struct {
		Method, Status string
		ProofRef       string `json:"proof_ref"`
	}
	check(t, json.Unmarshal(cases.Direct.Valid[4], &unknown))
	if unknown.Method != "lookup" || unknown.Status != "result-unknown" {
		t.Fatal("missing unknown lookup fixture", unknown)
	}
	f := setup(t)
	job := f.accepted(t)
	invocations, lookups := 0, 0
	w := work{id: job.TaskID, call: job.CallID, state: "accepted"}
	h := Handlers{
		Resolve: func(call, action string) (access.Scope, error) {
			if call != job.CallID || action != "task.execute" {
				t.Fatal("scope resolution", call, action)
			}
			return f.s, nil
		},
		Invoke: func(_ context.Context, _ access.Scope, dispatched Task) (Receipt, error) {
			invocations++
			if dispatched.OperationID != job.OperationID || dispatched.IdempotencyKey != job.IdempotencyKey {
				t.Fatal("changed operation on invoke", dispatched)
			}
			return Receipt{}, context.DeadlineExceeded
		},
		Lookup: func(_ context.Context, _ access.Scope, dispatched Task) (Receipt, error) {
			lookups++
			if dispatched.OperationID != job.OperationID || dispatched.IdempotencyKey != job.IdempotencyKey {
				t.Fatal("changed operation on lookup", dispatched)
			}
			r := receipt(dispatched)
			r.Status, r.ProofRef, r.Report = unknown.Status, unknown.ProofRef, nil
			return r, nil
		},
	}
	check(t, f.process(ctx, h, w, false))
	f.restart(t)
	w.state = "reconciling"
	check(t, f.process(ctx, h, w, false))
	got, err := f.Get(ctx, f.s, job.TaskID)
	check(t, err)
	if got.State != "reconciling" || got.Report != nil || got.DispatchCount != 1 || invocations != 1 || lookups != 1 {
		t.Fatal("unknown result became a dispatch or terminal", got, invocations, lookups)
	}
	if _, err := f.Claim(ctx, f.s, job.TaskID); !errors.Is(err, ErrUnknown) {
		t.Fatal("unknown effect could be dispatched", err)
	}
}
