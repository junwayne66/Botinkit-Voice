// Package delivery adapts the ledger outbox to a trusted, controlled receiver.
package delivery

import (
	"context"
	"errors"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/store"
	"vfs.local/server/app/tools"
)

// Receiver gets only the bound target and the public C08 envelope. The
// receiver deduplicates displays by target and notification ID. Lookup reads
// the original key. A not_sent proof must establish absence of an effect for
// the current attempt and have its own observation ID.
type Receiver interface {
	Send(context.Context, string, actions.Envelope) (actions.Proof, error)
	Lookup(context.Context, string, actions.Envelope) (actions.Proof, error)
}

type Adapter struct {
	db       *store.DB
	ledger   *actions.Ledger
	reports  *tools.Reports
	receiver Receiver
	dispatch chan struct{}
}

func New(db *store.DB, ledger *actions.Ledger, reports *tools.Reports, receiver Receiver) (*Adapter, error) {
	if db == nil || ledger == nil || reports == nil || receiver == nil {
		return nil, actions.ErrInvalid
	}
	err := db.Write(context.Background(), func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS a4_entries (
			notice TEXT PRIMARY KEY, target TEXT NOT NULL, task TEXT NOT NULL,
			clicked_at INTEGER NOT NULL DEFAULT 0, reopened_at INTEGER NOT NULL DEFAULT 0)`)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &Adapter{db: db, ledger: ledger, reports: reports, receiver: receiver, dispatch: make(chan struct{}, 1)}, nil
}

// Deliver advances one outbox item. The host supplies a fresh scope for the
// receiving device and uses one adapter as the dispatch lane for this outbox.
func (a *Adapter) Deliver(ctx context.Context, s access.Scope, taskID string) (actions.Notification, error) {
	// Lookup must not interpret an in-process send as absent before it finishes.
	select {
	case a.dispatch <- struct{}{}:
	case <-ctx.Done():
		return actions.Notification{}, ctx.Err()
	}
	defer func() { <-a.dispatch }()
	if err := ctx.Err(); err != nil {
		return actions.Notification{}, err
	}

	n, err := a.ledger.Delivery(ctx, s, taskID)
	if errors.Is(err, actions.ErrDenied) {
		return actions.Notification{}, a.suppress(ctx, s, taskID)
	}
	if err != nil {
		return actions.Notification{}, err
	}
	switch n.State {
	case "pending":
		return a.send(ctx, s, n)
	case "unknown":
		return a.reconcile(ctx, s, n)
	default:
		return n, nil
	}
}

func (a *Adapter) send(ctx context.Context, s access.Scope, n actions.Notification) (actions.Notification, error) {
	if !receiverBound(s, n.Target) || s.Require("notify.send") != nil {
		return actions.Notification{}, a.suppress(ctx, s, n.TaskID)
	}
	if _, err := a.reports.Reopen(ctx, a.ledger, s, n.TaskID); err != nil {
		if ctx.Err() != nil {
			return actions.Notification{}, ctx.Err()
		}
		if errors.Is(err, tools.ErrEvidence) || errors.Is(err, actions.ErrDenied) || errors.Is(err, access.ErrDenied) {
			return actions.Notification{}, a.suppress(ctx, s, n.TaskID)
		}
		return actions.Notification{}, err
	}
	// The click locator must survive a crash or lost ACK after sending.
	if err := a.db.Write(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("INSERT INTO a4_entries(notice,target,task) VALUES(?,?,?) ON CONFLICT(notice) DO NOTHING", n.NotificationID, n.Target, n.TaskID)
		return err
	}); err != nil {
		return actions.Notification{}, err
	}
	env, err := a.ledger.NextDelivery(ctx, s, n.TaskID)
	if err != nil {
		return actions.Notification{}, err
	}
	p, err := a.receiver.Send(ctx, n.Target, env)
	if err != nil {
		return actions.Notification{}, actions.ErrUnknown
	}
	switch p.Status {
	case "submitted", "unreachable", "unknown":
		return a.confirm(ctx, s, n, p)
	default:
		return actions.Notification{}, actions.ErrUnknown
	}
}

func (a *Adapter) reconcile(ctx context.Context, s access.Scope, n actions.Notification) (actions.Notification, error) {
	if !receiverBound(s, n.Target) || s.Require("notify.send") != nil {
		return actions.Notification{}, actions.ErrDenied
	}
	env := actions.Envelope{NotificationID: n.NotificationID, TaskVersion: n.TaskVersion, Message: "有一条新消息"}
	p, err := a.receiver.Lookup(ctx, n.Target, env)
	if err != nil {
		return actions.Notification{}, actions.ErrUnknown
	}
	return a.confirm(ctx, s, n, p)
}

func (a *Adapter) confirm(ctx context.Context, s access.Scope, n actions.Notification, p actions.Proof) (actions.Notification, error) {
	if p.NotificationID != n.NotificationID || p.TaskVersion != n.TaskVersion || p.Target != n.Target {
		return actions.Notification{}, actions.ErrUnknown
	}
	confirmed, err := a.ledger.Confirm(ctx, s, p)
	if errors.Is(err, actions.ErrInvalid) || errors.Is(err, actions.ErrConflict) {
		return actions.Notification{}, actions.ErrUnknown
	}
	return confirmed, err
}

func (a *Adapter) suppress(ctx context.Context, s access.Scope, taskID string) error {
	// Permanent suppression requires a private scope with task.read.
	if !s.Private || s.Require("task.read") != nil {
		return actions.ErrDenied
	}
	// ErrDenied is the caller's access result, not a delivery state.
	// Unknown stays due for authorized lookup; never reveal its state here.
	// NextDelivery owns the pending-to-suppressed transition. Preserve the
	// trusted owner identity while withholding dispatch authorization.
	s.Actions = nil
	_, err := a.ledger.NextDelivery(ctx, s, taskID)
	if err == nil || errors.Is(err, actions.ErrDenied) || errors.Is(err, actions.ErrPending) || errors.Is(err, actions.ErrUnknown) {
		return actions.ErrDenied
	}
	return err
}

func receiverBound(s access.Scope, target string) bool {
	return s.Private && s.Device == target && s.AllowsDestination(target)
}

// RecordDisplay accepts independent evidence from the controlled receiver.
// The ledger deduplicates evidence and preserves the first display timestamp.
func (a *Adapter) RecordDisplay(ctx context.Context, s access.Scope, p actions.Proof) (actions.Notification, error) {
	if p.Status != "displayed" {
		return actions.Notification{}, actions.ErrInvalid
	}
	if !receiverBound(s, p.Target) {
		return actions.Notification{}, actions.ErrDenied
	}
	if _, err := a.taskForNotice(ctx, p.NotificationID, s.Device); err != nil {
		return actions.Notification{}, err
	}
	return a.ledger.Confirm(ctx, s, p)
}
