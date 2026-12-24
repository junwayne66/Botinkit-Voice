package actions

import (
	"context"
	"encoding/json"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/store"
)

func (r Receipt) valid() bool {
	if !ids(r.TaskID, r.StepID, r.OperationID, r.IdempotencyKey, r.ReceiptID, r.Provider, r.ProofRef) || r.Revision <= 0 || r.BusinessVersion <= 0 {
		return false
	}
	switch r.Status {
	case "running", "cancel_requested", "failed", "canceled", "result-unknown", "not_executed":
		return r.Report == nil
	case "succeeded":
		ref := r.Report
		return ref != nil && ref.Verified && ref.Version > 0 && ref.Size > 0 && ids(ref.ReportID, ref.Location, ref.Subject, ref.Workspace) && digest(ref.Digest) && ref.OperationID == r.OperationID
	}
	return false
}

func (r Receipt) fact() string {
	r.ReceiptID = ""
	r.ProofRef = ""
	return hash(r)
}

// Record is the C06 trusted-adapter boundary, never a client operation. A
// provider's receipt may outlive its original call, worker and playback epoch.
func (l *Ledger) Record(ctx context.Context, s access.Scope, r Receipt) (Task, error) {
	if !r.valid() {
		return Task{}, ErrInvalid
	}
	var t Task
	var conflict bool
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		if s.Require("task.execute") != nil {
			return ErrDenied
		}
		j, e := loadJob(tx, s, r.TaskID)
		if e != nil {
			return e
		}
		if j.StepID != r.StepID || j.OperationID != r.OperationID || j.IdempotencyKey != r.IdempotencyKey || j.Revision != r.Revision || j.ToolRef != r.Provider || j.DispatchCount == 0 {
			return ErrDenied
		}
		if !allowed(s, j.Draft) || r.Report != nil && (r.Report.Subject != s.Subject || r.Report.Workspace != s.Workspace) {
			return ErrDenied
		}
		t = j.Task
		if !terminal(t.State) && !j.authorized(s, time.Now().UnixMilli()) {
			return ErrDenied
		}
		// Receipt identity and operation version address different replay domains.
		seen, e := tx.Query("SELECT digest FROM a2_receipts WHERE provider=? AND receipt=?", r.Provider, r.ReceiptID)
		if e != nil {
			return e
		}
		fingerprint := r.fact()
		if len(seen) > 0 {
			if seen[0][0] == fingerprint {
				return nil
			}
			conflict = true
		} else {
			if _, e = tx.Exec("INSERT INTO a2_receipts(provider,receipt,digest) VALUES(?,?,?)", r.Provider, r.ReceiptID, fingerprint); e != nil {
				return e
			}
			facts, e := tx.Query("SELECT body FROM a2_facts WHERE operation=? AND version=?", t.OperationID, r.BusinessVersion)
			if e != nil {
				return e
			}
			if len(facts) > 0 {
				var existing Receipt
				if json.Unmarshal([]byte(facts[0][0]), &existing) != nil {
					return ErrStorage
				}
				if existing.fact() == fingerprint {
					return nil
				}
				conflict = true
			}
		}
		if terminal(t.State) {
			if !terminal(r.Status) {
				return nil
			}
			if t.State != r.Status || text(t.Report) != text(r.Report) {
				conflict = true
			}
			if !conflict {
				return nil
			}
		}
		if conflict {
			_, e = tx.Exec("INSERT OR IGNORE INTO a2_conflicts(operation,digest,body) VALUES(?,?,?)", r.OperationID, hash(r), text(r))
			if e != nil {
				return e
			}
			if !terminal(t.State) {
				t.State = "reconciling"
				return saveTask(tx, &t, 0)
			}
			return nil
		}
		if r.BusinessVersion <= t.BusinessVersion {
			return nil
		}
		if t.State == "accepted" || t.State == "paused" {
			return ErrPending
		}
		if _, e = tx.Exec("INSERT INTO a2_facts(operation,version,body) VALUES(?,?,?)", r.OperationID, r.BusinessVersion, text(r)); e != nil {
			return e
		}
		t.BusinessVersion = r.BusinessVersion
		t.ProofRef = r.ProofRef
		next := int64(0)
		switch r.Status {
		case "cancel_requested":
			if !t.CancelRequested {
				return ErrConflict
			}
			t.State = "cancel_requested"
		case "running":
			if !t.CancelRequested {
				t.State = "running"
			}
			next = time.Now().Add(lease).UnixMilli()
		case "result-unknown":
			t.State = "reconciling"
			next = time.Now().Add(lease).UnixMilli()
		case "not_executed":
			switch {
			case t.CancelRequested:
				t.State = "canceled"
			case t.DispatchCount >= maxAttempts:
				t.State = "failed"
			default:
				t.State = "accepted"
			}
		default:
			t.State = r.Status
			t.Report = r.Report
		}
		if e = saveTask(tx, &t, next); e != nil {
			return e
		}
		if t.State == "succeeded" {
			return enqueue(tx, t)
		}
		return nil
	})
	if err != nil {
		return Task{}, publicError(err)
	}
	if conflict {
		return Task{}, ErrConflict
	}
	if t.State == "succeeded" {
		signal(l.sends)
	}
	if t.State == "accepted" {
		signal(l.jobs)
	}
	return t, nil
}
