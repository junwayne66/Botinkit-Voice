package access_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"vfs.local/server/app/access"
)

type c04Variant struct {
	Name           string   `json:"name"`
	Subject        string   `json:"subject"`
	Workspace      string   `json:"workspace"`
	Purpose        string   `json:"purpose"`
	Device         string   `json:"device"`
	Private        *bool    `json:"private"`
	Version        int64    `json:"version"`
	Sources        []string `json:"sources"`
	Destinations   []string `json:"destinations"`
	ExpiresInMS    *int64   `json:"expires_in_ms"`
	ClaimedSubject string   `json:"claimed_subject"`
	Fault          string   `json:"fault"`
	Want           string   `json:"want"`
	VerifierCalls  int      `json:"verifier_calls"`
}

type c04Change struct {
	EventID      string    `json:"event_id"`
	Subject      string    `json:"subject"`
	Workspace    string    `json:"workspace"`
	Purpose      string    `json:"purpose"`
	ScopeVersion int64     `json:"scope_version"`
	Reason       string    `json:"reason"`
	AffectedRefs []string  `json:"affected_refs"`
	EffectiveAt  time.Time `json:"effective_at"`
}

type c04Target struct {
	Target string `json:"target"`
	Action string `json:"action"`
}

type c04Receipt struct {
	c04Target
	EventID      string `json:"event_id"`
	ScopeVersion int64  `json:"scope_version"`
	Status       string `json:"status"`
	ProofRef     string `json:"proof_ref"`
}

type c04Cases struct {
	Call      string       `json:"call"`
	Scope     access.Scope `json:"scope"`
	ScopeTTL  int64        `json:"scope_ttl_ms"`
	Bindings  []c04Variant `json:"bindings"`
	Approvals []c04Variant `json:"approvals"`
	Change    c04Change    `json:"change"`
	Lifecycle []struct {
		Name        string `json:"name"`
		Want        string `json:"want"`
		InvokeCalls int32  `json:"invoke_calls"`
		LookupCalls int32  `json:"lookup_calls"`
	} `json:"lifecycle"`
	Cleanup struct {
		Applicable []c04Target `json:"applicable"`
		Steps      []struct {
			Receipt   c04Receipt `json:"receipt"`
			Confirmed int        `json:"confirmed"`
		} `json:"steps"`
	} `json:"cleanup"`
}

func loadC04(t *testing.T) (c04Cases, time.Time) {
	t.Helper()
	raw, err := os.ReadFile("../../../../contracts/v1/cases/C04.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Replay c04Cases `json:"replay"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Replay.Call == "" || fixture.Replay.ScopeTTL <= 0 ||
		len(fixture.Replay.Bindings) == 0 || len(fixture.Replay.Approvals) == 0 || len(fixture.Replay.Lifecycle) == 0 {
		t.Fatal("incomplete C04 replay fixture")
	}
	now := time.Now()
	fixture.Replay.Scope.ExpiresAt = now.Add(time.Duration(fixture.Replay.ScopeTTL) * time.Millisecond)
	return fixture.Replay, now
}

func (v c04Variant) scope(base access.Scope) access.Scope {
	if v.Subject != "" {
		base.Subject = v.Subject
	}
	if v.Workspace != "" {
		base.Workspace = v.Workspace
	}
	if v.Purpose != "" {
		base.Purpose = v.Purpose
	}
	if v.Device != "" {
		base.Device = v.Device
	}
	if v.Private != nil {
		base.Private = *v.Private
	}
	if v.Version != 0 {
		base.Version = v.Version
	}
	if v.Sources != nil {
		base.Sources = v.Sources
	}
	if v.Destinations != nil {
		base.Destinations = v.Destinations
	}
	return base
}

var c04VerifierUnavailable = errors.New("synthetic verifier unavailable")

// This test-only driver models the missing identity ingress. Its request payload
// carries an untrusted claim. Only the server-keyed verifier result reaches Bind.
func c04Bind(ctx context.Context, registry *access.Registry, call string, _ string, verify func(context.Context, string) (access.Scope, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	scope, err := verify(ctx, call)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return registry.Bind(call, scope)
}

func TestC04ProducerReplay(t *testing.T) {
	fixture, now := loadC04(t)
	for _, row := range fixture.Bindings {
		t.Run(row.Name, func(t *testing.T) {
			registry := access.NewRegistry()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if row.Fault == "canceled" {
				cancel()
			}
			calls := 0
			err := c04Bind(ctx, registry, fixture.Call, row.ClaimedSubject, func(ctx context.Context, call string) (access.Scope, error) {
				calls++
				if call != fixture.Call {
					t.Fatalf("verifier key %q, want %q", call, fixture.Call)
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
			})
			expected := map[string]error{
				"bound": nil, "denied": access.ErrDenied, "unavailable": c04VerifierUnavailable,
				"canceled": context.Canceled, "deadline": context.DeadlineExceeded,
			}
			want, known := expected[row.Want]
			if !known || !errors.Is(err, want) || calls != row.VerifierCalls {
				t.Fatalf("Bind result %v, verifier calls %d, want %s and %d", err, calls, row.Want, row.VerifierCalls)
			}
			got, err := registry.Resolve(fixture.Call, "task.read")
			if want != nil {
				if !errors.Is(err, access.ErrDenied) {
					t.Fatalf("failed verification left a scope: %+v, %v", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wire, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var scope access.Scope
			if err := json.Unmarshal(wire, &scope); err != nil {
				t.Fatal(err)
			}
			wantScope := row.scope(fixture.Scope)
			if !scope.ExpiresAt.Equal(wantScope.ExpiresAt) {
				t.Fatalf("scope expiry %v, want %v", scope.ExpiresAt, wantScope.ExpiresAt)
			}
			scope.ExpiresAt = wantScope.ExpiresAt
			if !reflect.DeepEqual(scope, wantScope) {
				t.Fatalf("published scope = %+v, want %+v", scope, wantScope)
			}
		})
	}
	t.Run("speaker_switch_and_revocation", func(t *testing.T) {
		registry := access.NewRegistry()
		if err := registry.Bind(fixture.Call, fixture.Scope); err != nil {
			t.Fatal(err)
		}
		old, err := registry.Resolve(fixture.Call, "task.read")
		if err != nil {
			t.Fatal(err)
		}
		change := fixture.Change
		if change.Subject != old.Subject || change.Workspace != old.Workspace || change.Purpose != old.Purpose ||
			change.EffectiveAt.IsZero() || len(change.AffectedRefs) != 1 || !old.AllowsSource(change.AffectedRefs[0]) {
			t.Fatalf("change does not describe the old scope: %+v", change)
		}
		if !registry.Revoke(fixture.Call, change.ScopeVersion) || registry.Revoke(fixture.Call, change.ScopeVersion) {
			t.Fatal("expected one effective revocation")
		}
		if old.Require("task.read") == nil || old.AllowsSource(change.AffectedRefs[0]) || old.AllowsDestination("reports") {
			t.Fatal("late use of the issued scope survived revocation")
		}
		if _, err := registry.Resolve(fixture.Call, "task.read"); !errors.Is(err, access.ErrDenied) {
			t.Fatalf("resolve after revoke = %v", err)
		}
		if err := registry.Bind(fixture.Call, fixture.Scope); !errors.Is(err, access.ErrDenied) {
			t.Fatalf("stale bind replay = %v", err)
		}
		replacement := fixture.Scope
		replacement.Subject, replacement.Version = "person-b", change.ScopeVersion+1
		if err := registry.Bind(fixture.Call, replacement); err != nil {
			t.Fatal(err)
		}
		current, err := registry.Resolve(fixture.Call, "task.read")
		if err != nil || current.Subject != replacement.Subject || current.Version != replacement.Version ||
			registry.Revoke(fixture.Call, change.ScopeVersion) || old.Require("task.read") == nil {
			t.Fatalf("speaker switch or late revoke corrupted the current scope: %+v, %v", current, err)
		}
		registry.Release(fixture.Call)
		if current.Require("task.read") == nil {
			t.Fatal("issued replacement survived release")
		}
	})
}

func TestC04ProducerCleanupPeerReplay(t *testing.T) {
	fixture, _ := loadC04(t)
	// Model the A1 evidence boundary with synthetic target receipts. The runtime
	// has no aggregate cleanup ingress. This only replays the contract rule.
	required := make(map[c04Target]bool)
	for _, target := range fixture.Cleanup.Applicable {
		required[target] = true
	}
	confirmed := make(map[c04Target]bool)
	for i, step := range fixture.Cleanup.Steps {
		r := step.Receipt
		if r.EventID == fixture.Change.EventID && r.ScopeVersion == fixture.Change.ScopeVersion &&
			required[r.c04Target] && r.Status == "confirmed" && r.ProofRef != "" {
			confirmed[r.c04Target] = true
		}
		if len(confirmed) != step.Confirmed {
			t.Fatalf("receipt step %d: matching proofs = %d, want %d", i, len(confirmed), step.Confirmed)
		}
	}
	if len(required) == 0 || len(confirmed) != len(required) {
		t.Fatalf("final cleanup coverage = %d/%d", len(confirmed), len(required))
	}
}
