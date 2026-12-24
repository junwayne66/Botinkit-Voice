package access

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Host supplies C04 facts from the authenticated host and its responsible
// cleanup targets. Call IDs are assigned by the server.
type Host interface {
	// VerifiedScope derives the grant and endpoint capability from the trusted session for call.
	VerifiedScope(ctx context.Context, call string) (Scope, error)
	AccessChange(ctx context.Context, call string) (AccessChanged, []CleanupAction, error)
	AccessReceipt(ctx context.Context, eventID string, action CleanupAction) (AccessReceipt, error)
}

// Ingress applies host facts to the call registry and tracks cleanup in memory.
type Ingress struct {
	registry *Registry
	host     Host
	mu       sync.Mutex
	changes  map[string]cleanupEvent
}

func NewIngress(registry *Registry, host Host) *Ingress {
	return &Ingress{registry: registry, host: host, changes: make(map[string]cleanupEvent)}
}

func (i *Ingress) Bind(ctx context.Context, call string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if call == "" {
		return ErrDenied
	}
	scope, err := i.host.VerifiedScope(ctx, call)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err != nil {
		return err
	}
	if !validC04List(scope.Actions) || !validC04List(scope.Sources) || !validC04List(scope.Destinations) {
		return ErrDenied
	}
	return i.registry.Bind(call, scope)
}

// Resolve checks the operation's server-selected purpose and private endpoint requirement.
func (i *Ingress) Resolve(call, purpose, action string, requirePrivate bool) (Scope, error) {
	scope, err := i.registry.Resolve(call, action)
	if err != nil {
		return Scope{}, err
	}
	if scope.Purpose != purpose || (requirePrivate && !scope.Private) {
		return Scope{}, ErrDenied
	}
	return scope, nil
}

// Revoke applies an effective host change to its matching call binding and
// returns the C04 event for the affected consumers.
func (i *Ingress) Revoke(ctx context.Context, call string) (AccessChanged, error) {
	if err := ctx.Err(); err != nil {
		return AccessChanged{}, err
	}
	if call == "" {
		return AccessChanged{}, ErrDenied
	}
	change, actions, err := i.host.AccessChange(ctx, call)
	if err != nil {
		return AccessChanged{}, err
	}
	if !change.valid() {
		return AccessChanged{}, ErrDenied
	}
	plan := make(map[CleanupAction]AccessReceipt, len(actions))
	for _, action := range actions {
		// Incomplete targets remain pending. They cannot veto revocation.
		plan[action] = AccessReceipt{}
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return AccessChanged{}, err
	}
	if prior, ok := i.changes[change.EventID]; ok {
		if prior.call != call || !prior.change.same(change) {
			return AccessChanged{}, ErrDenied
		}
		return prior.change.clone(), nil
	}
	if !i.registry.revokeChange(call, change) {
		return AccessChanged{}, ErrDenied
	}
	i.changes[change.EventID] = cleanupEvent{call: call, change: change.clone(), receipts: plan}
	return change.clone(), nil
}

// Check identity and advance the version under the same registry lock so a
// change for a previous speaker cannot invalidate the current binding.
func (r *Registry) revokeChange(call string, change AccessChanged) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	scope := r.calls[call]
	if scope.Subject != change.Subject || scope.Workspace != change.Workspace ||
		scope.Purpose != change.Purpose || change.ScopeVersion <= scope.Version {
		return false
	}
	scope.revoked.Store(true)
	// Keep the binding identity for later cleanup events, never its rights.
	r.calls[call] = Scope{Subject: scope.Subject, Workspace: scope.Workspace, Purpose: scope.Purpose,
		Version: change.ScopeVersion, revoked: scope.revoked}
	return true
}

func validC04List(values []string) bool {
	if values == nil {
		return false
	}
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			return false
		}
		seen[value] = true
	}
	return true
}

func (c AccessChanged) valid() bool {
	return c.EventID != "" && c.Subject != "" && c.Workspace != "" && c.Purpose != "" &&
		c.ScopeVersion > 0 && c.Reason != "" && !c.EffectiveAt.IsZero() &&
		!c.EffectiveAt.After(time.Now()) && validC04List(c.AffectedRefs)
}

func (c AccessChanged) clone() AccessChanged {
	c.AffectedRefs = slices.Clone(c.AffectedRefs)
	return c
}

func (c AccessChanged) same(other AccessChanged) bool {
	return c.EventID == other.EventID && c.Subject == other.Subject && c.Workspace == other.Workspace &&
		c.Purpose == other.Purpose && c.ScopeVersion == other.ScopeVersion && c.Reason == other.Reason &&
		c.EffectiveAt.Equal(other.EffectiveAt) && slices.Equal(c.AffectedRefs, other.AffectedRefs)
}
