package actions

import (
	"context"
	"encoding/json"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/store"
)

// EndCall is for the session owner. A network interruption is not a hangup.
func (l *Ledger) EndCall(ctx context.Context, id string) error {
	err := l.setCall(ctx, id, "ended")
	if err == nil {
		signal(l.sends)
	}
	return err
}

// ListenOnly invalidates unsubmitted proposals; returning to normal never revives them.
func (l *Ledger) ListenOnly(ctx context.Context, id string, on bool) error {
	state := "active"
	if on {
		state = "listening"
	}
	return l.setCall(ctx, id, state)
}

func (l *Ledger) setCall(ctx context.Context, id, state string) error {
	if !ids(id) {
		return ErrInvalid
	}
	return publicError(l.db.Write(ctx, func(tx *store.Tx) error {
		// A close can win even before the first proposal arrives.
		if _, e := tx.Exec(`INSERT INTO a2_calls(id,subject,workspace,state) VALUES(?,'','',?)
    ON CONFLICT(id) DO UPDATE SET state=excluded.state WHERE a2_calls.state!='ended'
    AND (a2_calls.state!='unknown' OR excluded.state='ended')`, id, state); e != nil {
			return e
		}
		if state == "active" {
			return nil
		}
		stage := "superseded"
		if state == "ended" {
			stage = "abandoned"
		}
		if _, e := tx.Exec("UPDATE a2_proposals SET stage=? WHERE call_id=? AND stage='proposed'", stage, id); e != nil {
			return e
		}
		if state != "ended" {
			return nil
		}
		pending, e := tx.Query(`SELECT o.body FROM a2_outbox o JOIN a2_tasks t ON t.id=o.task JOIN a2_proposals p ON p.id=t.proposal
   WHERE p.call_id=? AND o.state='pending_decision'`, id)
		if e != nil {
			return e
		}
		for _, row := range pending {
			var n Notification
			if json.Unmarshal([]byte(row[0]), &n) != nil {
				return ErrStorage
			}
			n.State = destinationState(n.Target)
			if err := saveNotice(tx, n, 0); err != nil {
				return err
			}
		}
		return nil
	}))
}

type job struct {
	Task
	approval Approval
	due      int64
}

// Look up by authenticated owner as well as task ID. Missing and foreign tasks
// receive the same error. HTTP clients never choose the owner by query parameter.
func loadJob(tx *store.Tx, s access.Scope, id string) (job, error) {
	rows, err := tx.Query(`SELECT t.body,coalesce(t.renewal,t.approval),t.due FROM a2_tasks t JOIN a2_proposals p ON p.id=t.proposal
 WHERE t.id=? AND p.subject=? AND p.workspace=? AND p.purpose=?`, id, s.Subject, s.Workspace, s.Purpose)
	if err != nil {
		return job{}, err
	}
	if len(rows) == 0 {
		return job{}, ErrDenied
	}
	row := rows[0]
	var j job
	if json.Unmarshal([]byte(row[0]), &j.Task) != nil || json.Unmarshal([]byte(row[1]), &j.approval) != nil || json.Unmarshal([]byte(row[2]), &j.due) != nil {
		return job{}, ErrStorage
	}
	return j, nil
}

func saveTask(tx *store.Tx, t *Task, due int64) error {
	prev := t.TaskVersion
	t.TaskVersion++
	n, e := tx.Exec("UPDATE a2_tasks SET state=?,body=?,version=?,due=? WHERE id=? AND version=?", t.State, text(t), t.TaskVersion, due, t.TaskID, prev)
	if e != nil {
		return e
	}
	if n != 1 {
		return ErrConflict
	}
	return nil
}

func (l *Ledger) Get(ctx context.Context, s access.Scope, id string) (Task, error) {
	var t Task
	err := l.db.Read(ctx, func(tx *store.Tx) error {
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
		t = j.Task
		return nil
	})
	if err != nil {
		return Task{}, publicError(err)
	}
	return t, nil
}

// CheckDispatch takes one ledger snapshot after tool binding. The worker
// cannot rely on a later scan to mark expired leases as reconciling.
func (l *Ledger) CheckDispatch(ctx context.Context, s access.Scope, claim Task) (Task, error) {
	var current Task
	err := l.db.Read(ctx, func(tx *store.Tx) error {
		if !s.Private || s.Require("task.read") != nil {
			return ErrDenied
		}
		j, err := loadJob(tx, s, claim.TaskID)
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		if !j.authorized(s, now) {
			return ErrDenied
		}
		if j.State != "dispatched" || j.CancelRequested || j.due <= now || j.TaskVersion != claim.TaskVersion || j.LeaseVersion != claim.LeaseVersion {
			return ErrPending
		}
		current = j.Task
		return nil
	})
	if err != nil {
		return Task{}, publicError(err)
	}
	return current, nil
}

func terminal(state string) bool {
	return state == "succeeded" || state == "failed" || state == "canceled"
}

// Claim reserves the only permission to invoke. The caller must treat a missing
// response as potentially dispatched and use lookup, never invoke on a timeout.
func (l *Ledger) Claim(ctx context.Context, s access.Scope, id string) (Task, error) {
	var t Task
	var refusal error
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		j, e := loadJob(tx, s, id)
		if e != nil {
			return e
		}
		now := time.Now().UnixMilli()
		if j.State == "dispatched" || j.State == "running" {
			if j.due > now {
				return ErrPending
			}
			j.State = "reconciling"
			refusal = ErrUnknown
			return saveTask(tx, &j.Task, 0)
		}
		if j.State == "reconciling" || j.State == "cancel_requested" {
			return ErrUnknown
		}
		if j.State != "accepted" && j.State != "paused" {
			return ErrPending
		}
		if !j.authorized(s, now) {
			if j.State == "paused" {
				return ErrDenied
			}
			j.State = "paused"
			refusal = ErrDenied
			return saveTask(tx, &j.Task, 0)
		}
		t = j.Task
		t.LeaseVersion++
		t.DispatchCount++
		t.State = "dispatched"
		return saveTask(tx, &t, now+lease.Milliseconds())
	})
	if err != nil {
		return Task{}, publicError(err)
	}
	return t, refusal
}

const lease = 30 * time.Second

func (j job) authorized(s access.Scope, now int64) bool {
	return s.Require("task.execute") == nil && allowed(s, j.Draft) && j.approval.ScopeVersion == s.Version && j.approval.ExpiresAt > now
}

// Resume replaces only authorization on a paused, unissued step. The original
// acceptance and operation key remain committed across call boundaries.
func (l *Ledger) Resume(ctx context.Context, s access.Scope, id string, a Approval) (Task, error) {
	var t Task
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		if s.Require("task.approve") != nil || !s.Private || s.Device == "" || a.Device != s.Device || !a.ContinueAfterCall {
			return ErrDenied
		}
		j, e := loadJob(tx, s, id)
		if e != nil {
			return e
		}
		if j.State != "paused" || j.ProposalID != a.ProposalID || j.IntentRevision != a.IntentRevision || j.Revision != a.Revision || j.ArgsDigest != a.ArgsDigest || a.Contract != j.Contract {
			return ErrConflict
		}
		if s.Version < j.approval.ScopeVersion || a.ScopeVersion != s.Version || a.ExpiresAt <= time.Now().UnixMilli() || a.ExpiresAt > s.ExpiresAt.UnixMilli() || !allowed(s, j.Draft) {
			return ErrDenied
		}
		if _, e = tx.Exec("UPDATE a2_tasks SET renewal=? WHERE id=?", text(a), id); e != nil {
			return e
		}
		t = j.Task
		t.State = "accepted"
		return saveTask(tx, &t, 0)
	})
	if err != nil {
		return Task{}, publicError(err)
	}
	signal(l.jobs)
	return t, nil
}

func (l *Ledger) Cancel(ctx context.Context, s access.Scope, id string) (Task, error) {
	var t Task
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		if s.Require("task.cancel") != nil || !s.Private {
			return ErrDenied
		}
		j, e := loadJob(tx, s, id)
		if e != nil {
			return e
		}
		if !allowed(s, j.Draft) {
			return ErrDenied
		}
		t = j.Task
		if terminal(t.State) || t.CancelRequested {
			return nil
		}
		t.CancelRequested = true
		if t.State == "accepted" || t.State == "paused" {
			t.State = "canceled"
			t.ProofRef = "local-no-dispatch"
		} else {
			t.State = "cancel_requested"
		}
		return saveTask(tx, &t, 0)
	})
	if err != nil {
		return Task{}, publicError(err)
	}
	signal(l.jobs)
	return t, nil
}
