//go:build cgo

package access_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/store"
)

func c04Must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func c04Proposal(t *testing.T, ctx context.Context, fixture c04Cases) (*actions.Ledger, actions.Approval) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "c04.sqlite"), true)
	c04Must(t, err)
	t.Cleanup(func() { c04Must(t, db.Close()) })
	ledger, err := actions.New(db)
	c04Must(t, err)
	p, err := ledger.Propose(ctx, fixture.Scope, actions.Draft{
		CallID: fixture.Call, IntentID: "synthetic-intent", TurnID: "synthetic-final", Revision: 1,
		ToolRef: "report@1", Contract: strings.Repeat("a", 64), Args: map[string]string{"quarter": "Q1"},
		Sources: fixture.Scope.Sources, Destination: fixture.Scope.Destinations[0],
	})
	c04Must(t, err)
	return ledger, actions.Approval{
		ProposalID: p.ProposalID, Contract: p.Contract, ArgsDigest: p.ArgsDigest,
		IntentRevision: p.IntentRevision, Revision: p.Revision, Device: fixture.Scope.Device,
		ScopeVersion: p.ScopeVersion, ExpiresAt: fixture.Scope.ExpiresAt.UnixMilli(), ContinueAfterCall: true,
	}
}

func TestC04ConsumerApprovalReplay(t *testing.T) {
	fixture, now := loadC04(t)
	for _, row := range fixture.Approvals {
		t.Run(row.Name, func(t *testing.T) {
			ctx := context.Background()
			ledger, approval := c04Proposal(t, ctx, fixture)
			// Simulated A1 supplies authorized scope data independently of the producer replay.
			scope := row.scope(fixture.Scope)
			if row.ExpiresInMS != nil {
				approval.ExpiresAt = now.Add(time.Duration(*row.ExpiresInMS) * time.Millisecond).UnixMilli()
			}
			switch row.Fault {
			case "canceled":
				canceled, stop := context.WithCancel(ctx)
				stop()
				ctx = canceled
			case "deadline":
				elapsed, stop := context.WithDeadline(ctx, now.Add(-time.Second))
				defer stop()
				ctx = elapsed
			}
			want, known := map[string]error{
				"accepted": nil, "denied": actions.ErrDenied,
				"canceled": context.Canceled, "deadline": context.DeadlineExceeded,
			}[row.Want]
			got, err := ledger.Submit(ctx, scope, approval)
			if !known || !errors.Is(err, want) {
				t.Fatalf("Submit = %v, want %s", err, row.Want)
			}
			if want != nil {
				if got.TaskID != "" {
					t.Fatalf("rejected request returned task %q", got.TaskID)
				}
				// An owner retry of the original proposal still starts at acceptance.
				valid := approval
				valid.ExpiresAt = fixture.Scope.ExpiresAt.UnixMilli()
				retry, err := ledger.Submit(context.Background(), fixture.Scope, valid)
				c04Must(t, err)
				if retry.State != "accepted" || retry.TaskVersion != 1 || retry.DispatchCount != 0 {
					t.Fatalf("denied request left effects: %+v", retry)
				}
				return
			}
			again, err := ledger.Submit(ctx, scope, approval)
			c04Must(t, err)
			if got.TaskID == "" || got.State != "accepted" || again.TaskID != got.TaskID ||
				again.OperationID != got.OperationID || again.TaskVersion != got.TaskVersion || again.DispatchCount != 0 {
				t.Fatalf("approval replay mutated the task: first %+v, replay %+v", got, again)
			}
			changed := approval
			changed.ExpiresAt--
			if _, err := ledger.Submit(ctx, scope, changed); !errors.Is(err, actions.ErrConflict) {
				t.Fatalf("same proposal with changed approval = %v", err)
			}
			saved, err := ledger.Get(ctx, scope, got.TaskID)
			c04Must(t, err)
			if saved.TaskVersion != got.TaskVersion || saved.DispatchCount != 0 {
				t.Fatalf("conflicting replay mutated the task: %+v", saved)
			}
		})
	}
}

func TestC04ConsumerWorkerReplay(t *testing.T) {
	fixture, _ := loadC04(t)
	for _, row := range fixture.Lifecycle {
		t.Run(row.Name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			ledger, approval := c04Proposal(t, ctx, fixture)
			registry := access.NewRegistry()
			c04Must(t, registry.Bind(fixture.Call, fixture.Scope))
			scope, err := registry.Resolve(fixture.Call, "task.approve")
			c04Must(t, err)
			job, err := ledger.Submit(ctx, scope, approval)
			c04Must(t, err)
			receipt := actions.Receipt{
				TaskID: job.TaskID, StepID: job.StepID, OperationID: job.OperationID,
				IdempotencyKey: job.IdempotencyKey, ReceiptID: "synthetic-result", Provider: job.ToolRef,
				Revision: job.Revision, BusinessVersion: 1, Status: "failed", ProofRef: "synthetic-tool-proof",
			}
			readScope := scope
			if row.Name == "cancel_before_dispatch" {
				canceled, err := ledger.Cancel(ctx, scope, job.TaskID)
				c04Must(t, err)
				repeat, err := ledger.Cancel(ctx, scope, job.TaskID)
				c04Must(t, err)
				if canceled.ProofRef != "local-no-dispatch" || repeat.TaskVersion != canceled.TaskVersion {
					t.Fatalf("cancel replay changed evidence: %+v, %+v", canceled, repeat)
				}
				if _, err := ledger.Claim(ctx, scope, job.TaskID); !errors.Is(err, actions.ErrPending) {
					t.Fatalf("claim after cancel = %v", err)
				}
			}
			var invokes, lookups atomic.Int32
			entered := make(chan access.Scope, 1)
			release := make(chan struct{})
			h := actions.Handlers{
				Resolve: registry.Resolve,
				Invoke: func(ctx context.Context, scope access.Scope, task actions.Task) (actions.Receipt, error) {
					invokes.Add(1)
					if task.OperationID != job.OperationID || task.IdempotencyKey != job.IdempotencyKey {
						t.Error("invoke received different operation keys")
					}
					if row.Name == "revoke_before_late_result" {
						select {
						case entered <- scope:
						case <-ctx.Done():
							return actions.Receipt{}, ctx.Err()
						}
						select {
						case <-release:
							return receipt, nil
						case <-ctx.Done():
							return actions.Receipt{}, ctx.Err()
						}
					}
					return actions.Receipt{}, context.DeadlineExceeded
				},
				Lookup: func(_ context.Context, _ access.Scope, task actions.Task) (actions.Receipt, error) {
					lookups.Add(1)
					if task.OperationID != job.OperationID || task.IdempotencyKey != job.IdempotencyKey {
						t.Error("lookup received different operation keys")
					}
					return receipt, nil
				},
			}
			worker, cancelWorker := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- ledger.Run(worker, h) }()
			defer func() {
				cancelWorker()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Errorf("worker exit = %v", err)
				}
				if invokes.Load() != row.InvokeCalls || lookups.Load() != row.LookupCalls {
					t.Errorf("actual invoke/lookup = %d/%d, want %d/%d", invokes.Load(), lookups.Load(), row.InvokeCalls, row.LookupCalls)
				}
			}()
			if row.Name == "revoke_before_late_result" {
				var issued access.Scope
				select {
				case issued = <-entered:
				case <-ctx.Done():
					t.Fatal("invoke did not reach the simulated counterpart")
				}
				if !registry.Revoke(fixture.Call, fixture.Change.ScopeVersion) ||
					registry.Revoke(fixture.Call, fixture.Change.ScopeVersion) {
					t.Fatal("expected one effective revocation")
				}
				close(release)
				for attempt := 0; attempt < 2; attempt++ {
					if _, err := ledger.Record(ctx, issued, receipt); !errors.Is(err, actions.ErrDenied) {
						t.Fatalf("late or replayed result = %v", err)
					}
				}
				renewed := fixture.Scope
				renewed.Version = fixture.Change.ScopeVersion + 1
				c04Must(t, registry.Bind(fixture.Call, renewed))
				readScope, err = registry.Resolve(fixture.Call, "task.read")
				c04Must(t, err)
			}
			for {
				state, err := ledger.Get(ctx, readScope, job.TaskID)
				c04Must(t, err)
				if state.State == row.Want {
					if state.DispatchCount != int64(row.InvokeCalls) {
						t.Fatalf("persisted dispatch count = %d", state.DispatchCount)
					}
					if row.Want == "failed" {
						replayed, err := ledger.Record(ctx, scope, receipt)
						c04Must(t, err)
						if replayed.TaskVersion != state.TaskVersion || replayed.OperationID != job.OperationID {
							t.Fatalf("receipt replay mutated the operation: %+v", replayed)
						}
					}
					break
				}
				select {
				case <-ctx.Done():
					t.Fatalf("task stayed %q, want %q", state.State, row.Want)
				case <-time.After(5 * time.Millisecond):
				}
			}
		})
	}
}

func TestC04ConsumerCleanupPeerReplay(t *testing.T) {
	fixture, _ := loadC04(t)
	ctx := context.Background()
	ledger, approval := c04Proposal(t, ctx, fixture)
	registry := access.NewRegistry()
	c04Must(t, registry.Bind(fixture.Call, fixture.Scope))
	held, err := registry.Resolve(fixture.Call, "task.execute")
	c04Must(t, err)
	job, err := ledger.Submit(ctx, held, approval)
	c04Must(t, err)

	change := fixture.Change
	if !registry.Revoke(fixture.Call, change.ScopeVersion) {
		t.Fatal("change did not revoke the worker scope")
	}
	if _, err := ledger.Claim(ctx, held, job.TaskID); !errors.Is(err, actions.ErrDenied) {
		t.Fatalf("claim with revoked scope = %v", err)
	}
	renewed := fixture.Scope
	renewed.Version = change.ScopeVersion + 1
	c04Must(t, registry.Bind(fixture.Call, renewed))
	readScope, err := registry.Resolve(fixture.Call, "task.read")
	c04Must(t, err)
	blocked, err := ledger.Get(ctx, readScope, job.TaskID)
	c04Must(t, err)
	if blocked.State != "paused" || blocked.DispatchCount != 0 || blocked.LeaseVersion != 0 {
		t.Fatalf("no evidence of paused, undispatched work: %+v", blocked)
	}

	// The test peer projects A2 evidence into C04. The ledger has no C04 receipt emitter.
	got := c04Receipt{
		c04Target: c04Target{Target: "a2-dispatch", Action: "pause"},
		EventID:   change.EventID, ScopeVersion: change.ScopeVersion, Status: "confirmed",
		ProofRef: "fixture-a2-paused-undispatched",
	}
	for _, step := range fixture.Cleanup.Steps {
		if step.Receipt == got {
			return
		}
	}
	t.Fatalf("A2 cleanup evidence has no matching receipt in the shared replay: %+v", got)
}
