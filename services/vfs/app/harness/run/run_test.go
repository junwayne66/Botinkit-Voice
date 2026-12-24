//go:build cgo

package run

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/store"
)

type fixture struct {
	ctx      context.Context
	path     string
	db       *store.DB
	ledger   *actions.Ledger
	scope    access.Scope
	registry *access.Registry
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		ctx: context.Background(), path: filepath.Join(t.TempDir(), "run.db"),
		scope: access.Scope{
			Subject: "synthetic-owner", Workspace: "synthetic-space", Device: "inbox", Purpose: "reports",
			Version: 1, Verified: true, Private: true, ExpiresAt: time.Now().Add(time.Hour),
			Actions: []string{"task.propose", "task.approve", "task.execute", "task.cancel", "task.read", "notify.send"},
			Sources: []string{"sample@1"}, Destinations: []string{"reports"},
		},
		registry: access.NewRegistry(),
	}
	must(t, f.registry.Bind("synthetic-call", f.scope))
	f.open(t, true)
	t.Cleanup(func() { must(t, f.db.Close()) })
	return f
}

func (f *fixture) open(t *testing.T, create bool) {
	t.Helper()
	var err error
	f.db, err = store.Open(f.path, create)
	must(t, err)
	f.ledger, err = actions.New(f.db)
	must(t, err)
}

func (f *fixture) reopen(t *testing.T) {
	t.Helper()
	must(t, f.db.Close())
	f.open(t, false)
}

func draft(intent string) actions.Draft {
	return actions.Draft{
		CallID: "synthetic-call", IntentID: intent, TurnID: "turn-1", Revision: 1,
		ToolRef: "report@1", Contract: strings.Repeat("a", 64), Args: map[string]string{"quarter": "Q1"},
		Sources: []string{"sample@1"}, Destination: "reports", Target: "inbox",
	}
}

func (f *fixture) approval(t *testing.T, d actions.Draft) actions.Approval {
	t.Helper()
	p, err := f.ledger.Propose(f.ctx, f.scope, d)
	must(t, err)
	return actions.Approval{
		ProposalID: p.ProposalID, IntentRevision: p.IntentRevision, Revision: p.Revision,
		ArgsDigest: p.ArgsDigest, Contract: p.Contract, Device: f.scope.Device, ScopeVersion: f.scope.Version,
		ExpiresAt: f.scope.ExpiresAt.UnixMilli(), ContinueAfterCall: true,
	}
}

func (f *fixture) submit(t *testing.T, d actions.Draft) actions.Task {
	t.Helper()
	j, err := f.ledger.Submit(f.ctx, f.scope, f.approval(t, d))
	must(t, err)
	return j
}

func (f *fixture) start(t *testing.T, bind func(context.Context, access.Scope, actions.Task, Method) (Binding, error)) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	ledger := f.ledger
	go func() { done <- Run(ctx, ledger, Ports{ResolveScope: f.registry.Resolve, BindTool: bind}) }()
	stop := sync.OnceFunc(func() {
		cancel()
		if err := receive(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("worker stopped with %v", err)
		}
	})
	t.Cleanup(stop)
	return stop
}

func (f *fixture) await(t *testing.T, id string, ready func(actions.Task) bool) actions.Task {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		job, err := f.ledger.Get(f.ctx, f.scope, id)
		must(t, err)
		if ready(job) {
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("unexpected task state %s, version %d, business version %d", job.State, job.TaskVersion, job.BusinessVersion)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(4 * time.Second):
		t.Fatal("worker event timed out")
		var zero T
		return zero
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func bind(job actions.Task, op actions.Operation) Binding {
	return Binding{ToolRef: job.ToolRef, Contract: job.Contract, Timeout: 3 * time.Second, Operation: op}
}

func result(job actions.Task, status string, version int64) actions.Receipt {
	return actions.Receipt{
		TaskID: job.TaskID, StepID: job.StepID, OperationID: job.OperationID, IdempotencyKey: job.IdempotencyKey,
		ReceiptID: fmt.Sprintf("%s-%s-%d", job.OperationID, status, version), Provider: job.ToolRef,
		Revision: job.Revision, BusinessVersion: version, Status: status, ProofRef: "synthetic-evidence",
	}
}

func success(job actions.Task, scope access.Scope, version int64) actions.Receipt {
	r := result(job, "succeeded", version)
	r.Report = &actions.ReportRef{
		ReportID: "synthetic-report", OperationID: job.OperationID, Subject: scope.Subject, Workspace: scope.Workspace,
		Version: 1, Digest: strings.Repeat("b", 64), Size: 8, Location: "synthetic-location", Verified: true,
	}
	return r
}

func sameKeys(t *testing.T, accepted, actual actions.Task) {
	t.Helper()
	if accepted.TaskID != actual.TaskID || accepted.StepID != actual.StepID || accepted.OperationID != actual.OperationID || accepted.IdempotencyKey != actual.IdempotencyKey {
		t.Errorf("task, step or operation keys changed on recovery")
	}
}

func TestT034BoundedQueueAndColdScan(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 128; i++ {
		f.submit(t, draft(fmt.Sprintf("intent-%d", i)))
	}
	overflow := f.approval(t, draft("overflow"))
	if _, err := f.ledger.Submit(f.ctx, f.scope, overflow); !errors.Is(err, actions.ErrBusy) {
		t.Fatalf("overflow submission = %v", err)
	}
	f.reopen(t)
	started := make(chan actions.Task, 128)
	release := make(chan struct{}, 1)
	stop := f.start(t, func(_ context.Context, _ access.Scope, job actions.Task, method Method) (Binding, error) {
		if method != Invoke {
			return Binding{}, nil
		}
		return bind(job, func(ctx context.Context, _ access.Scope, job actions.Task) (actions.Receipt, error) {
			started <- job
			select {
			case <-ctx.Done():
				return actions.Receipt{}, ctx.Err()
			case <-release:
				return result(job, "failed", 1), nil
			}
		}), nil
	})
	first, second := receive(t, started), receive(t, started)
	select {
	case unexpected := <-started:
		t.Fatalf("third invocation while two worker slots are held: %s", unexpected.TaskID)
	case <-time.After(30 * time.Millisecond):
	}
	release <- struct{}{}
	third := receive(t, started)
	stop()
	if first.TaskID == second.TaskID || third.TaskID == first.TaskID || third.TaskID == second.TaskID || third.LeaseVersion != 1 {
		t.Fatal("a worker slot did not take a distinct first lease")
	}
}

func TestT034CorrectionBeforeApproval(t *testing.T) {
	f := newFixture(t)
	d := draft("corrected")
	old := f.approval(t, d)
	d.BaseRevision, d.TurnID, d.Args["quarter"] = old.IntentRevision, "turn-2", "Q2"
	latest := f.approval(t, d)
	if _, err := f.ledger.Submit(f.ctx, f.scope, old); !errors.Is(err, actions.ErrConflict) {
		t.Fatalf("old approval after correction = %v", err)
	}
	job, err := f.ledger.Submit(f.ctx, f.scope, latest)
	must(t, err)
	var invoked atomic.Int32
	f.start(t, func(_ context.Context, _ access.Scope, job actions.Task, method Method) (Binding, error) {
		if method != Invoke {
			return Binding{}, nil
		}
		return bind(job, func(_ context.Context, s access.Scope, job actions.Task) (actions.Receipt, error) {
			invoked.Add(1)
			if job.ProposalID != latest.ProposalID || job.Args["quarter"] != "Q2" || job.TurnID != "turn-2" {
				t.Error("invoke received stale approval or arguments")
			}
			return success(job, s, 1), nil
		}), nil
	})
	f.await(t, job.TaskID, func(j actions.Task) bool { return j.State == "succeeded" })
	if invoked.Load() != 1 {
		t.Fatalf("invoke count = %d", invoked.Load())
	}
}

func TestT034DispatchReview(t *testing.T) {
	for _, change := range []string{"contract", "revocation", "cancel", "expired_lease", "elapsed_without_scan", "expired_approval"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture(t)
			job := f.submit(t, draft(change))
			scope, err := f.registry.Resolve(job.CallID, "task.execute")
			must(t, err)
			lease, err := f.ledger.Claim(f.ctx, scope, job.TaskID)
			must(t, err)
			sameKeys(t, job, lease)
			if lease.State != "dispatched" || lease.LeaseVersion != 1 {
				t.Fatalf("missing persisted claim: %+v", lease)
			}
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			bound := make(chan struct{})
			resume := make(chan struct{})
			var invoked atomic.Int32
			ports := Ports{ResolveScope: f.registry.Resolve, BindTool: func(ctx context.Context, _ access.Scope, task actions.Task, _ Method) (Binding, error) {
				close(bound)
				select {
				case <-resume:
				case <-ctx.Done():
					return Binding{}, ctx.Err()
				}
				b := bind(task, func(_ context.Context, _ access.Scope, task actions.Task) (actions.Receipt, error) {
					invoked.Add(1)
					return result(task, "failed", 1), nil
				})
				if change == "contract" {
					b.Contract = strings.Repeat("c", 64)
				}
				return b, nil
			}}
			done := make(chan error, 1)
			go func() {
				_, err := ports.operation(f.ledger, Invoke)(ctx, scope, lease)
				done <- err
			}()
			receive(t, bound)
			want := actions.ErrDenied
			switch change {
			case "revocation":
				if !f.registry.Revoke(job.CallID, 2) {
					t.Fatal("fixture grant stayed active")
				}
			case "cancel":
				_, err := f.ledger.Cancel(f.ctx, f.scope, job.TaskID)
				must(t, err)
				want = actions.ErrPending
			case "expired_approval":
				must(t, f.db.Write(f.ctx, func(tx *store.Tx) error {
					_, err := tx.Exec("UPDATE a2_tasks SET approval=json_set(approval,'$.expires_at',1) WHERE id=?", job.TaskID)
					return err
				}))
			case "expired_lease", "elapsed_without_scan":
				// Advance the due time on this temporary fixture without waiting 30 seconds.
				must(t, f.db.Write(f.ctx, func(tx *store.Tx) error {
					_, err := tx.Exec("UPDATE a2_tasks SET due=0 WHERE id=?", job.TaskID)
					return err
				}))
				if change == "elapsed_without_scan" {
					want = actions.ErrPending
					break
				}
				if _, err := f.ledger.Claim(f.ctx, f.scope, job.TaskID); !errors.Is(err, actions.ErrUnknown) {
					t.Fatalf("expired claim = %v", err)
				}
				want = actions.ErrPending
			}
			close(resume)
			if err := receive(t, done); !errors.Is(err, want) {
				t.Fatalf("dispatch review = %v, want %v", err, want)
			}
			if invoked.Load() != 0 {
				t.Fatalf("stale claim invoked the adapter %d times", invoked.Load())
			}
		})
	}
}

func TestT034LookupOnlyAfterRestart(t *testing.T) {
	for _, outcome := range []string{"succeeded", "result-unknown", "not_executed"} {
		t.Run(outcome, func(t *testing.T) {
			f := newFixture(t)
			job := f.submit(t, draft(outcome))
			var invoked atomic.Int32
			var evidence actions.Receipt
			if outcome == "result-unknown" {
				// Crash after persisting possible dispatch, before reaching the adapter.
				_, err := f.ledger.Claim(f.ctx, f.scope, job.TaskID)
				must(t, err)
			} else {
				stop := f.start(t, func(_ context.Context, _ access.Scope, task actions.Task, method Method) (Binding, error) {
					if method != Invoke {
						return Binding{}, nil
					}
					return bind(task, func(_ context.Context, s access.Scope, task actions.Task) (actions.Receipt, error) {
						sameKeys(t, job, task)
						invoked.Add(1)
						if outcome == "succeeded" {
							evidence = success(task, s, 1)
							return actions.Receipt{}, context.DeadlineExceeded
						}
						return actions.Receipt{}, errors.New("synthetic CodeHeaderMismatch")
					}), nil
				})
				f.await(t, job.TaskID, func(j actions.Task) bool { return j.State == "reconciling" })
				stop()
			}
			before := invoked.Load()
			f.reopen(t)
			must(t, f.ledger.EndCall(f.ctx, job.CallID))
			looked := make(chan struct{}, 1)
			stop := f.start(t, func(_ context.Context, _ access.Scope, task actions.Task, method Method) (Binding, error) {
				return bind(task, func(_ context.Context, _ access.Scope, task actions.Task) (actions.Receipt, error) {
					sameKeys(t, job, task)
					if method != Lookup {
						invoked.Add(1)
						t.Errorf("recovery selected %s", method)
						return actions.Receipt{}, actions.ErrUnknown
					}
					looked <- struct{}{}
					if outcome == "succeeded" {
						return evidence, nil
					}
					return result(task, outcome, 1), nil
				}), nil
			})
			receive(t, looked)
			switch outcome {
			case "succeeded":
				f.await(t, job.TaskID, func(j actions.Task) bool { return j.State == "succeeded" })
			case "result-unknown":
				f.await(t, job.TaskID, func(j actions.Task) bool { return j.State == "reconciling" && j.BusinessVersion == 1 })
			case "not_executed":
				// Keep the worker alive through its next polling cycle. A rearmed row would be invoked.
				time.Sleep(1100 * time.Millisecond)
			}
			stop()
			got, err := f.ledger.Get(f.ctx, f.scope, job.TaskID)
			must(t, err)
			if got.DispatchCount != 1 || invoked.Load() != before {
				t.Fatalf("recovery reissued work: state=%s dispatches=%d calls=%d", got.State, got.DispatchCount, invoked.Load())
			}
			if outcome == "not_executed" && (got.State != "reconciling" || got.BusinessVersion != 0) {
				t.Fatalf("proof was allowed to rearm the task: %+v", got)
			}
			if outcome == "succeeded" {
				f.reopen(t)
				assertReplay(t, f, got, evidence)
			}
		})
	}
}

func TestT034CancelAcknowledgmentAndLateSuccess(t *testing.T) {
	f := newFixture(t)
	job := f.submit(t, draft("in-flight"))
	started, finish := make(chan actions.Task, 1), make(chan struct{})
	f.start(t, func(_ context.Context, _ access.Scope, task actions.Task, method Method) (Binding, error) {
		return bind(task, func(ctx context.Context, s access.Scope, task actions.Task) (actions.Receipt, error) {
			sameKeys(t, job, task)
			switch method {
			case Invoke:
				started <- task
				select {
				case <-finish:
					return success(task, s, 2), nil
				case <-ctx.Done():
					return actions.Receipt{}, ctx.Err()
				}
			case Cancel:
				return result(task, "cancel_requested", 1), nil
			default:
				return actions.Receipt{}, actions.ErrUnknown
			}
		}), nil
	})
	receive(t, started)
	_, err := f.ledger.Cancel(f.ctx, f.scope, job.TaskID)
	must(t, err)
	f.await(t, job.TaskID, func(j actions.Task) bool { return j.State == "cancel_requested" && j.BusinessVersion == 1 })
	close(finish)
	got := f.await(t, job.TaskID, func(j actions.Task) bool { return j.State == "succeeded" })
	if !got.CancelRequested || got.DispatchCount != 1 || got.BusinessVersion != 2 {
		t.Fatalf("cancellation obscured the real outcome: %+v", got)
	}
}

func TestT034UnsupportedCancelUsesLookup(t *testing.T) {
	f := newFixture(t)
	job := f.submit(t, draft("unsupported-cancel"))
	_, err := f.ledger.Claim(f.ctx, f.scope, job.TaskID)
	must(t, err)
	_, err = f.ledger.Cancel(f.ctx, f.scope, job.TaskID)
	must(t, err)
	f.start(t, func(_ context.Context, _ access.Scope, task actions.Task, method Method) (Binding, error) {
		switch method {
		case Cancel:
			return Binding{}, nil
		case Lookup:
			return bind(task, func(_ context.Context, scope access.Scope, task actions.Task) (actions.Receipt, error) {
				sameKeys(t, job, task)
				return success(task, scope, 1), nil
			}), nil
		default:
			t.Errorf("unexpected method %s after cancel", method)
			return Binding{}, actions.ErrUnknown
		}
	})
	got := f.await(t, job.TaskID, func(j actions.Task) bool { return j.State == "succeeded" })
	if !got.CancelRequested || got.DispatchCount != 1 {
		t.Fatalf("lookup lost the recorded cancellation request or dispatch: %+v", got)
	}
}

func assertReplay(t *testing.T, f *fixture, terminal actions.Task, receipt actions.Receipt) {
	t.Helper()
	for _, id := range []string{receipt.ReceiptID, "duplicate-from-recovery"} {
		receipt.ReceiptID = id
		got, err := f.ledger.Record(f.ctx, f.scope, receipt)
		must(t, err)
		if got.State != "succeeded" || got.TaskVersion != terminal.TaskVersion || got.BusinessVersion != 1 {
			t.Fatalf("replay changed terminal state: %+v", got)
		}
	}
	notice, err := f.ledger.Delivery(f.ctx, f.scope, terminal.TaskID)
	must(t, err)
	if notice.State != "pending" || notice.TaskVersion != terminal.TaskVersion || notice.Attempts != 0 {
		t.Fatalf("outbox changed after replay: %+v", notice)
	}
	must(t, f.db.Read(f.ctx, func(tx *store.Tx) error {
		rows, err := tx.Query(`SELECT (SELECT count(*) FROM a2_facts WHERE operation=?),
			(SELECT count(*) FROM a2_outbox WHERE task=?)`, terminal.OperationID, terminal.TaskID)
		if err == nil && (rows[0][0] != "1" || rows[0][1] != "1") {
			t.Errorf("terminal facts and outbox rows = %v", rows)
		}
		return err
	}))
}
