//go:build cgo

package access_test

import (
	"context"
	"errors"
	"testing"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
)

func TestT035RevocationAtLedger(t *testing.T) {
	fixture, _ := loadC04(t)
	ctx := context.Background()
	ledger, approval := c04Proposal(t, ctx, fixture)
	registry := access.NewRegistry()
	host := c04IngressHost(fixture)
	ingress := access.NewIngress(registry, host)

	scope := fixture.Scope
	publicScope := scope
	publicScope.Private = false
	publicCall := fixture.Call + "/public"
	issued := map[string]access.Scope{fixture.Call: scope, publicCall: publicScope}
	host.scope = func(_ context.Context, call string) (access.Scope, error) {
		scope, ok := issued[call]
		if !ok {
			return access.Scope{}, access.ErrDenied
		}
		return scope, nil
	}
	if err := ingress.Bind(ctx, fixture.Call+"/unissued"); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("unissued call binding = %v", err)
	}
	c04Must(t, ingress.Bind(ctx, publicCall))
	_, err := ingress.Resolve(publicCall, scope.Purpose, "task.propose", false)
	c04Must(t, err)
	for _, action := range []string{"task.approve", "task.read", "task.cancel"} {
		if _, err := ingress.Resolve(publicCall, scope.Purpose, action, true); !errors.Is(err, access.ErrDenied) {
			t.Fatalf("public endpoint %s = %v", action, err)
		}
	}

	c04Must(t, ingress.Bind(ctx, fixture.Call))
	if _, err := ingress.Resolve(fixture.Call, "conversation", "task.approve", true); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("wrong-purpose approval = %v", err)
	}
	owner, err := ingress.Resolve(fixture.Call, scope.Purpose, "task.approve", true)
	c04Must(t, err)
	job, err := ledger.Submit(ctx, owner, approval)
	c04Must(t, err)
	got, err := ledger.Get(ctx, owner, job.TaskID)
	c04Must(t, err)
	if got.TaskID != job.TaskID || got.State != "accepted" {
		t.Fatalf("owner read = %+v", got)
	}

	host.change.Subject = "person-b"
	if _, err := ingress.Revoke(ctx, fixture.Call); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("mismatched change = %v", err)
	}
	c04Must(t, owner.Require("task.read"))
	host.change.Subject = fixture.Change.Subject
	change, err := ingress.Revoke(ctx, fixture.Call)
	c04Must(t, err)

	for _, action := range []string{"task.read", "task.execute"} {
		if _, err := ingress.Resolve(fixture.Call, scope.Purpose, action, true); !errors.Is(err, access.ErrDenied) {
			t.Fatalf("post-revoke resolve %s = %v", action, err)
		}
	}
	if owner.AllowsSource(change.AffectedRefs[0]) || owner.AllowsDestination(fixture.Scope.Destinations[0]) {
		t.Fatal("revoked scope still accepts an old source or destination")
	}
	if _, err := ledger.Get(ctx, owner, job.TaskID); !errors.Is(err, actions.ErrDenied) {
		t.Fatalf("read through old task reference = %v", err)
	}
	if _, err := ledger.Submit(ctx, owner, approval); !errors.Is(err, actions.ErrDenied) {
		t.Fatalf("write through old approval = %v", err)
	}
	if _, err := ledger.Claim(ctx, owner, job.TaskID); !errors.Is(err, actions.ErrDenied) {
		t.Fatalf("dispatch through old scope = %v", err)
	}
	if err := ingress.Bind(ctx, fixture.Call); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("stale trusted rebind = %v", err)
	}

	scope.Version = change.ScopeVersion + 1
	issued[fixture.Call] = scope
	c04Must(t, ingress.Bind(ctx, fixture.Call))
	renewed, err := ingress.Resolve(fixture.Call, scope.Purpose, "task.read", true)
	c04Must(t, err)
	got, err = ledger.Get(ctx, renewed, job.TaskID)
	c04Must(t, err)
	if got.State != "paused" || got.DispatchCount != 0 || got.LeaseVersion != 0 {
		t.Fatalf("revoked work was not paused before dispatch: %+v", got)
	}

	scope.Subject = "person-b"
	scope.Version++
	issued[fixture.Call] = scope
	c04Must(t, ingress.Bind(ctx, fixture.Call))
	_, err = ingress.Revoke(ctx, fixture.Call)
	c04Must(t, err)
	replacement, err := ingress.Resolve(fixture.Call, scope.Purpose, "task.read", true)
	c04Must(t, err)
	if replacement.Subject != scope.Subject || renewed.Require("task.read") == nil {
		t.Fatal("speaker switch did not invalidate the previous binding")
	}
	if _, err := ledger.Get(ctx, replacement, job.TaskID); !errors.Is(err, actions.ErrDenied) {
		t.Fatalf("other person's task reference = %v", err)
	}
}
