//go:build cgo

package handoff_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/harness/handoff"
	"vfs.local/server/app/harness/plan"
	"vfs.local/server/app/store"
	"vfs.local/server/app/tools"
)

type replay struct {
	ctx     context.Context
	bridge  *handoff.Handoff
	ledger  *actions.Ledger
	db      *store.DB
	scopes  *access.Registry
	owner   access.Scope
	request plan.ProposalWorkRequest
	auth    plan.ProposalAuthorization
	planner *plan.ProposalPlanner
}

func newReplay(t *testing.T) *replay {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	db, err := store.Open(filepath.Join(t.TempDir(), "handoff.sqlite"), true)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	ledger, err := actions.New(db)
	must(t, err)
	catalog, err := tools.NewCatalog(map[string]tools.Binding{
		"sample@1": {ToolSpec: tools.ToolSpec{Name: "file", Version: "1", Kind: "custom", TimeoutMS: 1000},
			Source: tools.Files{FS: fstest.MapFS{}, Paths: map[string]string{"sample@1": "synthetic.json"}}},
	})
	must(t, err)
	contract, err := catalog.Contract([]string{"sample@1"})
	must(t, err)
	pin := plan.ProposalToolPin{Ref: "report@1", Contract: contract, ScopeRef: "synthetic-scope"}
	r := &replay{ctx: ctx, db: db, ledger: ledger, scopes: access.NewRegistry()}
	must(t, r.scopes.Bind("synthetic-call", access.Scope{
		Subject: "synthetic-owner", Workspace: "synthetic-space", Device: "synthetic-device",
		Purpose: "reports", Version: 1, Verified: true, Private: true, ExpiresAt: time.Now().Add(time.Hour),
		Actions: []string{"task.propose", "task.approve", "task.read", "task.execute"},
		Sources: []string{"sample@1"}, Destinations: []string{"reports"},
	}))
	r.owner, err = r.scopes.Resolve("synthetic-call", "task.approve")
	must(t, err)
	r.request = plan.ProposalWorkRequest{
		Kind: "WorkRequest", DecisionID: "decision-1", Purpose: "make_report", Input: "Q1",
		Key: plan.ProposalKey{OriginalCallKey: "synthetic-call", ConversationID: "synthetic-conversation",
			ConnectionGeneration: 1, InputEpoch: 1, TurnID: "turn-1", Revision: 1, RequestID: "request-1",
			IntentID: "report-intent", PolicyVersion: 1, ScopeVersion: 1, Deadline: time.Now().Add(time.Minute).UTC()},
		VisibleEvidence: []plan.ProposalEvidenceRef{{Ref: "sample", Version: 1}},
	}
	r.auth = plan.ProposalAuthorization{Key: r.request.Key, DecisionID: r.request.DecisionID, Purpose: r.request.Purpose,
		Permitted: true, Evidence: r.request.VisibleEvidence, Tools: []plan.ProposalToolPin{pin}}
	r.planner = plan.NewProposalPlanner([]plan.ProposalTool{{ProposalToolPin: pin, Effect: "write", Purposes: []string{"make_report"},
		Validate: func(args map[string]string, _ []plan.ProposalEvidenceRef) bool {
			return len(args) == 1 && (args["quarter"] == "Q1" || args["quarter"] == "Q2")
		}}}, func(context.Context, plan.ProposalKey, string) (plan.ProposalAuthorization, error) {
		return r.auth, nil
	}, func(_ context.Context, _ plan.ProposalToolPin, quarter string) (map[string]string, error) {
		return map[string]string{"quarter": quarter}, nil
	})
	r.bridge = handoff.New(ledger, r.scopes, r.planner, catalog, "synthetic-call", "reports")
	return r
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (r *replay) stage(t *testing.T) actions.Proposal {
	t.Helper()
	p, err := r.bridge.Propose(r.ctx, r.request)
	must(t, err)
	return p
}

func (r *replay) approval(p actions.Proposal) actions.Approval {
	return actions.Approval{ProposalID: p.ProposalID, IntentRevision: p.IntentRevision, Revision: p.Revision,
		ArgsDigest: p.ArgsDigest, Contract: p.Contract, Device: r.owner.Device, ScopeVersion: p.ScopeVersion,
		ExpiresAt: time.Now().Add(time.Minute).UnixMilli(), ContinueAfterCall: true}
}

func (r *replay) count(t *testing.T, wantProposals, wantTasks string) {
	t.Helper()
	must(t, r.db.Read(r.ctx, func(tx *store.Tx) error {
		rows, err := tx.Query(`SELECT (SELECT count(*) FROM a2_proposals), (SELECT count(*) FROM a2_tasks)`)
		if err == nil && (rows[0][0] != wantProposals || rows[0][1] != wantTasks) {
			t.Errorf("ledger row counts = %v, want proposals=%s tasks=%s", rows, wantProposals, wantTasks)
		}
		return err
	}))
}

func TestT015HandoffCorrectionAndSingleDispatch(t *testing.T) {
	r := newReplay(t)
	first := r.stage(t)
	old := r.approval(first)
	first.Args["quarter"], first.Sources[0] = "tampered", "tampered@1"
	repeat := r.stage(t)
	if repeat.ProposalID != old.ProposalID || repeat.Args["quarter"] != "Q1" || repeat.Sources[0] != "sample@1" {
		t.Fatalf("pending proposal replay = %+v", repeat)
	}
	r.count(t, "1", "0")

	r.request.Input, r.request.DecisionID = "Q2", "decision-2"
	r.request.Key.TurnID, r.request.Key.RequestID = "turn-2", "request-2"
	r.auth.Key, r.auth.DecisionID = r.request.Key, r.request.DecisionID
	if _, err := r.bridge.Submit(r.ctx, r.request, r.owner, old); !errors.Is(err, actions.ErrConflict) {
		t.Fatalf("correction before new pending proposal: %v", err)
	}
	second := r.stage(t)
	if second.IntentRevision != 2 || second.Revision != first.Revision || second.ArgsDigest == old.ArgsDigest {
		t.Fatalf("corrected pending proposal = %+v", second)
	}
	if _, err := r.bridge.Submit(r.ctx, r.request, r.owner, old); !errors.Is(err, actions.ErrConflict) {
		t.Fatalf("old approval: %v", err)
	}
	if _, err := r.ledger.Submit(r.ctx, r.owner, old); !errors.Is(err, actions.ErrConflict) {
		t.Fatalf("old pending proposal survived in the ledger: %v", err)
	}
	r.count(t, "2", "0")
	approval := r.approval(second)
	accepted, err := r.bridge.Submit(r.ctx, r.request, r.owner, approval)
	must(t, err)
	again, err := r.bridge.Submit(r.ctx, r.request, r.owner, approval)
	must(t, err)
	if !reflect.DeepEqual(accepted, again) || accepted.State != "accepted" || accepted.DispatchCount != 0 {
		t.Fatalf("approval replay changed acceptance: %+v / %+v", accepted, again)
	}
	must(t, r.ledger.EndCall(r.ctx, r.request.Key.OriginalCallKey))
	again, err = r.bridge.Submit(r.ctx, r.request, r.owner, approval)
	must(t, err)
	if !reflect.DeepEqual(accepted, again) {
		t.Fatalf("hangup changed committed acceptance: %+v", again)
	}
	r.count(t, "2", "1")

	var invokes atomic.Int32
	worker, stop := context.WithCancel(r.ctx)
	done := make(chan error, 1)
	go func() {
		done <- r.ledger.Run(worker, actions.Handlers{Resolve: r.scopes.Resolve,
			Invoke: func(_ context.Context, s access.Scope, claim actions.Task) (actions.Receipt, error) {
				invokes.Add(1)
				if claim.Args["quarter"] != "Q2" || claim.StepID != accepted.StepID ||
					claim.OperationID != accepted.OperationID || claim.IdempotencyKey != accepted.IdempotencyKey {
					t.Errorf("worker got a different report: %+v", claim)
				}
				return actions.Receipt{TaskID: claim.TaskID, StepID: claim.StepID, OperationID: claim.OperationID,
					IdempotencyKey: claim.IdempotencyKey, ReceiptID: "synthetic-receipt", Provider: claim.ToolRef,
					Revision: claim.Revision, BusinessVersion: 1, Status: "succeeded", ProofRef: "synthetic-read-back",
					Report: &actions.ReportRef{ReportID: "sample-report", OperationID: claim.OperationID,
						Subject: s.Subject, Workspace: s.Workspace, Version: 1, Digest: strings.Repeat("a", 64),
						Size: 1, Location: "synthetic-report-ref", Verified: true}}, nil
			}})
	}()
	t.Cleanup(func() {
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("worker exit: %v", err)
		}
		if invokes.Load() != 1 {
			t.Errorf("synthetic calls = %d, want 1", invokes.Load())
		}
	})
	for {
		stored, err := r.ledger.Get(r.ctx, r.owner, accepted.TaskID)
		must(t, err)
		if stored.State == "succeeded" {
			if stored.DispatchCount != 1 {
				t.Fatalf("stored dispatch count = %d", stored.DispatchCount)
			}
			again, err := r.bridge.Submit(r.ctx, r.request, r.owner, approval)
			must(t, err)
			if !reflect.DeepEqual(stored, again) {
				t.Fatalf("late approval replay changed terminal task: %+v", again)
			}
			return
		}
		select {
		case <-r.ctx.Done():
			t.Fatalf("report did not complete: %+v", stored)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestT015HandoffRefusesUnboundApproval(t *testing.T) {
	r := newReplay(t)
	p := r.stage(t)
	valid := r.approval(p)
	otherDraft := p.Draft
	otherDraft.IntentID = "other-report"
	other, err := r.ledger.Propose(r.ctx, r.owner, otherDraft)
	must(t, err)
	for _, tc := range []struct {
		name   string
		change func(*access.Scope, *actions.Approval)
		want   error
	}{
		{"no cross-call approval", func(_ *access.Scope, a *actions.Approval) { a.ContinueAfterCall = false }, actions.ErrCrossCall},
		{"expired", func(_ *access.Scope, a *actions.Approval) { a.ExpiresAt = time.Now().UnixMilli() }, actions.ErrDenied},
		{"wrong subject", func(s *access.Scope, _ *actions.Approval) { s.Subject = "other-owner" }, actions.ErrDenied},
		{"wrong workspace", func(s *access.Scope, _ *actions.Approval) { s.Workspace = "other-space" }, actions.ErrDenied},
		{"wrong purpose", func(s *access.Scope, _ *actions.Approval) { s.Purpose = "other-purpose" }, actions.ErrDenied},
		{"wrong device", func(_ *access.Scope, a *actions.Approval) { a.Device = "other-device" }, actions.ErrDenied},
		{"public ingress", func(s *access.Scope, _ *actions.Approval) { s.Private = false }, actions.ErrDenied},
		{"other pending report", func(_ *access.Scope, a *actions.Approval) { *a = r.approval(other) }, actions.ErrConflict},
		{"wrong digest", func(_ *access.Scope, a *actions.Approval) { a.ArgsDigest = strings.Repeat("b", 64) }, actions.ErrConflict},
		{"wrong contract", func(_ *access.Scope, a *actions.Approval) { a.Contract = strings.Repeat("b", 64) }, actions.ErrConflict},
		{"wrong ASR revision", func(_ *access.Scope, a *actions.Approval) { a.Revision++ }, actions.ErrConflict},
		{"wrong intent revision", func(_ *access.Scope, a *actions.Approval) { a.IntentRevision++ }, actions.ErrConflict},
		{"wrong scope version", func(_ *access.Scope, a *actions.Approval) { a.ScopeVersion++ }, actions.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a := r.owner, valid
			tc.change(&s, &a)
			if _, err := r.bridge.Submit(r.ctx, r.request, s, a); !errors.Is(err, tc.want) {
				t.Fatalf("submit = %v, want %v", err, tc.want)
			}
		})
	}
	r.count(t, "2", "0")
	must(t, r.ledger.EndCall(r.ctx, p.CallID))
	if _, err := r.bridge.Submit(r.ctx, r.request, r.owner, valid); !errors.Is(err, actions.ErrAbandoned) {
		t.Fatalf("first approval after hangup: %v", err)
	}
	r.count(t, "2", "0")
}

func TestT015HandoffFreshDecisionRequiresFreshApproval(t *testing.T) {
	r := newReplay(t)
	first := r.stage(t)
	r.request.Key.RequestID, r.request.DecisionID = "request-2", "decision-2"
	r.auth.Key, r.auth.DecisionID = r.request.Key, r.request.DecisionID
	second := r.stage(t)
	if second.ProposalID == first.ProposalID || second.IntentRevision != first.IntentRevision+1 ||
		second.ArgsDigest != first.ArgsDigest {
		t.Fatalf("fresh decision reused the pending approval binding: %+v", second)
	}
	if _, err := r.bridge.Submit(r.ctx, r.request, r.owner, r.approval(first)); !errors.Is(err, actions.ErrConflict) {
		t.Fatalf("submit from the previous decision: %v", err)
	}
	r.count(t, "2", "0")
}

func TestT015HandoffRechecksCurrentRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*replay)
		want   error
	}{
		{"call", func(r *replay) { r.request.Key.OriginalCallKey = "other-call" }, actions.ErrDenied},
		{"decision", func(r *replay) { r.auth.DecisionID = "decision-2" }, plan.ProposalStale},
		{"policy version", func(r *replay) { r.auth.Key.PolicyVersion++ }, plan.ProposalStale},
		{"generation", func(r *replay) { r.auth.Key.ConnectionGeneration++ }, plan.ProposalStale},
		{"scope version", func(r *replay) { r.auth.Key.ScopeVersion++ }, plan.ProposalStale},
		{"tool scope ref", func(r *replay) { r.auth.Tools[0].ScopeRef = "other-scope" }, plan.ProposalStale},
		{"evidence version", func(r *replay) { r.auth.Evidence = []plan.ProposalEvidenceRef{{Ref: "sample", Version: 2}} }, plan.ProposalDenied},
		{"arguments", func(r *replay) { r.request.Input = "Q2" }, plan.ProposalConflict},
		{"prohibition", func(r *replay) {
			r.request.Restrictions = []plan.ProposalRestriction{{Target: "reports", Purpose: "dispatch", Uncertainty: "none"}}
		}, actions.ErrDenied},
		{"canceled", func(r *replay) { r.auth.Canceled = true }, plan.ProposalCanceled},
		{"revoked", func(r *replay) { r.scopes.Revoke(r.request.Key.OriginalCallKey, 2) }, actions.ErrDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReplay(t)
			a := r.approval(r.stage(t))
			tc.change(r)
			if _, err := r.bridge.Submit(r.ctx, r.request, r.owner, a); !errors.Is(err, tc.want) {
				t.Fatalf("submit = %v, want %v", err, tc.want)
			}
			r.count(t, "1", "0")
		})
	}
}

func TestT015HandoffRejectsUnsupportedDependency(t *testing.T) {
	r := newReplay(t)
	r.request.Dependencies = []string{"prior-step"}
	r.auth.Dependencies = r.request.Dependencies
	if candidate, err := r.planner.Plan(r.ctx, r.request); err != nil || len(candidate.Dependencies) != 1 {
		t.Fatalf("expected a planner candidate carrying its prerequisite: %+v, %v", candidate, err)
	}
	if _, err := r.bridge.Propose(r.ctx, r.request); !errors.Is(err, plan.ProposalUncertain) {
		t.Fatalf("unmappable prerequisite: %v", err)
	}
	r.count(t, "0", "0")
}
