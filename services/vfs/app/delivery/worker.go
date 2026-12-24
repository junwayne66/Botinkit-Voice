package delivery

import (
	"context"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
)

// Run starts the ledger's delivery lane for the lifetime of the service.
// Resolve supplies the current private receiver grant, including after hangup.
func (a *Adapter) Run(ctx context.Context, resolve func(callID, action string) (access.Scope, error)) error {
	return a.ledger.Run(ctx, actions.Handlers{Resolve: resolve, Deliver: a.Deliver})
}
