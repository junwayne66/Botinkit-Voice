//go:build cgo

package actions

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/store"
)

var ctx = context.Background()

type fixture struct {
	*Ledger
	path  string
	s     access.Scope
	draft Draft
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		path: filepath.Join(t.TempDir(), "actions.db"),
		s: access.Scope{Subject: "alice", Workspace: "demo", Device: "private", Purpose: "reports", Version: 1, Verified: true, Private: true, ExpiresAt: time.Now().Add(time.Hour),
			Actions: []string{"task.propose", "task.approve", "task.execute", "task.cancel", "task.read", "notify.send"}, Sources: []string{"a", "b"}, Destinations: []string{"reports", "private"}},
		draft: Draft{CallID: "call", IntentID: "intent", TurnID: "t1", Revision: 1, ToolRef: "report@1", Contract: strings.Repeat("a", 64), Args: map[string]string{"quarter": "Q1"}, Sources: []string{"b", "a"}, Destination: "reports", Target: "private"},
	}
	db, err := store.Open(f.path, true)
	check(t, err)
	f.Ledger, err = New(db)
	check(t, err)
	t.Cleanup(func() { check(t, f.db.Close()) })
	return f
}

func (f *fixture) restart(t *testing.T) {
	t.Helper()
	check(t, f.db.Close())
	db, err := store.Open(f.path, false)
	check(t, err)
	f.Ledger, err = New(db)
	check(t, err)
}

func (f *fixture) propose(t *testing.T) Approval {
	t.Helper()
	p, e := f.Propose(ctx, f.s, f.draft)
	check(t, e)
	return Approval{ProposalID: p.ProposalID, Contract: p.Contract, ArgsDigest: p.ArgsDigest, IntentRevision: p.IntentRevision, Revision: p.Revision, Device: f.s.Device, ScopeVersion: p.ScopeVersion, ExpiresAt: f.s.ExpiresAt.UnixMilli(), ContinueAfterCall: true}
}

func (f *fixture) accepted(t *testing.T) Task {
	t.Helper()
	task, e := f.Submit(ctx, f.s, f.propose(t))
	check(t, e)
	return task
}

func (f *fixture) claimed(t *testing.T) Task {
	t.Helper()
	task, e := f.Claim(ctx, f.s, f.accepted(t).TaskID)
	check(t, e)
	return task
}

func receipt(job Task) Receipt {
	return Receipt{TaskID: job.TaskID, StepID: job.StepID, OperationID: job.OperationID, IdempotencyKey: job.IdempotencyKey, ReceiptID: "r-" + job.TaskID, Provider: job.ToolRef, Revision: job.Revision, BusinessVersion: 1, Status: "succeeded", ProofRef: "read-back", Report: &ReportRef{ReportID: "report1", OperationID: job.OperationID, Subject: "alice", Workspace: "demo", Version: 1, Digest: strings.Repeat("b", 64), Location: "ref1", Size: 11, Verified: true}}
}

func (f *fixture) count(t *testing.T, table, want string) {
	t.Helper()
	var n string
	check(t, f.db.Read(ctx, func(tx *store.Tx) error {
		rows, e := tx.Query("SELECT count(*) FROM " + table)
		if e == nil {
			n = rows[0][0]
		}
		return e
	}))
	if n != want {
		t.Fatalf("%s rows = %s, want %s", table, n, want)
	}
}

func TestB1RevisionsAndExplicitApproval(t *testing.T) {
	f := setup(t)
	one := f.propose(t)
	if f.propose(t) != one {
		t.Fatal("duplicate changed the proposal")
	}
	f.draft.BaseRevision = 1
	f.draft.TurnID = "t2"
	f.draft.Args["quarter"] = "Q2"
	two := f.propose(t)
	wrong := two
	wrong.Contract = strings.Repeat("b", 64)
	other := two
	other.Device = "unknown"
	for _, a := range []Approval{one, wrong, other} {
		if _, e := f.Submit(ctx, f.s, a); e == nil {
			t.Fatal("stale approval")
		}
	}
	for _, v := range []string{"", "false", "1", "\"true\""} {
		var a Approval
		js := strings.Replace(text(two), `,"continue_after_call":true`, "", 1)
		if v != "" {
			js = js[:len(js)-1] + `,"continue_after_call":` + v + "}"
		}
		if json.Unmarshal([]byte(js), &a) == nil {
			if _, e := f.Submit(ctx, f.s, a); !errors.Is(e, ErrCrossCall) {
				t.Fatalf("%s: %v", v, e)
			}
		}
	}
	f.count(t, "a2_tasks", "0")
	job, err := f.Submit(ctx, f.s, two)
	check(t, err)
	if job.Args["quarter"] != "Q2" || job.IntentRevision != 2 || job.DispatchCount != 0 {
		t.Fatal(job)
	}
}

func TestB2SubmitOrderAndOnlyListen(t *testing.T) {
	f := setup(t)
	a := f.propose(t)
	check(t, f.EndCall(ctx, "call"))
	if _, err := f.Submit(ctx, f.s, a); err != ErrAbandoned {
		t.Fatal(err)
	}
	f.count(t, "a2_proposals WHERE stage='abandoned'", "1")
	f.count(t, "a2_tasks", "0")
	check(t, f.EndCall(ctx, "early"))
	f.draft.CallID = "early"
	if _, err := f.Propose(ctx, f.s, f.draft); err == nil {
		t.Fatal("proposal after close")
	}
	f.draft.CallID = "new"
	f.draft.IntentID = "other"
	a = f.propose(t)
	check(t, f.ListenOnly(ctx, "new", true))
	check(t, f.ListenOnly(ctx, "new", false))
	if _, err := f.Submit(ctx, f.s, a); err == nil {
		t.Fatal("resurrected proposal")
	}
	f.draft.IntentID = "third"
	job := f.claimed(t)
	check(t, f.EndCall(ctx, "new"))
	check(t, f.EndCall(ctx, "new"))
	task, e := f.Get(ctx, f.s, job.TaskID)
	check(t, e)
	if task.DispatchCount != 1 || task.State != "dispatched" {
		t.Fatal(task)
	}
}

func TestB3CrossCallReplayAndConflicts(t *testing.T) {
	f := setup(t)
	job := f.claimed(t)
	check(t, f.EndCall(ctx, job.CallID))
	r := receipt(job)
	for _, id := range []string{"rc1", "rc1", "rc2"} {
		r.ReceiptID = id
		task, e := f.Record(ctx, f.s, r)
		check(t, e)
		if task.TaskVersion != 3 || task.State != "succeeded" {
			t.Fatal(task)
		}
	}
	r.Report.ReportID = "different"
	if _, e := f.Record(ctx, f.s, r); e != ErrConflict {
		t.Fatal("conflict not retained", e)
	}
	f.count(t, "a2_conflicts", "1")
	f.count(t, "a2_facts", "1")
	f.count(t, "a2_outbox", "1")
	f.restart(t)
	fresh := f.s
	fresh.Device = "new-device"
	recovered, e := f.Get(ctx, fresh, job.TaskID)
	check(t, e)
	if recovered.Report.ReportID != "report1" || recovered.DispatchCount != 1 {
		t.Fatal(recovered)
	}
}

func TestB4SingleClaimAndRecovery(t *testing.T) {
	f := setup(t)
	a := f.propose(t)
	job, e := f.Submit(ctx, f.s, a)
	check(t, e)
	f.restart(t)
	again, e := f.Submit(ctx, f.s, a)
	check(t, e)
	if again.TaskID != job.TaskID || again.OperationID != job.OperationID {
		t.Fatal("commit changed")
	}
	done := make(chan error, 16)
	for i := 0; i < cap(done); i++ {
		go func() { _, e := f.Claim(ctx, f.s, job.TaskID); done <- e }()
	}
	wins := 0
	for i := 0; i < cap(done); i++ {
		if <-done == nil {
			wins++
		}
	}
	if wins != 1 {
		t.Fatal("claim count", wins)
	}
	f.restart(t)
	if _, e = f.Claim(ctx, f.s, job.TaskID); e != ErrUnknown {
		t.Fatal("blind retry", e)
	}
	task, e := f.Get(ctx, f.s, job.TaskID)
	check(t, e)
	if task.State != "reconciling" || task.DispatchCount != 1 {
		t.Fatal(task)
	}
}

func TestB5RollbackAndRecovery(t *testing.T) {
	f := setup(t)
	job := f.claimed(t)
	check(t, f.db.Write(ctx, func(tx *store.Tx) error {
		_, e := tx.Exec("CREATE TRIGGER reject_outbox BEFORE INSERT ON a2_outbox BEGIN SELECT RAISE(ABORT,'fixture'); END")
		return e
	}))
	if _, e := f.Record(ctx, f.s, receipt(job)); e != ErrStorage {
		t.Fatalf("failed to roll back %v", e)
	}
	f.count(t, "a2_receipts", "0")
	f.count(t, "a2_facts", "0")
	f.count(t, "a2_tasks WHERE state='succeeded'", "0")
	f.restart(t)
	check(t, f.db.Write(ctx, func(tx *store.Tx) error { _, e := tx.Exec("DROP TRIGGER reject_outbox"); return e }))
	completed, e := f.Record(ctx, f.s, receipt(job))
	check(t, e)
	f.restart(t)
	n, e := f.Delivery(ctx, f.s, job.TaskID)
	check(t, e)
	if completed.State != "succeeded" || n.State != "pending_decision" {
		t.Fatal("unknown call was presumed ended")
	}
	check(t, f.EndCall(ctx, job.CallID))
	n, e = f.Delivery(ctx, f.s, job.TaskID)
	check(t, e)
	if n.State != "pending" {
		t.Fatal(n)
	}
}

func TestB6CancellationIsNotTermination(t *testing.T) {
	f := setup(t)
	task := f.accepted(t)
	task, e := f.Cancel(ctx, f.s, task.TaskID)
	check(t, e)
	if task.State != "canceled" || task.DispatchCount != 0 {
		t.Fatal(task)
	}
	if _, e = f.Claim(ctx, f.s, task.TaskID); e == nil {
		t.Fatal("canceled task ran")
	}
	f.draft.IntentID = "new"
	job := f.claimed(t)
	task, e = f.Cancel(ctx, f.s, job.TaskID)
	check(t, e)
	if task.State != "cancel_requested" {
		t.Fatal(task)
	}
	ack := receipt(job)
	ack.Status = "cancel_requested"
	ack.Report = nil
	task, e = f.Record(ctx, f.s, ack)
	check(t, e)
	if task.State != "cancel_requested" {
		t.Fatal(task)
	}
	r := receipt(job)
	r.BusinessVersion = 2
	r.ReceiptID = "new"
	task, e = f.Record(ctx, f.s, r)
	check(t, e)
	if task.State != "succeeded" || !task.CancelRequested {
		t.Fatal(task)
	}
	ack.ReceiptID = "late"
	ack.Status = "running"
	ack.BusinessVersion = 3
	task, e = f.Record(ctx, f.s, ack)
	check(t, e)
	if task.State != "succeeded" {
		t.Fatal(task)
	}
}

func TestB9IdentityAndReadback(t *testing.T) {
	f := setup(t)
	job := f.claimed(t)
	for _, edit := range []func(*access.Scope){func(s *access.Scope) { s.Subject = "other" }, func(s *access.Scope) { s.Workspace = "different" }, func(s *access.Scope) { s.Verified = false }, func(s *access.Scope) { s.Private = false }, func(s *access.Scope) { s.Sources = []string{"a"} }} {
		other := f.s
		edit(&other)
		if _, e := f.Get(ctx, other, job.TaskID); e != ErrDenied {
			t.Fatal(e)
		}
	}
	for _, edit := range []func(*ReportRef){func(r *ReportRef) { r.Verified = false }, func(r *ReportRef) { r.Size = 0 }, func(r *ReportRef) { r.Subject = "other" }, func(r *ReportRef) { r.OperationID = "other" }, func(r *ReportRef) { r.Location = "" }} {
		r := receipt(job)
		edit(r.Report)
		if _, e := f.Record(ctx, f.s, r); e == nil {
			t.Fatal("accepted invalid report")
		}
	}
	f.count(t, "a2_outbox", "0")
}

func TestB11Reauthorization(t *testing.T) {
	f := setup(t)
	a := f.propose(t)
	job, e := f.Submit(ctx, f.s, a)
	check(t, e)
	stale := f.s
	stale.ExpiresAt = time.Now().Add(-time.Hour)
	if _, e = f.Claim(ctx, stale, job.TaskID); e != ErrDenied {
		t.Fatal(e)
	}
	t1, e := f.Get(ctx, f.s, job.TaskID)
	check(t, e)
	if t1.State != "paused" {
		t.Fatal(t1)
	}
	f.s.Version++
	a.ScopeVersion++
	check(t, f.EndCall(ctx, job.CallID))
	_, e = f.Resume(ctx, f.s, job.TaskID, a)
	check(t, e)
	t2, e := f.Claim(ctx, f.s, job.TaskID)
	check(t, e)
	if t2.OperationID != job.OperationID || t2.DispatchCount != 1 {
		t.Fatal(t2)
	}
}

func TestContractCases(t *testing.T) {
	for _, name := range []string{"C05", "C08"} {
		b, e := os.ReadFile(filepath.Join("../../../../contracts/v1/cases", name+".json"))
		check(t, e)
		var cases struct{ Valid []json.RawMessage }
		check(t, json.Unmarshal(b, &cases))
		var shapes []any
		if name == "C05" {
			shapes = []any{&Draft{}, &Proposal{}, &Approval{}, nil, nil, &Receipt{}, &Task{}}
		} else {
			shapes = []any{&ReportRef{}, &Notification{}, &Notification{}, &Notification{}, &Notification{}, &Envelope{}, &Proof{}}
		}
		if len(cases.Valid) != len(shapes) {
			t.Fatal("contract count")
		}
		for i, shape := range shapes {
			if shape == nil {
				continue
			}
			d := json.NewDecoder(strings.NewReader(string(cases.Valid[i])))
			d.DisallowUnknownFields()
			check(t, d.Decode(shape))
		}
	}
}
