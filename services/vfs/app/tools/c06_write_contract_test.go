//go:build cgo

package tools

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
)

func TestC06WriteReplay(t *testing.T) {
	var cases struct {
		Replay      []c06Case
		WriteReplay struct {
			ToolRef     string `json:"tool_ref"`
			SourceCase  string `json:"source_case"`
			Status      string
			SourceReads int `json:"source_reads"`
			Dispatches  int64
		} `json:"write_replay"`
	}
	toolContract(t, "C06", &cases)
	scenario := cases.WriteReplay
	var source Document
	for _, r := range cases.Replay {
		if r.Name == scenario.SourceCase {
			source = r.Document
		}
	}
	if source == (Document{}) {
		t.Fatal("missing registered source fixture", scenario.SourceCase)
	}

	ctx := context.Background()
	reports, files, ledger, scope, claim := c07Run(t, t.TempDir(), source)
	if claim.ToolRef != scenario.ToolRef || claim.TaskVersion <= 1 || claim.LeaseVersion < 1 || claim.DispatchCount != scenario.Dispatches {
		t.Fatal("missing versioned C05 claim", claim)
	}
	for _, ref := range []string{strings.SplitN(claim.ToolRef, "@", 2)[0], "report@2"} {
		job := claim
		job.ToolRef = ref
		if got, err := reports.Invoke(ctx, scope, job); !errors.Is(err, ErrInvalid) || got != (actions.Receipt{}) {
			t.Fatal("unregistered report tool reached the writer", ref, got, err)
		}
	}
	expired, revoked := scope, scope
	expired.ExpiresAt = time.Unix(1, 0)
	revoked.Sources = nil
	for _, denied := range []access.Scope{expired, revoked} {
		if got, err := reports.Invoke(ctx, denied, claim); !errors.Is(err, access.ErrDenied) || got != (actions.Receipt{}) {
			t.Fatal("denied write returned a receipt", got, err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := reports.Invoke(canceled, scope, claim); !errors.Is(err, context.Canceled) || got != (actions.Receipt{}) {
		t.Fatal("canceled write returned a receipt", got, err)
	}
	if got, err := reports.Lookup(ctx, scope, claim); !errors.Is(err, ErrEvidence) || got != (actions.Receipt{}) || files.opens != 0 {
		t.Fatal("lookup before publish produced evidence or retrieved a source", got, err, files.opens)
	}

	first, err := reports.Invoke(ctx, scope, claim)
	toolCheck(t, err)
	if first.TaskID != claim.TaskID || first.StepID != claim.StepID || first.OperationID != claim.OperationID ||
		first.IdempotencyKey != claim.IdempotencyKey || first.Provider != claim.ToolRef || first.Revision != claim.Revision ||
		first.Status != scenario.Status || first.Report == nil || !first.Report.Verified ||
		first.Report.OperationID != claim.OperationID || first.ProofRef != "sha256-bytes-v1:"+first.Report.Digest {
		t.Fatal("publish returned an unbound C05 receipt", first)
	}
	for _, denied := range []access.Scope{expired, revoked} {
		if got, err := reports.Lookup(ctx, denied, claim); !errors.Is(err, access.ErrDenied) || got != (actions.Receipt{}) {
			t.Fatal("denied lookup returned a receipt", got, err)
		}
	}
	wrong := claim
	wrong.Args = map[string]string{"quarter": "Q4"}
	if got, err := reports.Lookup(ctx, scope, wrong); !errors.Is(err, ErrEvidence) || got != (actions.Receipt{}) {
		t.Fatal("changed arguments reused an original operation", got, err)
	}
	toolCheck(t, ledger.EndCall(ctx, claim.CallID))
	scope.Actions = append(scope.Actions, "task.cancel")
	stopping, err := ledger.Cancel(ctx, scope, claim.TaskID)
	toolCheck(t, err)
	if stopping.State != "cancel_requested" {
		t.Fatal("cancel did not preserve the outstanding operation", stopping)
	}
	lookup, err := reports.Lookup(ctx, scope, claim)
	toolCheck(t, err)
	if !reflect.DeepEqual(lookup, first) || files.opens != scenario.SourceReads {
		t.Fatal("lookup after lost ACK retrieved sources or changed the receipt", lookup, first, files.opens)
	}
	done, err := ledger.Record(ctx, scope, lookup)
	toolCheck(t, err)
	late, err := ledger.Record(ctx, scope, first)
	toolCheck(t, err)
	if done.State != scenario.Status || done.DispatchCount != scenario.Dispatches ||
		!reflect.DeepEqual(done.Report, first.Report) || !reflect.DeepEqual(late, done) {
		t.Fatal("late receipt changed the terminal fact", done, late)
	}
}

// P0 peer with separate counters for read callbacks and would-be writes.
// A write requires a C05 claim. A C06 read input cannot carry one.
type c06Registration struct {
	Ref              string `json:"tool_ref"`
	Contract, Effect string
	Input            string `json:"input_schema"`
}
type c06Request struct {
	Ref              string `json:"tool_ref"`
	Method, Contract string
}

func c06Invoke(registry map[string]c06Registration, req c06Request, ports map[string]func()) error {
	entry, ok := registry[req.Ref]
	if !ok || entry.Contract != req.Contract || req.Method != "invoke" || entry.Effect != "read" || entry.Input != "ReadInput" {
		return access.ErrDenied
	}
	ports[req.Ref]()
	return nil
}

func TestC06InvokeBinding(t *testing.T) {
	var cases struct {
		Direct struct{ Valid []c06Registration }
		Replay []struct {
			Request    c06Request
			ReadCalls  int  `json:"read_calls"`
			Dispatches *int `json:"dispatches"`
			Status     string
		} `json:"invoke_replay"`
	}
	toolContract(t, "C06", &cases)
	registered := map[string]c06Registration{}
	for _, entry := range cases.Direct.Valid {
		if entry.Effect != "" {
			registered[entry.Ref] = entry
		}
	}
	tested := map[string]bool{}
	for _, c := range cases.Replay {
		req := c.Request
		tested[req.Ref] = true
		t.Run(req.Ref, func(t *testing.T) {
			entry, ok := registered[req.Ref]
			if !ok || entry.Contract != req.Contract || req.Method != "invoke" {
				t.Fatal("unbound test case")
			}
			reads, dispatches := 0, 0
			ports := map[string]func(){}
			for ref, e := range registered {
				if e.Effect == "write" {
					ports[ref] = func() { dispatches++ }
				} else {
					ports[ref] = func() { reads++ }
				}
			}
			err := c06Invoke(registered, req, ports)
			if entry.Effect == "write" {
				if c.Status != "denied" || !errors.Is(err, access.ErrDenied) || reads != 0 || dispatches != 0 {
					t.Fatal("invoke admitted or redirected a registered write", err, reads, dispatches)
				}
			} else if c.Status != "succeeded" || err != nil || reads != 1 {
				t.Fatal("positive control failed", err)
			}
			if c.Dispatches == nil || dispatches != *c.Dispatches || reads != c.ReadCalls {
				t.Fatal("callback counts differ", reads, dispatches)
			}
		})
	}
	writes := 0
	for ref, e := range registered {
		if e.Effect == "write" && tested[ref] {
			writes++
		}
	}
	if writes < 2 {
		t.Fatal("need two distinct registered writers")
	}
}
