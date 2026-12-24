// Package handoff maps a single report candidate to the existing action ledger.
package handoff

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/harness/plan"
	"vfs.local/server/app/tools"
)

// Handoff is the report proposer for one serialized call replay. The trusted
// caller owns the current WorkRequest, approval ingress and call controls.
type Handoff struct {
	ledger      *actions.Ledger
	scopes      *access.Registry
	planner     *plan.ProposalPlanner
	catalog     *tools.Catalog
	callID      string
	destination string
	pending     map[string]pendingReport
}

type pendingReport struct {
	proposal actions.Proposal
	key      plan.ProposalKey
	decision string
	pin      plan.ProposalToolPin
	scope    access.Scope
}

func New(ledger *actions.Ledger, scopes *access.Registry, planner *plan.ProposalPlanner, catalog *tools.Catalog, callID, destination string) *Handoff {
	return &Handoff{ledger: ledger, scopes: scopes, planner: planner, catalog: catalog,
		callID: callID, destination: destination, pending: make(map[string]pendingReport)}
}

// Propose creates a pending ledger proposal for the current trusted request.
func (h *Handoff) Propose(ctx context.Context, req plan.ProposalWorkRequest) (actions.Proposal, error) {
	ctx, cancel := context.WithDeadline(ctx, req.Key.Deadline)
	defer cancel()
	scope, err := h.scope(req, "task.propose")
	if err != nil {
		return actions.Proposal{}, err
	}
	candidate, err := h.planner.Plan(ctx, req)
	if err != nil {
		return actions.Proposal{}, err
	}
	sources, err := h.reportSources(candidate)
	if err != nil {
		return actions.Proposal{}, err
	}
	previous := h.pending[req.Key.IntentID]
	base := previous.proposal.IntentRevision
	// C05 can replay an identical draft. A different C03 binding needs a
	// fresh intent revision even when the report arguments stay the same.
	if previous.key == candidate.Key && previous.decision == candidate.DecisionID {
		base = previous.proposal.BaseRevision
	}
	p, err := h.ledger.Propose(ctx, scope, actions.Draft{
		CallID: h.callID, IntentID: candidate.Key.IntentID, TurnID: candidate.Key.TurnID,
		Revision: candidate.Key.Revision, BaseRevision: base, ToolRef: candidate.Tool.Ref,
		Contract: candidate.Tool.Contract, Args: candidate.Args, Sources: sources, Destination: h.destination,
	})
	if err != nil {
		return actions.Proposal{}, err
	}
	h.pending[p.IntentID] = pendingReport{
		proposal: p, key: candidate.Key, decision: candidate.DecisionID, pin: candidate.Tool, scope: scope,
	}
	p.Args, p.Sources = maps.Clone(p.Args), slices.Clone(p.Sources)
	return p, nil
}

// Submit consumes an existing approval from the trusted private ingress. The
// current request is read from the serialized call, independently of approval.
func (h *Handoff) Submit(ctx context.Context, current plan.ProposalWorkRequest, approver access.Scope, approval actions.Approval) (actions.Task, error) {
	ctx, cancel := context.WithDeadline(ctx, current.Key.Deadline)
	defer cancel()
	scope, err := h.scope(current, "task.approve")
	if err != nil {
		return actions.Task{}, err
	}
	p, ok := h.pending[current.Key.IntentID]
	if !ok || !scope.Private || !sameBinding(scope, p.scope) || !sameBinding(scope, approver) ||
		approver.Require("task.approve") != nil || !approver.Private || approval.Device != approver.Device {
		return actions.Task{}, actions.ErrDenied
	}
	if approval.ProposalID != p.proposal.ProposalID {
		return actions.Task{}, actions.ErrConflict
	}
	if !approval.ContinueAfterCall {
		return actions.Task{}, actions.ErrCrossCall
	}
	if approval.ExpiresAt <= time.Now().UnixMilli() || approval.ExpiresAt > scope.ExpiresAt.UnixMilli() ||
		approval.ExpiresAt > approver.ExpiresAt.UnixMilli() {
		return actions.Task{}, actions.ErrDenied
	}
	candidate, err := h.planner.Plan(ctx, current)
	if err != nil {
		return actions.Task{}, err
	}
	if candidate.Key != p.key || candidate.DecisionID != p.decision || candidate.Tool != p.pin ||
		candidate.ArgsDigest != p.proposal.ArgsDigest {
		return actions.Task{}, actions.ErrConflict
	}
	if !scope.AllowsDestination(p.proposal.Destination) {
		return actions.Task{}, actions.ErrDenied
	}
	for _, source := range p.proposal.Sources {
		if !scope.AllowsSource(source) {
			return actions.Task{}, actions.ErrDenied
		}
	}
	return h.ledger.Submit(ctx, approver, approval)
}

func (h *Handoff) scope(req plan.ProposalWorkRequest, action string) (access.Scope, error) {
	if req.Key.OriginalCallKey != h.callID || req.Purpose != "make_report" || len(req.Restrictions) != 0 {
		return access.Scope{}, actions.ErrDenied
	}
	if len(req.Dependencies) != 0 {
		return access.Scope{}, plan.ProposalUncertain
	}
	scope, err := h.scopes.Resolve(h.callID, action)
	if err != nil || scope.Version != req.Key.ScopeVersion {
		return access.Scope{}, actions.ErrDenied
	}
	return scope, nil
}

func (h *Handoff) reportSources(p plan.Proposal) ([]string, error) {
	if p.Tool.Ref != "report@1" {
		return nil, actions.ErrDenied
	}
	sources := make([]string, 0, len(p.Evidence))
	for _, ref := range p.Evidence {
		if ref.Ref == "" || strings.Contains(ref.Ref, "@") || ref.Version <= 0 {
			return nil, actions.ErrInvalid
		}
		sources = append(sources, ref.Ref+"@"+strconv.FormatInt(ref.Version, 10))
	}
	contract, err := h.catalog.Contract(sources)
	if err != nil || contract != p.Tool.Contract {
		return nil, actions.ErrDenied
	}
	return sources, nil
}

func sameBinding(a, b access.Scope) bool {
	return a.Subject == b.Subject && a.Workspace == b.Workspace && a.Device == b.Device &&
		a.Purpose == b.Purpose && a.Version == b.Version
}
