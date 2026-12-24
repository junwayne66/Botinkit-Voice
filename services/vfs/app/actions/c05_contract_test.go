//go:build cgo

package actions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"testing"

	"vfs.local/server/app/access"
)

func actionContract(t *testing.T, id string, dst any) {
	t.Helper()
	body, err := os.ReadFile("../../../../contracts/v1/cases/" + id + ".json")
	check(t, err)
	check(t, json.Unmarshal(body, dst))
}

func TestC05Producer(t *testing.T) {
	var contract struct {
		Replay []struct {
			Name       string
			Quarter    string
			OldError   string `json:"old_error"`
			Dispatches int64
		}
	}
	actionContract(t, "C05", &contract)
	scenario := contract.Replay[0]
	f := setup(t)
	old := f.propose(t)
	f.draft.BaseRevision = old.IntentRevision
	f.draft.TurnID = "t2"
	f.draft.Args = map[string]string{"quarter": scenario.Quarter}
	approval := f.propose(t)
	if approval.IntentRevision != old.IntentRevision+1 || approval.Revision != old.Revision {
		t.Fatal("correction lost turn or intent revision", approval)
	}
	if _, err := f.Submit(ctx, f.s, old); !errors.Is(err, ErrConflict) || err.Error() != scenario.OldError {
		t.Fatal("old approval", err)
	}
	accepted, err := f.Submit(ctx, f.s, approval)
	check(t, err)
	f.restart(t)
	replayed, err := f.Submit(ctx, f.s, approval)
	check(t, err)
	if !reflect.DeepEqual(accepted, replayed) {
		t.Fatal("lost ACK created different acceptance", accepted, replayed)
	}
	bad := approval
	bad.ArgsDigest = old.ArgsDigest
	if _, err := f.Submit(ctx, f.s, bad); !errors.Is(err, ErrConflict) {
		t.Fatal("same key with different arguments", err)
	}
	calls := 0
	h := Handlers{Invoke: func(_ context.Context, _ access.Scope, actual Task) (Receipt, error) {
		calls++
		if actual.StepID != accepted.StepID || actual.OperationID != accepted.OperationID || actual.IdempotencyKey != accepted.IdempotencyKey {
			t.Fatal("dispatch changed step identity", actual)
		}
		return receipt(actual), nil
	}}
	w := work{id: accepted.TaskID, state: "accepted", call: accepted.CallID}
	h.Resolve = func(call, action string) (access.Scope, error) {
		if call != w.call || action != "task.execute" {
			t.Fatal(call, action)
		}
		return f.s, nil
	}
	check(t, f.process(ctx, h, w, false))
	if err := f.process(ctx, h, w, false); !errors.Is(err, ErrPending) {
		t.Fatal("duplicate dispatch", err)
	}
	if int64(calls) != scenario.Dispatches {
		t.Fatal("invocations", calls)
	}
}

type c05StepBinding struct {
	StepID         string `json:"step_id"`
	OperationID    string `json:"operation_id"`
	IdempotencyKey string `json:"idempotency_key"`
	ArgsDigest     string `json:"args_digest"`
}

type c05PlanHandoff struct {
	plan struct {
		Proposal Proposal
		Steps    []struct {
			c05StepBinding
			DependsOn []string `json:"depends_on"`
		}
	}
	approved struct {
		Approval Approval
		Steps    []c05StepBinding `json:"step_bindings"`
	}
	accepted struct {
		ProposalID string           `json:"proposal_id"`
		Steps      []c05StepBinding `json:"step_bindings"`
		SubmitKey  struct {
			Subject, Workspace string
			IntentID           string `json:"intent_id"`
			IntentRevision     int64  `json:"intent_revision"`
		} `json:"submit_key"`
	}
}

// The simulated multistep consumer checks the A2 peer handoff at its entry.
func (h c05PlanHandoff) validate() error {
	plan, approved, accepted := h.plan, h.approved, h.accepted
	bindings := make([]c05StepBinding, 0, len(plan.Steps))
	for _, step := range plan.Steps {
		bindings = append(bindings, step.c05StepBinding)
	}
	for _, steps := range [][]c05StepBinding{bindings, approved.Steps, accepted.Steps} {
		if err := c05CheckStepKeys(steps); err != nil {
			return err
		}
	}
	previous := make(map[string]bool, len(plan.Steps))
	for _, step := range plan.Steps {
		for _, dependency := range step.DependsOn {
			if !previous[dependency] {
				return fmt.Errorf("dependency %q must precede step %q", dependency, step.StepID)
			}
		}
		previous[step.StepID] = true
	}
	p := plan.Proposal
	if approved.Approval.ProposalID != p.ProposalID || approved.Approval.ArgsDigest != p.ArgsDigest ||
		approved.Approval.IntentRevision != p.IntentRevision || approved.Approval.Contract != p.Contract ||
		accepted.SubmitKey.IntentID != p.IntentID || accepted.SubmitKey.IntentRevision != p.IntentRevision ||
		accepted.ProposalID != p.ProposalID || !reflect.DeepEqual(approved.Steps, accepted.Steps) ||
		!reflect.DeepEqual(accepted.Steps, bindings) {
		return errors.New("approval and acceptance disagree on operation keys")
	}
	return nil
}

func c05CheckStepKeys(steps []c05StepBinding) error {
	stepIDs, operationIDs, idempotencyKeys := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, step := range steps {
		if stepIDs[step.StepID] {
			return errors.New("duplicate step_id")
		}
		if operationIDs[step.OperationID] {
			return errors.New("duplicate operation_id")
		}
		if idempotencyKeys[step.IdempotencyKey] {
			return errors.New("duplicate idempotency_key")
		}
		stepIDs[step.StepID] = true
		operationIDs[step.OperationID] = true
		idempotencyKeys[step.IdempotencyKey] = true
	}
	return nil
}

func TestC05PlanHandoff(t *testing.T) {
	var contract struct {
		Direct struct {
			Valid []json.RawMessage
		}
		SemanticInvalid []struct {
			Name          string
			SecondBinding json.RawMessage `json:"second_binding"`
			Error         string
		} `json:"semantic_invalid"`
	}
	actionContract(t, "C05", &contract)
	readHandoff := func(t *testing.T) c05PlanHandoff {
		t.Helper()
		var h c05PlanHandoff
		check(t, json.Unmarshal(contract.Direct.Valid[0], &h.plan))
		check(t, json.Unmarshal(contract.Direct.Valid[1], &h.approved))
		check(t, json.Unmarshal(contract.Direct.Valid[3], &h.accepted))
		return h
	}
	check(t, readHandoff(t).validate())
	for _, scenario := range contract.SemanticInvalid {
		t.Run(scenario.Name, func(t *testing.T) {
			for _, record := range []string{"PlanProposal", "PlanApproval", "PlanAccepted", "all_agree"} {
				t.Run(record, func(t *testing.T) {
					h := readHandoff(t)
					plan := &h.plan.Steps[1].c05StepBinding
					approved := &h.approved.Steps[1]
					accepted := &h.accepted.Steps[1]
					var bindings []*c05StepBinding
					switch record {
					case "PlanProposal":
						bindings = []*c05StepBinding{plan}
					case "PlanApproval":
						bindings = []*c05StepBinding{approved}
					case "PlanAccepted":
						bindings = []*c05StepBinding{accepted}
					case "all_agree":
						bindings = []*c05StepBinding{plan, approved, accepted}
					}
					for _, binding := range bindings {
						check(t, json.Unmarshal(scenario.SecondBinding, binding))
						if h.plan.Steps[0].ArgsDigest == binding.ArgsDigest {
							t.Fatal("collision must preserve different argument digests")
						}
					}
					if err := h.validate(); err == nil || err.Error() != scenario.Error {
						t.Fatalf("got %v, want %s", err, scenario.Error)
					}
				})
			}
		})
	}
}

func TestC05Consumer(t *testing.T) {
	var contract struct {
		Replay []struct {
			Name, State string
			CancelState string `json:"cancel_state"`
			Dispatches  int64
			Facts       int
		}
	}
	actionContract(t, "C05", &contract)
	for _, scenario := range contract.Replay[1:] {
		t.Run(scenario.Name, func(t *testing.T) {
			f := setup(t)
			job := f.claimed(t)
			check(t, f.EndCall(ctx, job.CallID))
			if scenario.CancelState != "" {
				canceled, err := f.Cancel(ctx, f.s, job.TaskID)
				check(t, err)
				if canceled.State != scenario.CancelState {
					t.Fatal("cancel request", canceled.State)
				}
			}
			f.restart(t)
			r := receipt(job)
			r.Status = scenario.State
			if r.Status != "succeeded" {
				r.Report = nil
			}
			wrong := r
			wrong.IdempotencyKey = "key-from-another-step"
			if _, err := f.Record(ctx, f.s, wrong); !errors.Is(err, ErrDenied) {
				t.Fatal("unbound receipt", err)
			}
			first, err := f.Record(ctx, f.s, r)
			check(t, err)
			r.ReceiptID += "-new-provider-receipt"
			last, err := f.Record(ctx, f.s, r)
			check(t, err)
			if last.State != scenario.State || last.DispatchCount != scenario.Dispatches || !reflect.DeepEqual(first, last) {
				t.Fatal("terminal fact changed on replay", first, last)
			}
			f.count(t, "a2_facts", strconv.Itoa(scenario.Facts))
		})
	}
}
