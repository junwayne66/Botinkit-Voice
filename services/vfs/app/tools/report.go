package tools

import (
	"context"
	"errors"
	"io/fs"
	"regexp"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/reports"
)

var quarterPattern = regexp.MustCompile(`^(?:[0-9]{4}-)?Q[1-4]$`)

type Report = reports.Report

type Reports struct {
	catalog *Catalog
	store   *reports.Store
}

func NewReports(c *Catalog, dir, destination string, retention time.Duration) (*Reports, error) {
	if c == nil {
		return nil, ErrInvalid
	}
	store, err := reports.New(dir, destination, retention)
	if err != nil {
		return nil, err
	}
	return &Reports{catalog: c, store: store}, nil
}

func (r *Reports) Registration(scopeRef string, s access.Scope, refs []string) (ToolRegistration, error) {
	if !requestID(scopeRef) || r.store.Authorize(s, refs, "task.propose") != nil {
		return ToolRegistration{}, access.ErrDenied
	}
	reg, err := r.catalog.reportRegistration(refs)
	if err != nil {
		return ToolRegistration{}, err
	}
	reg.ScopeRef, reg.ResultOwner = scopeRef, s.Subject
	return reg, nil
}

// Invoke is the C05 worker adapter for the task returned by Ledger.Claim.
func (r *Reports) Invoke(ctx context.Context, s access.Scope, t actions.Task) (actions.Receipt, error) {
	if !reportOperation(t) || t.State != "dispatched" || t.TaskVersion <= 1 || t.LeaseVersion != 1 ||
		len(t.Args) != 1 || !quarterPattern.MatchString(t.Args["quarter"]) || t.ArgsDigest != contractDigest(t.Args) {
		return actions.Receipt{}, ErrInvalid
	}
	reg, err := r.catalog.reportRegistration(t.Sources)
	if err != nil || t.Contract != reg.Contract {
		return actions.Receipt{}, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(reg.Spec.TimeoutMS)*time.Millisecond)
	defer cancel()
	// An existing original can be reconciled even if the write was canceled.
	ref, err := r.store.Lookup(context.WithoutCancel(ctx), s, t)
	if !errors.Is(err, fs.ErrNotExist) {
		return reportReceipt(t, ref, err)
	}
	if err := ctx.Err(); err != nil {
		return actions.Receipt{}, err
	}
	if t.CancelRequested {
		return actions.Receipt{}, context.Canceled
	}
	sources, err := r.retrieveSources(ctx, s, t)
	if errors.Is(err, errSourceUnavailable) {
		return result(t, "failed", "source-unavailable", nil), nil
	}
	if err != nil {
		return actions.Receipt{}, err
	}
	ref, err = r.store.Publish(ctx, s, t, sources)
	return reportReceipt(t, ref, err)
}

var errSourceUnavailable = errors.New("source unavailable before publication")

func (r *Reports) retrieveSources(ctx context.Context, s access.Scope, t actions.Task) ([]Document, error) {
	sources := make([]Document, 0, len(t.Sources))
	for _, ref := range t.Sources {
		doc, err := r.catalog.retrieve(ctx, s, ref, t.Args["quarter"])
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if denied := r.store.Authorize(s, t.Sources, "task.execute"); denied != nil {
				return nil, denied
			}
			if errors.Is(err, actions.ErrUnknown) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, errSourceUnavailable
		}
		sources = append(sources, doc)
	}
	return sources, nil
}

func result(t actions.Task, status, proof string, ref *actions.ReportRef) actions.Receipt {
	return actions.Receipt{TaskID: t.TaskID, StepID: t.StepID, OperationID: t.OperationID, IdempotencyKey: t.IdempotencyKey, ReceiptID: "report-" + t.OperationID, Provider: t.ToolRef, Revision: t.Revision, BusinessVersion: 1, Status: status, ProofRef: proof, Report: ref}
}

func reportOperation(t actions.Task) bool {
	return t.ToolRef == reportToolRef && t.DispatchCount == 1 && t.Revision > 0 &&
		requestID(t.TaskID) && requestID(t.StepID) && requestID(t.OperationID) && requestID(t.IdempotencyKey)
}

func reportReceipt(t actions.Task, ref actions.ReportRef, err error) (actions.Receipt, error) {
	if errors.Is(err, fs.ErrNotExist) {
		err = ErrEvidence
	}
	if err != nil {
		return actions.Receipt{}, err
	}
	return result(t, "succeeded", "sha256-bytes-v1:"+ref.Digest, &ref), nil
}

func (r *Reports) Lookup(ctx context.Context, s access.Scope, t actions.Task) (actions.Receipt, error) {
	if !reportOperation(t) {
		return actions.Receipt{}, ErrInvalid
	}
	ref, err := r.store.Lookup(ctx, s, t)
	return reportReceipt(t, ref, err)
}

func (r *Reports) Reopen(ctx context.Context, l *actions.Ledger, s access.Scope, taskID string) (Report, error) {
	return r.store.Reopen(ctx, l, s, taskID)
}
