package memoryadapter

import (
	"context"

	"vfs.local/memory"
	"vfs.local/server/app/access"
)

// Export runs under a fresh host grant, independent of a call's capture or
// write lifetime. The host delivers the returned bytes only to that private UI.
func Export(ctx context.Context, engine *memory.Engine, registry *access.Registry, b Binding) ([]byte, error) {
	g, err := registry.Resolve(b.OriginalCallKey, "memory.export")
	if err != nil {
		return nil, err
	}
	return engine.Export(ctx, memory.Scope{
		Subject: g.Subject, Workspace: g.Workspace, Purpose: g.Purpose, Version: g.Version, AuthorityEpoch: b.AuthorityEpoch,
		Consent: b.Consent, Private: g.Private, Verified: g.Verified, Actions: g.Actions, Sources: g.Sources, ExpiresAt: g.ExpiresAt,
		Check: g.Require,
	})
}
