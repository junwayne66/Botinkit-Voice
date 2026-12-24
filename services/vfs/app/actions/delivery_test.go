//go:build cgo

package actions

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/store"
)

func proof(n Envelope, target, state string) Proof {
	return Proof{NotificationID: n.NotificationID, TaskVersion: n.TaskVersion, Target: target, Status: state, ObservedAt: time.Now().UnixMilli(), ProofRef: state + "-proof"}
}

func TestB8DeliveryOrder(t *testing.T) {
	for _, hangFirst := range []bool{true, false} {
		f := setup(t)
		job := f.claimed(t)
		if hangFirst {
			check(t, f.EndCall(ctx, job.CallID))
		}
		completed, e := f.Record(ctx, f.s, receipt(job))
		check(t, e)
		if !hangFirst {
			if _, e := f.NextDelivery(ctx, f.s, job.TaskID); e != ErrPending {
				t.Fatal("notice before hangup", e)
			}
			check(t, f.EndCall(ctx, job.CallID))
		}
		f.restart(t)
		env, e := f.NextDelivery(ctx, f.s, job.TaskID)
		check(t, e)
		if env.TaskVersion != completed.TaskVersion || env.Message != "有一条新消息" || strings.Contains(text(env), job.TaskID) {
			t.Fatal("private message")
		}
		f.restart(t)
		if _, e := f.NextDelivery(ctx, f.s, job.TaskID); e != ErrUnknown {
			t.Fatal("push replay", e)
		}
		p := proof(env, job.Target, "submitted")
		n, e := f.Confirm(ctx, f.s, p)
		check(t, e)
		if n.State != "submitted" || n.DisplayedAt != 0 {
			t.Fatal("ACK treated as display")
		}
		displayed := proof(env, job.Target, "displayed")
		other := f.s
		other.Device = "unbound"
		if _, e = f.Confirm(ctx, other, displayed); e != ErrDenied {
			t.Fatal("unbound display", e)
		}
		displayed.TaskVersion++
		if _, e = f.Confirm(ctx, f.s, displayed); e != ErrDenied {
			t.Fatal("wrong version", e)
		}
		displayed.TaskVersion--
		for _, r := range []Proof{displayed, displayed, p} {
			n, e = f.Confirm(ctx, f.s, r)
			check(t, e)
			if n.State != "displayed" || n.SubmittedAt == 0 || n.DisplayedAt == 0 || n.Attempts != 1 {
				t.Fatal("stale or duplicate evidence", n)
			}
		}
		f.count(t, "a2_outbox", "1")
		f.count(t, "a2_proofs", "2")
	}
}

func TestB8RevocationAndMissingChannel(t *testing.T) {
	for _, target := range []string{"private", ""} {
		f := setup(t)
		f.draft.Target = target
		job := f.claimed(t)
		check(t, f.EndCall(ctx, job.CallID))
		_, e := f.Record(ctx, f.s, receipt(job))
		check(t, e)
		stale := f.s
		stale.Destinations = []string{"reports"}
		if _, e = f.NextDelivery(ctx, stale, job.TaskID); e == nil {
			t.Fatal("unbound push")
		}
		n, e := f.Delivery(ctx, f.s, job.TaskID)
		check(t, e)
		want := "suppressed"
		if target == "" {
			want = "unreachable"
		}
		if n.State != want || n.Attempts != 0 {
			t.Fatal(n)
		}
		if _, e = f.NextDelivery(ctx, f.s, job.TaskID); e == nil {
			t.Fatal("resurrected push")
		}
		done, e := f.Get(ctx, f.s, job.TaskID)
		check(t, e)
		if done.State != "succeeded" {
			t.Fatal("changed task", done)
		}
	}
}

func TestB8BoundedSafeDeliveryRetry(t *testing.T) {
	f := setup(t)
	job := f.claimed(t)
	_, e := f.Record(ctx, f.s, receipt(job))
	check(t, e)
	check(t, f.EndCall(ctx, job.CallID))
	var first Envelope
	for i := 1; i <= 3; i++ {
		env, e := f.NextDelivery(ctx, f.s, job.TaskID)
		check(t, e)
		if i == 1 {
			first = env
		} else if first != env {
			t.Fatal("changed notification key")
		}
		p := proof(env, job.Target, "not_sent")
		p.ProofRef = recordID()
		n, e := f.Confirm(ctx, f.s, p)
		check(t, e)
		if n.Attempts != int64(i) {
			t.Fatal(n.Attempts)
		}
	}
	if _, e = f.NextDelivery(ctx, f.s, job.TaskID); e != ErrPending {
		t.Fatal("unbounded push")
	}
}

func runWorkers(t *testing.T, f *fixture, h Handlers) func() {
	t.Helper()
	if h.Resolve == nil {
		h.Resolve = func(call, action string) (access.Scope, error) {
			if call != f.draft.CallID {
				return access.Scope{}, access.ErrDenied
			}
			return f.s, f.s.Require(action)
		}
	}
	service, cancel := context.WithCancel(ctx)
	stopped := make(chan error, 1)
	go func() { stopped <- f.Run(service, h) }()
	return func() {
		cancel()
		select {
		case err := <-stopped:
			if !errors.Is(err, context.Canceled) {
				t.Fatal("scheduler", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("scheduler did not stop")
		}
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("state did not converge")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWorkerRecoveryNoRepeat(t *testing.T) {
	f := setup(t)
	job := f.accepted(t)
	// Simulate a lost in-memory wake and startup before the first dispatch.
	f.restart(t)
	var calls, looks, sends, confirms atomic.Int32
	h := Handlers{
		Invoke: func(c context.Context, s access.Scope, t Task) (Receipt, error) {
			calls.Add(1)
			return Receipt{}, context.DeadlineExceeded
		},
		Send: func(c context.Context, s access.Scope, target string, n Envelope) (Proof, error) {
			sends.Add(1)
			return Proof{}, context.DeadlineExceeded
		},
	}
	stop := runWorkers(t, f, h)
	waitFor(t, func() bool { q, e := f.Get(ctx, f.s, job.TaskID); return e == nil && q.State == "reconciling" })
	stop()
	f.restart(t)
	check(t, f.EndCall(ctx, job.CallID))
	h.Lookup = func(c context.Context, s access.Scope, t Task) (Receipt, error) {
		looks.Add(1)
		if t.OperationID != job.OperationID || t.IdempotencyKey != job.IdempotencyKey {
			return Receipt{}, ErrConflict
		}
		return receipt(t), nil
	}
	stop = runWorkers(t, f, h)
	waitFor(t, func() bool { return sends.Load() == 1 })
	stop()
	f.restart(t)
	h.LookupDelivery = func(c context.Context, s access.Scope, target string, n Envelope) (Proof, error) {
		confirms.Add(1)
		return proof(n, target, "displayed"), nil
	}
	stop = runWorkers(t, f, h)
	waitFor(t, func() bool { n, e := f.Delivery(ctx, f.s, job.TaskID); return e == nil && n.State == "displayed" })
	stop()
	if calls.Load() != 1 || looks.Load() != 1 || sends.Load() != 1 || confirms.Load() != 1 {
		t.Fatal(calls.Load(), looks.Load(), sends.Load(), confirms.Load())
	}
	f.count(t, "a2_facts", "1")
	f.count(t, "a2_outbox", "1")
}

func TestLateReceiptWinsCancel(t *testing.T) {
	f := setup(t)
	job := f.accepted(t)
	called, release := make(chan struct{}), make(chan struct{})
	stop := runWorkers(t, f, Handlers{
		Invoke: func(c context.Context, s access.Scope, task Task) (Receipt, error) {
			close(called)
			select {
			case <-c.Done():
				return Receipt{}, c.Err()
			case <-release:
			}
			r := receipt(task)
			r.BusinessVersion = 2
			return r, nil
		},
		Cancel: func(c context.Context, s access.Scope, task Task) (Receipt, error) {
			r := receipt(task)
			r.Status = "cancel_requested"
			r.Report = nil
			r.ReceiptID = "cancel-ack"
			return r, nil
		},
	})
	defer stop()
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("not invoked")
	}
	check(t, f.EndCall(ctx, job.CallID))
	_, e := f.Cancel(ctx, f.s, job.TaskID)
	check(t, e)
	waitFor(t, func() bool {
		q, e := f.Get(ctx, f.s, job.TaskID)
		return e == nil && q.State == "cancel_requested" && q.BusinessVersion == 1
	})
	close(release)
	waitFor(t, func() bool {
		q, e := f.Get(ctx, f.s, job.TaskID)
		return e == nil && q.State == "succeeded" && q.CancelRequested && q.DispatchCount == 1
	})
}

func TestExpiredClaimDoesNotAuthorizeInvoke(t *testing.T) {
	f := setup(t)
	job := f.claimed(t)
	check(t, f.db.Write(ctx, func(tx *store.Tx) error {
		_, e := tx.Exec("UPDATE a2_tasks SET due=0 WHERE id=?", job.TaskID)
		return e
	}))
	if _, e := f.Claim(ctx, f.s, job.TaskID); e != ErrUnknown {
		t.Fatal(e)
	}
	q, e := f.Get(ctx, f.s, job.TaskID)
	check(t, e)
	if q.State != "reconciling" || q.DispatchCount != 1 {
		t.Fatal(q)
	}
}
