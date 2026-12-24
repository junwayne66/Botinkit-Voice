// Package run connects the A2 background worker to trusted C06 tool adapters.
package run

import (
	"context"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
)

type Method string

const (
	Invoke Method = "invoke"
	Lookup Method = "lookup"
	Cancel Method = "cancel"
)

// Binding is the selected C06 registration and its operation for one method.
// Adapters respect the deadline and verify evidence. Invoke makes one attempt,
// Lookup is read-only, and a Cancel acknowledgment is only a control receipt.
type Binding struct {
	ToolRef   string
	Contract  string
	Timeout   time.Duration
	Operation actions.Operation
}

type Ports struct {
	ResolveScope func(callID, action string) (access.Scope, error)
	// BindTool checks the registered input and target against the grant without
	// calling the tool. Invoke selects the current registration. Lookup and
	// Cancel select the original binding and operate on the supplied keys.
	// A nil operation means the selected method is unsupported.
	BindTool func(context.Context, access.Scope, actions.Task, Method) (Binding, error)
}

// Run uses the ledger's existing bounded task lane. Start one task worker service
// for this ledger. The current ledger's CheckDispatch requires a private task.read grant
// alongside task.execute to check the claim immediately before invoke.
func Run(ctx context.Context, ledger *actions.Ledger, ports Ports) error {
	if ledger == nil || ports.ResolveScope == nil || ports.BindTool == nil {
		return actions.ErrInvalid
	}
	return ledger.Run(ctx, actions.Handlers{
		Resolve: ports.ResolveScope,
		Invoke:  ports.operation(ledger, Invoke),
		Lookup:  ports.operation(ledger, Lookup),
		Cancel:  ports.operation(ledger, Cancel),
	})
}

func (p Ports) operation(ledger *actions.Ledger, method Method) actions.Operation {
	return func(ctx context.Context, claimedScope access.Scope, task actions.Task) (actions.Receipt, error) {
		binding, err := p.binding(ctx, claimedScope, task, method)
		if err != nil {
			return actions.Receipt{}, err
		}
		scope, err := p.currentScope(task.CallID, claimedScope)
		if err != nil {
			return actions.Receipt{}, err
		}
		req, stop := context.WithTimeout(ctx, min(binding.Timeout, time.Until(scope.ExpiresAt)))
		defer stop()
		if method == Invoke {
			task, err = ledger.CheckDispatch(req, scope, task)
			if err != nil {
				return actions.Receipt{}, err
			}
		}
		if err := req.Err(); err != nil {
			return actions.Receipt{}, err
		}
		if err := scope.Require("task.execute"); err != nil {
			return actions.Receipt{}, err
		}

		receipt, err := binding.Operation(req, scope, task)
		if err != nil {
			return actions.Receipt{}, err
		}
		switch receipt.Status {
		case "not_executed":
			// Record would make the task dispatchable without a new approval gate.
			return actions.Receipt{}, actions.ErrUnknown
		case "succeeded", "failed", "canceled":
			// A verified terminal receipt may arrive after the request deadline.
			return receipt, nil
		default:
			if err := req.Err(); err != nil {
				return actions.Receipt{}, err
			}
			return receipt, nil
		}
	}
}

func (p Ports) binding(ctx context.Context, scope access.Scope, task actions.Task, method Method) (Binding, error) {
	binding, err := p.BindTool(ctx, scope, task, method)
	if err == nil && method == Cancel && binding.Operation == nil {
		binding, err = p.BindTool(ctx, scope, task, Lookup)
	}
	if err != nil {
		return Binding{}, err
	}
	if binding.Operation == nil {
		return Binding{}, actions.ErrUnknown
	}
	if binding.ToolRef != task.ToolRef || binding.Contract != task.Contract || binding.Timeout < time.Millisecond || binding.Timeout > 30*time.Second {
		return Binding{}, actions.ErrDenied
	}
	return binding, nil
}

func (p Ports) currentScope(callID string, claimed access.Scope) (access.Scope, error) {
	scope, err := p.ResolveScope(callID, "task.execute")
	if err != nil || scope.Version != claimed.Version || scope.Subject != claimed.Subject ||
		scope.Workspace != claimed.Workspace || scope.Purpose != claimed.Purpose || scope.Device != claimed.Device {
		return access.Scope{}, actions.ErrDenied
	}
	return scope, nil
}
