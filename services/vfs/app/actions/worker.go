package actions

import (
	"context"
	"errors"
	"sync"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/store"
)

type Operation func(context.Context, access.Scope, Task) (Receipt, error)
type Channel func(context.Context, access.Scope, string, Envelope) (Proof, error)
type DeliveryOperation func(context.Context, access.Scope, string) (Notification, error)

// Resolve comes from the trusted authorization source. Invoke may cause an
// effect. Lookup and LookupDelivery must only read the outcome of an old key.
// Deliver handles pending and unknown notices using the ledger transitions.
// It replaces Send and LookupDelivery for the delivery lane.
// Adapters must respect context cancellation and verify authoritative evidence.
type Handlers struct {
	Resolve                func(callID, action string) (access.Scope, error)
	Invoke, Lookup, Cancel Operation
	Send, LookupDelivery   Channel
	Deliver                DeliveryOperation
}

// Run belongs to the service context. Separate bounded task and notification
// lanes compete for due rows, not for media slots. Signals only coalesce wakeups.
func (l *Ledger) Run(ctx context.Context, h Handlers) error {
	legacyDelivery := h.Send != nil || h.LookupDelivery != nil
	if h.Resolve == nil || h.Deliver != nil && legacyDelivery {
		return ErrInvalid
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for _, delivery := range []bool{false, true} {
		if delivery && h.Deliver == nil && !legacyDelivery || !delivery && h.Invoke == nil && h.Lookup == nil && h.Cancel == nil {
			continue
		}
		slots := 2
		if delivery && h.Deliver != nil {
			slots = 1
		}
		for i := 0; i < slots; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := l.worker(ctx, h, delivery); err != nil && ctx.Err() == nil {
					errs <- err
					stop()
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		return err
	}
	return ctx.Err()
}

func (l *Ledger) worker(ctx context.Context, h Handlers, delivery bool) error {
	wake := l.jobs
	if delivery {
		wake = l.sends
	}
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	for ctx.Err() == nil {
		next, err := l.reserve(ctx, delivery)
		if err != nil {
			return err
		}
		if next.id == "" {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-poll.C:
			case <-wake:
			}
			continue
		}
		// Let another slot pick the following ID while this adapter is blocked.
		signal(wake)
		if e := l.process(ctx, h, next, delivery); errors.Is(e, ErrStorage) {
			return e
		}
	}
	return ctx.Err()
}

// Reservations only move a scan cursor, never grant the right to invoke.
type work struct{ id, call, state string }

func (l *Ledger) reserve(ctx context.Context, delivery bool) (work, error) {
	q := `SELECT t.id,p.call_id,t.state FROM a2_tasks t JOIN a2_proposals p ON p.id=t.proposal
 WHERE t.state IN ('accepted','dispatched','running','cancel_requested','reconciling') AND t.due<=? ORDER BY t.due,t.id LIMIT 1`
	update := "UPDATE a2_tasks SET due=? WHERE id=?"
	if delivery {
		q = `SELECT o.task,p.call_id,o.state FROM a2_outbox o JOIN a2_tasks t ON t.id=o.task JOIN a2_proposals p ON p.id=t.proposal
 WHERE o.state IN ('pending','unknown') AND o.due<=? ORDER BY o.due,o.id LIMIT 1`
		update = "UPDATE a2_outbox SET due=? WHERE task=?"
	}
	var w work
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		now := time.Now()
		rows, e := tx.Query(q, now.UnixMilli())
		if e != nil || len(rows) == 0 {
			return e
		}
		w = work{id: rows[0][0], call: rows[0][1], state: rows[0][2]}
		_, e = tx.Exec(update, now.Add(lease).UnixMilli(), w.id)
		return e
	})
	return w, publicError(err)
}

func (l *Ledger) process(ctx context.Context, h Handlers, w work, delivery bool) error {
	action := "task.execute"
	if delivery {
		action = "notify.send"
	}
	s, err := h.Resolve(w.call, action)
	if err != nil {
		// A missing binding on cold start can be temporary. Do not infer another
		// user or endpoint and do not reuse any previously persisted identity.
		return ErrDenied
	}
	if delivery {
		return l.send(ctx, h, w, s)
	}
	var t Task
	var op Operation
	if w.state == "accepted" {
		if h.Invoke == nil {
			return ErrPending
		}
		t, err = l.Claim(ctx, s, w.id)
		op = h.Invoke
	} else {
		op = h.Lookup
		err = l.db.Write(ctx, func(tx *store.Tx) error {
			j, e := loadJob(tx, s, w.id)
			if e != nil {
				return e
			}
			if !j.authorized(s, time.Now().UnixMilli()) {
				return ErrDenied
			}
			if j.State != w.state {
				return ErrPending
			}
			t = j.Task
			if t.State == "dispatched" || t.State == "running" {
				t.State = "reconciling"
				return saveTask(tx, &t, j.due)
			}
			if t.State == "cancel_requested" && h.Cancel != nil {
				n, e := tx.Exec("UPDATE a2_tasks SET cancel_sent=1 WHERE id=? AND cancel_sent=0", t.TaskID)
				if e != nil {
					return e
				}
				if n == 1 {
					op = h.Cancel
				}
			}
			return nil
		})
	}
	if err != nil {
		return publicError(err)
	}
	if op == nil {
		return ErrPending
	}
	req, cancel := context.WithTimeout(ctx, lease)
	r, err := op(req, s, t)
	cancel()
	if err != nil || r.TaskID != t.TaskID {
		return l.uncertain(ctx, t)
	}
	_, err = l.Record(ctx, s, r)
	if err == ErrInvalid {
		return l.uncertain(ctx, t)
	}
	return err
}

// A lost ACK is an observation gap, not a provider-authored business version.
func (l *Ledger) uncertain(ctx context.Context, t Task) error {
	if t.State != "dispatched" {
		return ErrUnknown
	}
	return publicError(l.db.Write(ctx, func(tx *store.Tx) error {
		t.State = "reconciling"
		return saveTask(tx, &t, 0)
	}))
}

func (l *Ledger) send(ctx context.Context, h Handlers, w work, s access.Scope) error {
	if h.Deliver != nil {
		req, cancel := context.WithTimeout(ctx, lease)
		defer cancel()
		_, err := h.Deliver(req, s, w.id)
		return err
	}
	var n Notification
	err := l.db.Read(ctx, func(tx *store.Tx) error {
		j, e := loadJob(tx, s, w.id)
		if e != nil {
			return e
		}
		if w.state == "unknown" && !canSend(s, j) {
			return ErrDenied
		}
		n, e = noticeFor(tx, w.id)
		if e == nil && n.State != w.state {
			return ErrPending
		}
		return e
	})
	if err != nil {
		return publicError(err)
	}
	op := h.LookupDelivery
	env := Envelope{NotificationID: n.NotificationID, TaskVersion: n.TaskVersion, Message: "有一条新消息"}
	if w.state == "pending" {
		op = h.Send
		if op == nil {
			return ErrPending
		}
		env, err = l.NextDelivery(ctx, s, w.id)
		if err != nil {
			return err
		}
	}
	if op == nil {
		return ErrUnknown
	}
	req, cancel := context.WithTimeout(ctx, lease)
	p, e := op(req, s, n.Target, env)
	cancel()
	if e != nil || p.NotificationID != n.NotificationID {
		return ErrUnknown
	}
	_, err = l.Confirm(ctx, s, p)
	return err
}
