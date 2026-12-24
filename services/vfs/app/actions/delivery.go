package actions

import (
	"context"
	"encoding/json"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/store"
)

func destinationState(target string) string {
	if target == "" {
		return "unreachable"
	}
	return "pending"
}

// enqueue and EndCall run on the same writer. Exactly one observes the other.
func enqueue(tx *store.Tx, t Task) error {
	rows, e := tx.Query("SELECT state FROM a2_calls WHERE id=?", t.CallID)
	if e != nil {
		return e
	}
	if len(rows) != 1 {
		return ErrStorage
	}
	n := Notification{NotificationID: recordID(), TaskID: t.TaskID, TaskVersion: t.TaskVersion, Target: t.Target, State: "pending_decision"}
	if rows[0][0] == "ended" {
		n.State = destinationState(n.Target)
	}
	_, e = tx.Exec("INSERT INTO a2_outbox(id,task,state,due,body) VALUES(?,?,?,0,?)", n.NotificationID, n.TaskID, n.State, text(n))
	return e
}

func saveNotice(tx *store.Tx, n Notification, due int64) error {
	count, e := tx.Exec("UPDATE a2_outbox SET state=?,body=?,due=? WHERE id=?", n.State, text(n), due, n.NotificationID)
	if e != nil {
		return e
	}
	if count != 1 {
		return ErrStorage
	}
	return nil
}

func noticeFor(tx *store.Tx, taskID string) (Notification, error) {
	rows, e := tx.Query("SELECT body FROM a2_outbox WHERE task=?", taskID)
	if e != nil {
		return Notification{}, e
	}
	if len(rows) == 0 {
		return Notification{}, ErrPending
	}
	var n Notification
	if json.Unmarshal([]byte(rows[0][0]), &n) != nil {
		return Notification{}, ErrStorage
	}
	return n, nil
}

func (l *Ledger) Delivery(ctx context.Context, s access.Scope, id string) (Notification, error) {
	var n Notification
	e := l.db.Read(ctx, func(tx *store.Tx) error {
		if s.Require("task.read") != nil || !s.Private {
			return ErrDenied
		}
		j, e := loadJob(tx, s, id)
		if e != nil {
			return e
		}
		if !allowed(s, j.Draft) {
			return ErrDenied
		}
		n, e = noticeFor(tx, id)
		return e
	})
	if e != nil {
		return Notification{}, publicError(e)
	}
	return n, nil
}

func canSend(s access.Scope, j job) bool {
	return s.Require("notify.send") == nil && allowed(s, j.Draft) && j.Target != "" && s.AllowsDestination(j.Target)
}

// NextDelivery commits a possibly-sent marker before releasing an envelope.
// A crash either leaves the item pending or forces lookup with the original ID.
func (l *Ledger) NextDelivery(ctx context.Context, s access.Scope, id string) (Envelope, error) {
	var n Notification
	var denied bool
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		j, e := loadJob(tx, s, id)
		if e != nil {
			return e
		}
		n, e = noticeFor(tx, id)
		if e != nil {
			return e
		}
		if n.State == "unknown" {
			return ErrUnknown
		}
		if n.State != "pending" {
			return ErrPending
		}
		if !canSend(s, j) {
			n.State = "suppressed"
			denied = true
			return saveNotice(tx, n, 0)
		}
		n.State = "unknown"
		n.Attempts++
		return saveNotice(tx, n, time.Now().Add(lease).UnixMilli())
	})
	if err != nil {
		return Envelope{}, publicError(err)
	}
	if denied {
		return Envelope{}, ErrDenied
	}
	return Envelope{NotificationID: n.NotificationID, TaskVersion: n.TaskVersion, Message: "有一条新消息"}, nil
}

// Confirm is called by the authenticated delivery adapter. A transport ACK
// is not evidence of a system display. A late ACK cannot demote a display.
func (l *Ledger) Confirm(ctx context.Context, s access.Scope, p Proof) (Notification, error) {
	if !ids(p.NotificationID, p.Target, p.ProofRef) || p.ObservedAt <= 0 || p.TaskVersion <= 0 {
		return Notification{}, ErrInvalid
	}
	switch p.Status {
	case "submitted", "displayed", "unreachable", "unknown", "not_sent":
	default:
		return Notification{}, ErrInvalid
	}
	var n Notification
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		if s.Require("notify.send") != nil {
			return ErrDenied
		}
		rows, e := tx.Query("SELECT task FROM a2_outbox WHERE id=?", p.NotificationID)
		if e != nil {
			return e
		}
		if len(rows) == 0 {
			return ErrDenied
		}
		j, e := loadJob(tx, s, rows[0][0])
		if e != nil {
			return e
		}
		if !canSend(s, j) || p.Target != j.Target || p.TaskVersion != j.TaskVersion || p.Status == "displayed" && s.Device != j.Target {
			return ErrDenied
		}
		n, e = noticeFor(tx, j.TaskID)
		if e != nil {
			return e
		}
		if n.Attempts == 0 || n.State == "suppressed" {
			return ErrPending
		}
		old, e := tx.Query("SELECT body FROM a2_proofs WHERE notice=? AND proof=?", n.NotificationID, p.ProofRef)
		if e != nil {
			return e
		}
		if len(old) > 0 {
			if old[0][0] != text(p) {
				return ErrConflict
			}
			return nil
		}
		if n.State == "displayed" {
			if p.Status != "submitted" || n.SubmittedAt != 0 {
				return nil
			}
		} else if n.State == "submitted" && p.Status != "displayed" {
			return nil
		}
		if _, e = tx.Exec("INSERT INTO a2_proofs(notice,proof,body) VALUES(?,?,?)", n.NotificationID, p.ProofRef, text(p)); e != nil {
			return e
		}
		switch p.Status {
		case "submitted":
			n.SubmittedAt = p.ObservedAt
			if n.State != "displayed" {
				n.State = "submitted"
				n.ProofRef = p.ProofRef
			}
		case "displayed":
			n.State = "displayed"
			n.DisplayedAt = p.ObservedAt
			n.ProofRef = p.ProofRef
		case "unreachable", "unknown":
			n.State = p.Status
			n.ProofRef = p.ProofRef
			if p.Status == "unknown" {
				return saveNotice(tx, n, time.Now().Add(lease).UnixMilli())
			}
		case "not_sent":
			if n.State != "unknown" {
				return ErrConflict
			}
			n.State = "pending"
			if n.Attempts >= maxAttempts {
				n.State = "unreachable"
			}
			n.ProofRef = p.ProofRef
		}
		return saveNotice(tx, n, 0)
	})
	if err != nil {
		return Notification{}, publicError(err)
	}
	if n.State == "pending" {
		signal(l.sends)
	}
	return n, nil
}
