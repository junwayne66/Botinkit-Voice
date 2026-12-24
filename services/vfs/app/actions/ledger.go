package actions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"vfs.local/server/app/access"
	"vfs.local/server/app/store"
)

type Ledger struct {
	db    *store.DB
	jobs  chan struct{}
	sends chan struct{}
}

const maxAttempts = 3

// Single active VFS writer. The caller opens the database in create or existing
// mode. Start exactly one ledger on this database before accepting calls.
func New(db *store.DB) (*Ledger, error) {
	l := &Ledger{db: db, jobs: make(chan struct{}, 1), sends: make(chan struct{}, 1)}
	err := db.Write(context.Background(), func(tx *store.Tx) error {
		for _, sql := range []string{
			`CREATE TABLE IF NOT EXISTS a2_calls (id TEXT PRIMARY KEY, subject TEXT NOT NULL, workspace TEXT NOT NULL, state TEXT NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS a2_proposals (
     id TEXT PRIMARY KEY, subject TEXT NOT NULL, workspace TEXT NOT NULL, purpose TEXT NOT NULL, call_id TEXT NOT NULL REFERENCES a2_calls(id),
     intent TEXT NOT NULL, revision INTEGER NOT NULL, stage TEXT NOT NULL, body TEXT NOT NULL, UNIQUE(subject,workspace,intent,revision))`,
			`CREATE TABLE IF NOT EXISTS a2_tasks (
     id TEXT PRIMARY KEY, proposal TEXT UNIQUE NOT NULL REFERENCES a2_proposals(id), operation TEXT UNIQUE NOT NULL, idem TEXT UNIQUE NOT NULL,
     state TEXT NOT NULL, version INTEGER NOT NULL, due INTEGER NOT NULL, approval TEXT NOT NULL, renewal TEXT, body TEXT NOT NULL, cancel_sent INTEGER NOT NULL DEFAULT 0)`,
			`CREATE INDEX IF NOT EXISTS a2_ready ON a2_tasks(state,due,id)`,
			`CREATE INDEX IF NOT EXISTS a2_by_call ON a2_proposals(call_id,stage)`,
			`CREATE TABLE IF NOT EXISTS a2_receipts (provider TEXT NOT NULL, receipt TEXT NOT NULL, digest TEXT NOT NULL, PRIMARY KEY(provider,receipt))`,
			`CREATE TABLE IF NOT EXISTS a2_facts (operation TEXT NOT NULL REFERENCES a2_tasks(operation), version INTEGER NOT NULL, body TEXT NOT NULL, PRIMARY KEY(operation,version))`,
			`CREATE TABLE IF NOT EXISTS a2_conflicts (operation TEXT NOT NULL, digest TEXT NOT NULL, body TEXT NOT NULL, PRIMARY KEY(operation,digest))`,
			`CREATE TABLE IF NOT EXISTS a2_outbox (
     id TEXT PRIMARY KEY, task TEXT UNIQUE NOT NULL REFERENCES a2_tasks(id), state TEXT NOT NULL, due INTEGER NOT NULL, body TEXT NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS a2_to_send ON a2_outbox(state,due,id)`,
			`CREATE TABLE IF NOT EXISTS a2_proofs (notice TEXT NOT NULL REFERENCES a2_outbox(id), proof TEXT NOT NULL, body TEXT NOT NULL, PRIMARY KEY(notice,proof))`,
			`UPDATE a2_tasks SET due=0 WHERE state IN ('accepted','cancel_requested','reconciling')`,
			`UPDATE a2_outbox SET due=0 WHERE state IN ('pending','unknown')`,
			`UPDATE a2_calls SET state='unknown' WHERE state IN ('active','listening')`,
			`UPDATE a2_proposals SET stage='abandoned' WHERE stage='proposed'`,
		} {
			if _, e := tx.Exec(sql); e != nil {
				return e
			}
		}
		// The previous worker may already have crossed the external boundary.
		// Never put these operations back on the fresh-dispatch queue.
		rows, e := tx.Query("SELECT body FROM a2_tasks WHERE state IN ('dispatched','running')")
		if e != nil {
			return e
		}
		for _, row := range rows {
			var t Task
			if json.Unmarshal([]byte(row[0]), &t) != nil {
				return ErrStorage
			}
			t.State = "reconciling"
			if err := saveTask(tx, &t, 0); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, ErrStorage
	}
	return l, nil
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func recordID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(raw[:])
}

func text(v any) string {
	// All ledger payloads are concrete structures containing only JSON data.
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func hash(v any) string {
	b := sha256.Sum256([]byte(text(v)))
	return hex.EncodeToString(b[:])
}

func digest(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func ids(values ...string) bool {
	for _, v := range values {
		if strings.TrimSpace(v) == "" || utf8.RuneCountInString(v) > 256 || !utf8.ValidString(v) {
			return false
		}
	}
	return true
}

func validDraft(d Draft) bool {
	if !ids(d.CallID, d.TurnID, d.IntentID, d.ToolRef, d.Destination) || d.Target != "" && !ids(d.Target) || !digest(d.Contract) || d.Revision <= 0 || d.BaseRevision < 0 || len(d.Sources) == 0 || len(d.Sources) > 64 || !ids(d.Sources...) || len(d.Args) == 0 || len(d.Args) > 64 {
		return false
	}
	for k, v := range d.Args {
		if !ids(k) || strings.TrimSpace(v) == "" || utf8.RuneCountInString(v) > 4096 || !utf8.ValidString(v) {
			return false
		}
	}
	return true
}

func allowed(s access.Scope, d Draft) bool {
	if !s.AllowsDestination(d.Destination) {
		return false
	}
	for _, src := range d.Sources {
		if !s.AllowsSource(src) {
			return false
		}
	}
	return true
}

// Scope and issuer identities are never taken from a client proposal.
func (l *Ledger) Propose(ctx context.Context, s access.Scope, d Draft) (Proposal, error) {
	if !validDraft(d) {
		return Proposal{}, ErrInvalid
	}
	d.Sources = slices.Clone(d.Sources)
	slices.Sort(d.Sources)
	if len(slices.Compact(d.Sources)) != len(d.Sources) {
		return Proposal{}, ErrInvalid
	}
	var p Proposal
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		if s.Require("task.propose") != nil || !allowed(s, d) || s.Version <= 0 {
			return ErrDenied
		}
		if _, err := tx.Exec("INSERT INTO a2_calls(id,subject,workspace,state) VALUES(?,?,?,'active') ON CONFLICT(id) DO UPDATE SET subject=excluded.subject,workspace=excluded.workspace WHERE a2_calls.subject='' AND a2_calls.state='active'", d.CallID, s.Subject, s.Workspace); err != nil {
			return err
		}
		active, e := tx.Query("SELECT state FROM a2_calls WHERE id=? AND subject=? AND workspace=?", d.CallID, s.Subject, s.Workspace)
		if e != nil {
			return e
		}
		if len(active) != 1 || active[0][0] != "active" {
			return ErrAbandoned
		}
		rows, err := tx.Query("SELECT body,stage,purpose FROM a2_proposals WHERE subject=? AND workspace=? AND intent=? ORDER BY revision DESC LIMIT 1", s.Subject, s.Workspace, d.IntentID)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			var prev Proposal
			if json.Unmarshal([]byte(rows[0][0]), &prev) != nil {
				return ErrStorage
			}
			if rows[0][2] != s.Purpose || prev.CallID != d.CallID {
				return ErrDenied
			}
			if rows[0][1] == "abandoned" {
				return ErrAbandoned
			}
			if rows[0][1] != "superseded" && text(prev.Draft) == text(d) && prev.ScopeVersion == s.Version {
				p = prev
				return nil
			}
			if rows[0][1] == "accepted" || d.BaseRevision != prev.IntentRevision || prev.TurnID == d.TurnID && d.Revision < prev.Revision {
				return ErrConflict
			}
			if _, err := tx.Exec("UPDATE a2_proposals SET stage='superseded' WHERE id=?", prev.ProposalID); err != nil {
				return err
			}
		} else if d.BaseRevision != 0 {
			return ErrConflict
		}
		p = Proposal{Draft: d, ProposalID: recordID(), IntentRevision: d.BaseRevision + 1, ArgsDigest: hash(d.Args), ScopeVersion: s.Version, OperationID: recordID(), IdempotencyKey: recordID()}
		_, err = tx.Exec(`INSERT INTO a2_proposals(id,subject,workspace,purpose,call_id,intent,revision,stage,body) VALUES(?,?,?,?,?,?,?,'proposed',?)`, p.ProposalID, s.Subject, s.Workspace, s.Purpose, p.CallID, p.IntentID, p.IntentRevision, text(p))
		return err
	})
	if err != nil {
		return Proposal{}, publicError(err)
	}
	return p, nil
}

func (l *Ledger) Submit(ctx context.Context, s access.Scope, a Approval) (Task, error) {
	var t Task
	err := l.db.Write(ctx, func(tx *store.Tx) error {
		if s.Require("task.approve") != nil || !s.Private || s.Device == "" || a.Device != s.Device {
			return ErrDenied
		}
		if !a.ContinueAfterCall {
			return ErrCrossCall
		}
		rows, e := tx.Query(`SELECT p.body,p.stage,c.state FROM a2_proposals p JOIN a2_calls c ON p.call_id=c.id WHERE p.id=? AND p.subject=? AND p.workspace=? AND p.purpose=?`, a.ProposalID, s.Subject, s.Workspace, s.Purpose)
		if e != nil {
			return e
		}
		if len(rows) == 0 {
			return ErrDenied
		}
		var p Proposal
		if json.Unmarshal([]byte(rows[0][0]), &p) != nil {
			return ErrStorage
		}
		if !allowed(s, p.Draft) {
			return ErrDenied
		}
		if p.Revision != a.Revision || p.IntentRevision != a.IntentRevision || p.ArgsDigest != a.ArgsDigest || p.Contract != a.Contract || p.ScopeVersion != a.ScopeVersion {
			return ErrConflict
		}
		if rows[0][1] == "accepted" {
			if s.Require("task.read") != nil {
				return ErrDenied
			}
			stored, e := tx.Query("SELECT body,approval FROM a2_tasks WHERE proposal=?", p.ProposalID)
			if e != nil {
				return e
			}
			if len(stored) != 1 || json.Unmarshal([]byte(stored[0][0]), &t) != nil {
				return ErrStorage
			}
			if stored[0][1] != text(a) {
				return ErrConflict
			}
			return nil
		}
		if rows[0][1] == "abandoned" || rows[0][2] != "active" {
			return ErrAbandoned
		}
		if rows[0][1] != "proposed" {
			return ErrConflict
		}
		now := time.Now().UnixMilli()
		if a.ScopeVersion != s.Version || a.ExpiresAt <= now || a.ExpiresAt > s.ExpiresAt.UnixMilli() {
			return ErrDenied
		}
		work, e := tx.Query(`SELECT COUNT(*)>=128 FROM a2_tasks t JOIN a2_proposals p ON p.id=t.proposal
    WHERE p.subject=? AND p.workspace=? AND t.state NOT IN ('succeeded','canceled','failed')`, s.Subject, s.Workspace)
		if e != nil {
			return e
		}
		if work[0][0] == "1" {
			return ErrBusy
		}
		n, e := tx.Exec("UPDATE a2_proposals SET stage='accepted' WHERE id=? AND stage='proposed'", p.ProposalID)
		if e != nil {
			return e
		}
		if n != 1 {
			return ErrConflict
		}
		t = Task{Proposal: p, TaskID: recordID(), StepID: recordID(), TaskVersion: 1, AcceptedAt: now, State: "accepted"}
		_, e = tx.Exec(`INSERT INTO a2_tasks(id,proposal,operation,idem,state,version,due,approval,body) VALUES(?,?,?,?,?,1,0,?,?)`, t.TaskID, p.ProposalID, p.OperationID, p.IdempotencyKey, t.State, text(a), text(t))
		return e
	})
	if err != nil {
		return Task{}, publicError(err)
	}
	signal(l.jobs)
	return t, nil
}

func publicError(err error) error {
	switch {
	case err == nil, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	switch err {
	case ErrInvalid, ErrDenied, ErrConflict, ErrAbandoned, ErrCrossCall, ErrPending, ErrUnknown, ErrBusy:
		return err
	}
	return ErrStorage
}
