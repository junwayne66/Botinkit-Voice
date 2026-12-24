package access_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"vfs.local/server/app/access"
)

type c04Host struct {
	scope          func(context.Context, string) (access.Scope, error)
	change         access.AccessChanged
	plan           []access.CleanupAction
	receipt        access.AccessReceipt
	receiptLookups int
}

func (h *c04Host) VerifiedScope(ctx context.Context, call string) (access.Scope, error) {
	return h.scope(ctx, call)
}

func (h *c04Host) AccessChange(context.Context, string) (access.AccessChanged, []access.CleanupAction, error) {
	return h.change, h.plan, nil
}

func (h *c04Host) AccessReceipt(context.Context, string, access.CleanupAction) (access.AccessReceipt, error) {
	h.receiptLookups++
	return h.receipt, nil
}

func c04IngressHost(fixture c04Cases) *c04Host {
	change := fixture.Change
	host := &c04Host{
		scope: func(context.Context, string) (access.Scope, error) { return fixture.Scope, nil },
		change: access.AccessChanged{
			EventID: change.EventID, Subject: change.Subject, Workspace: change.Workspace, Purpose: change.Purpose,
			ScopeVersion: change.ScopeVersion, Reason: change.Reason, AffectedRefs: change.AffectedRefs, EffectiveAt: change.EffectiveAt,
		},
	}
	for _, action := range fixture.Cleanup.Applicable {
		host.plan = append(host.plan, access.CleanupAction{Target: action.Target, Action: action.Action})
	}
	return host
}

func TestT035TrustedBinding(t *testing.T) {
	fixture, now := loadC04(t)
	for _, row := range fixture.Bindings {
		t.Run(row.Name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if row.Fault == "canceled" {
				cancel()
			}
			registry := access.NewRegistry()
			calls := 0
			host := &c04Host{scope: func(_ context.Context, call string) (access.Scope, error) {
				calls++
				if call != fixture.Call {
					t.Fatalf("host received call %q, want %q", call, fixture.Call)
				}
				scope := row.scope(fixture.Scope)
				if row.ExpiresInMS != nil {
					scope.ExpiresAt = now.Add(time.Duration(*row.ExpiresInMS) * time.Millisecond)
				}
				switch row.Fault {
				case "unattributed":
					scope.Subject = ""
				case "untrusted":
					scope.Verified = false
				case "unavailable":
					return access.Scope{}, c04VerifierUnavailable
				case "deadline":
					return access.Scope{}, context.DeadlineExceeded
				case "late":
					cancel()
				}
				return scope, nil
			}}
			ingress := access.NewIngress(registry, host)
			err := ingress.Bind(ctx, fixture.Call)
			expected := map[string]error{
				"bound": nil, "denied": access.ErrDenied, "unavailable": c04VerifierUnavailable,
				"canceled": context.Canceled, "deadline": context.DeadlineExceeded,
			}
			want, known := expected[row.Want]
			if !known || !errors.Is(err, want) || calls != row.VerifierCalls {
				t.Fatalf("bind error/verifier calls = %v/%d, want %s/%d", err, calls, row.Want, row.VerifierCalls)
			}
			bound, err := registry.Resolve(fixture.Call, "task.read")
			if want != nil {
				if !errors.Is(err, access.ErrDenied) {
					t.Fatalf("failed binding left an active scope: %+v, %v", bound, err)
				}
				return
			}
			wantScope := row.scope(fixture.Scope)
			if err != nil || bound.Subject != wantScope.Subject || bound.Workspace != wantScope.Workspace ||
				bound.Device != wantScope.Device || bound.Purpose != wantScope.Purpose || bound.Private != wantScope.Private {
				t.Fatalf("binding differs from host result: %+v, %v", bound, err)
			}
		})
	}
}

func TestT035CleanupReplay(t *testing.T) {
	fixture, _ := loadC04(t)
	ctx := context.Background()
	registry := access.NewRegistry()
	host := c04IngressHost(fixture)
	ingress := access.NewIngress(registry, host)
	if err := ingress.Bind(ctx, fixture.Call); err != nil {
		t.Fatal(err)
	}
	change, err := ingress.Revoke(ctx, fixture.Call)
	if err != nil || change.EventID != fixture.Change.EventID || change.ScopeVersion != fixture.Change.ScopeVersion {
		t.Fatalf("revoke = %+v, %v", change, err)
	}
	if _, complete := ingress.CleanupProgress(change.EventID); complete {
		t.Fatal("cleanup complete before any receipt arrived")
	}
	first := fixture.Cleanup.Steps[0].Receipt
	firstAction := access.CleanupAction{Target: first.Target, Action: first.Action}
	host.receipt = access.AccessReceipt{
		CleanupAction: firstAction, EventID: first.EventID, ScopeVersion: first.ScopeVersion, Status: first.Status,
	}
	if err := ingress.RecordReceipt(ctx, change.EventID, firstAction); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("confirmed receipt without proof = %v", err)
	}
	for i, step := range fixture.Cleanup.Steps {
		r := step.Receipt
		action := access.CleanupAction{Target: r.Target, Action: r.Action}
		host.receipt = access.AccessReceipt{
			CleanupAction: action, EventID: r.EventID, ScopeVersion: r.ScopeVersion, Status: r.Status, ProofRef: r.ProofRef,
		}
		if err := ingress.RecordReceipt(ctx, change.EventID, action); err != nil && !errors.Is(err, access.ErrDenied) {
			t.Fatalf("receipt step %d: %v", i, err)
		}
		progress, complete := ingress.CleanupProgress(change.EventID)
		confirmed := 0
		for _, receipt := range progress {
			if receipt.Status == "confirmed" && receipt.ProofRef != "" {
				confirmed++
			}
		}
		if len(progress) != len(host.plan) || confirmed != step.Confirmed || complete != (step.Confirmed == len(host.plan)) {
			t.Fatalf("step %d: applicable/confirmed/complete = %d/%d/%t, want %d/%d/%t", i, len(progress), confirmed, complete,
				len(host.plan), step.Confirmed, step.Confirmed == len(host.plan))
		}
	}
	if _, err := ingress.Revoke(ctx, fixture.Call); err != nil {
		t.Fatalf("duplicate revocation = %v", err)
	}
	host.receipt = access.AccessReceipt{
		CleanupAction: firstAction, EventID: first.EventID, ScopeVersion: first.ScopeVersion, Status: "failed", ProofRef: "synthetic-late-failure",
	}
	if err := ingress.RecordReceipt(ctx, change.EventID, firstAction); err != nil {
		t.Fatal(err)
	}
	progress, complete := ingress.CleanupProgress(change.EventID)
	if !complete || progress[firstAction].ProofRef != first.ProofRef {
		t.Fatalf("replay or late failure erased cleanup evidence: %+v", progress)
	}
}

func TestT035RevocationDoesNotWaitForCleanup(t *testing.T) {
	fixture, _ := loadC04(t)
	ctx := context.Background()
	registry := access.NewRegistry()
	host := c04IngressHost(fixture)
	ingress := access.NewIngress(registry, host)
	if err := ingress.Bind(ctx, fixture.Call); err != nil {
		t.Fatal(err)
	}
	old, err := registry.Resolve(fixture.Call, "task.read")
	if err != nil {
		t.Fatal(err)
	}
	host.plan = append(host.plan, access.CleanupAction{Target: "memory"})
	change, err := ingress.Revoke(ctx, fixture.Call)
	if !errors.Is(old.Require("task.read"), access.ErrDenied) {
		t.Fatal("unresolved cleanup left old grant active")
	}
	if err != nil || change.EventID != fixture.Change.EventID {
		t.Fatalf("missing access event: %v", err)
	}
	if _, complete := ingress.CleanupProgress(change.EventID); complete {
		t.Fatal("incomplete target treated as confirmed")
	}
}

func TestT035ReceiptLookupRequiresApplicableAction(t *testing.T) {
	fixture, _ := loadC04(t)
	ctx := context.Background()
	host := c04IngressHost(fixture)
	ingress := access.NewIngress(access.NewRegistry(), host)
	if err := ingress.Bind(ctx, fixture.Call); err != nil {
		t.Fatal(err)
	}
	change, err := ingress.Revoke(ctx, fixture.Call)
	if err != nil {
		t.Fatal(err)
	}
	registered := host.plan[0]
	if err := ingress.RecordReceipt(ctx, "unknown-event", registered); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("unknown event = %v", err)
	}
	other := access.CleanupAction{Target: registered.Target, Action: "unregistered-action"}
	if err := ingress.RecordReceipt(ctx, change.EventID, other); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("unregistered action = %v", err)
	}
	if host.receiptLookups != 0 {
		t.Fatalf("inapplicable receipts triggered %d host lookups", host.receiptLookups)
	}
}

func TestT035SuccessiveChanges(t *testing.T) {
	fixture, _ := loadC04(t)
	ctx := context.Background()
	reg := access.NewRegistry()
	host := c04IngressHost(fixture)
	in := access.NewIngress(reg, host)
	if err := in.Bind(ctx, fixture.Call); err != nil {
		t.Fatal(err)
	}
	old, err := reg.Resolve(fixture.Call, "task.read")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		host.change.EventID = id
		change, err := in.Revoke(ctx, fixture.Call)
		if err != nil || change.EventID != id {
			t.Fatalf("event %q: %v", id, err)
		}
		if old.Require("task.read") == nil {
			t.Fatal("revoked view remained usable")
		}
		if _, err := reg.Resolve(fixture.Call, "task.read"); err == nil {
			t.Fatal("revoked binding still readable")
		}
		host.change.ScopeVersion++
	}
	host.change.Subject = "other"
	host.change.EventID = "third"
	if _, err := in.Revoke(ctx, fixture.Call); !errors.Is(err, access.ErrDenied) {
		t.Fatal("change for wrong subject accepted")
	}
}
