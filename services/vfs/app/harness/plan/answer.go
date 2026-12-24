package plan

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

type AnswerKey struct {
	OriginalCallKey      string    `json:"original_call_key"`
	ConversationID       string    `json:"conversation_id"`
	ConnectionGeneration int       `json:"connection_generation"`
	InputEpoch           uint16    `json:"input_epoch"`
	TurnID               string    `json:"turnId"`
	Revision             int       `json:"revision"`
	RequestID            string    `json:"requestId"`
	IntentID             string    `json:"intentId"`
	PolicyVersion        int       `json:"policyVersion"`
	ScopeVersion         int64     `json:"scopeVersion"`
	Deadline             time.Time `json:"deadline"`
}

type AnswerEvidence struct {
	Ref     string `json:"ref"`
	Version int    `json:"version"`
}

type AnswerRestriction struct {
	Target   string `json:"target"`
	Purpose  string `json:"purpose"`
	Evidence []struct {
		Span [2]int `json:"span"`
		Text string `json:"text"`
	} `json:"evidence"`
	Uncertainty string `json:"uncertainty"`
}

// AnswerRequest is the adjudicated C03 handoff. R3 supplies the approved final
// text in Input and any additional approved excerpts in Fragments.
type AnswerRequest struct {
	Kind            string              `json:"kind"`
	Key             AnswerKey           `json:"key"`
	DecisionID      string              `json:"decision_id"`
	Purpose         string              `json:"purpose"`
	VisibleEvidence []AnswerEvidence    `json:"visible_evidence"`
	Missing         []string            `json:"missing"`
	Input           string              `json:"input"`
	Dependencies    []string            `json:"dependencies"`
	Restrictions    []AnswerRestriction `json:"restrictions"`
	Fragments       []AnswerFragment    `json:"-"`
}

type AnswerFragment struct {
	Evidence AnswerEvidence
	Text     string
}

// AnswerPermission is the current trusted projection for model.answer on the
// call identified by AnswerState.Key.
type AnswerPermission struct {
	Purpose      string
	ScopeVersion int64
	Permitted    bool
	ExpiresAt    time.Time
	Evidence     []AnswerEvidence
}

type AnswerState struct {
	Key        AnswerKey
	DecisionID string
	Permission AnswerPermission
}

type AnswerCandidate struct {
	Kind       string           `json:"kind"`
	Key        AnswerKey        `json:"key"`
	DecisionID string           `json:"decision_id"`
	Evidence   []AnswerEvidence `json:"evidence"`
	Text       string           `json:"text"`
}

type AnswerFailure struct {
	Kind       string    `json:"kind"`
	Key        AnswerKey `json:"key"`
	DecisionID string    `json:"decision_id"`
	Reason     string    `json:"reason"`
}

type AnswerModelInput struct {
	Purpose      string
	Input        string
	Missing      []string
	Evidence     []AnswerEvidence
	Fragments    []AnswerFragment
	Restrictions []AnswerModelRestriction
}

type AnswerModelRestriction struct {
	Target, Purpose, Uncertainty string
}

type AnswerModelOutput struct {
	Text     string
	Evidence []AnswerEvidence
}

type AnswerModel func(context.Context, AnswerModelInput) (AnswerModelOutput, error)

type AnswerPlanner struct {
	Model AnswerModel
	now   func() time.Time
}

// Answer returns a candidate or a bound failure. R3 supplies an immutable
// snapshot on each call to current and cancels ctx when the request is retired.
func (p AnswerPlanner) Answer(ctx context.Context, req AnswerRequest, current func() AnswerState) (*AnswerCandidate, *AnswerFailure) {
	refuse := func(reason string) (*AnswerCandidate, *AnswerFailure) {
		return nil, &AnswerFailure{Kind: "HandoffFailure", Key: req.Key, DecisionID: req.DecisionID, Reason: reason}
	}
	if !req.valid() {
		return refuse("failed")
	}
	now := p.now
	if now == nil {
		now = time.Now
	}
	started := now()
	if reason := answerRejection(ctx, req, current, started); reason != "" {
		return refuse(reason)
	}
	if p.Model == nil {
		return refuse("failed")
	}
	modelCtx, cancel := context.WithTimeout(ctx, req.Key.Deadline.Sub(started))
	defer cancel()
	input := req.modelInput()

	type completion struct {
		output AnswerModelOutput
		err    error
	}
	done := make(chan completion, 1)
	go func() {
		if modelCtx.Err() != nil {
			return
		}
		output, err := p.Model(modelCtx, input)
		done <- completion{output, err}
	}()

	var reply completion
	select {
	case reply = <-done:
	case <-modelCtx.Done():
	}
	if reason := answerRejection(ctx, req, current, now()); reason != "" {
		return refuse(reason)
	}
	if modelCtx.Err() != nil {
		return refuse("stale")
	}
	if reason := answerOutputRejection(reply.output, reply.err, req.VisibleEvidence); reason != "" {
		return refuse(reason)
	}
	return &AnswerCandidate{
		Kind: "AnswerCandidate", Key: req.Key, DecisionID: req.DecisionID,
		Evidence: append([]AnswerEvidence{}, reply.output.Evidence...), Text: reply.output.Text,
	}, nil
}

func (req AnswerRequest) valid() bool {
	key := req.Key
	return req.Kind == "AnswerRequest" && req.DecisionID != "" && req.Purpose != "" &&
		strings.TrimSpace(req.Input) != "" && key.OriginalCallKey != "" && key.ConversationID != "" &&
		key.TurnID != "" && key.RequestID != "" && key.IntentID != "" && key.ConnectionGeneration > 0 &&
		key.Revision > 0 && key.PolicyVersion > 0 && key.ScopeVersion > 0 && !key.Deadline.IsZero()
}

func answerRejection(ctx context.Context, req AnswerRequest, current func() AnswerState, now time.Time) string {
	switch ctx.Err() {
	case context.Canceled:
		return "canceled"
	case context.DeadlineExceeded:
		return "timeout"
	}
	if !now.Before(req.Key.Deadline) {
		return "stale"
	}
	if current == nil {
		return "denied"
	}
	state := current()
	key := req.Key
	sameDeadline := key.Deadline.Equal(state.Key.Deadline)
	key.Deadline = state.Key.Deadline
	if key != state.Key || !sameDeadline || req.DecisionID != state.DecisionID ||
		key.ScopeVersion != state.Permission.ScopeVersion {
		return "stale"
	}
	permission := state.Permission
	if !permission.Permitted || req.Purpose != permission.Purpose || !now.Before(permission.ExpiresAt) {
		return "denied"
	}
	for _, ref := range req.VisibleEvidence {
		if ref.Ref == "" || ref.Version <= 0 || !slices.Contains(permission.Evidence, ref) {
			return "denied"
		}
	}
	return ""
}

func (req AnswerRequest) modelInput() AnswerModelInput {
	input := AnswerModelInput{
		Purpose: req.Purpose, Input: req.Input, Missing: slices.Clone(req.Missing),
		Evidence: slices.Clone(req.VisibleEvidence),
	}
	for _, fragment := range req.Fragments {
		if slices.Contains(req.VisibleEvidence, fragment.Evidence) {
			input.Fragments = append(input.Fragments, fragment)
		}
	}
	for _, restriction := range req.Restrictions {
		input.Restrictions = append(input.Restrictions, AnswerModelRestriction{
			Target: restriction.Target, Purpose: restriction.Purpose, Uncertainty: restriction.Uncertainty,
		})
	}
	return input
}

func answerOutputRejection(output AnswerModelOutput, err error, visible []AnswerEvidence) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case err != nil || strings.TrimSpace(output.Text) == "":
		return "failed"
	}
	for _, ref := range output.Evidence {
		if !slices.Contains(visible, ref) {
			return "failed"
		}
	}
	return ""
}
