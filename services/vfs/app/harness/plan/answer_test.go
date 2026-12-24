package plan

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestAnswerC03Replay(t *testing.T) {
	var c03 struct {
		Valid   []json.RawMessage
		Records map[string]int `json:"intent_records"`
		Replays []struct {
			Name, Request, Expect string
			Reply                 string `json:"peer_reply"`
			ModelCalls            int    `json:"model_calls"`
		} `json:"intent_replays"`
	}
	readAnswerFixture(t, "C03", &c03)
	record := func(name string, into any) {
		t.Helper()
		index, ok := c03.Records[name]
		if !ok || index < 0 || index >= len(c03.Valid) {
			t.Fatalf("missing record %s", name)
		}
		if err := json.Unmarshal(c03.Valid[index], into); err != nil {
			t.Fatal(err)
		}
	}
	for _, replay := range c03.Replays {
		switch replay.Name {
		case "parse_then_answer", "answer_denied_without_model_permission":
		default:
			continue
		}
		t.Run(replay.Name, func(t *testing.T) {
			var req AnswerRequest
			record(replay.Request, &req)
			state := answerTestState(req)
			var wantAnswer *AnswerCandidate
			var wantFailure *AnswerFailure
			if replay.Expect == "AnswerCandidate" {
				record(replay.Reply, &wantAnswer)
				req.Fragments = []AnswerFragment{
					{Evidence: req.VisibleEvidence[0], Text: "改四点"},
					{Evidence: AnswerEvidence{Ref: "unrelated", Version: 1}, Text: "合成未授权片段"},
				}
			} else {
				record(replay.Reply, &wantFailure)
				var c04 struct {
					Replay struct {
						Scope struct {
							Purpose   string
							Version   int64
							ExpiresAt time.Time `json:"expires_at"`
							Actions   []string
						}
					}
				}
				readAnswerFixture(t, "C04", &c04)
				scope := c04.Replay.Scope
				state.Permission = AnswerPermission{
					Purpose: scope.Purpose, ScopeVersion: scope.Version, ExpiresAt: scope.ExpiresAt,
					Permitted: slices.Contains(scope.Actions, "model.answer"),
				}
			}
			calls := 0
			planner := AnswerPlanner{
				now: func() time.Time { return req.Key.Deadline.Add(-time.Minute) },
				Model: func(_ context.Context, got AnswerModelInput) (AnswerModelOutput, error) {
					calls++
					if wantAnswer == nil {
						return AnswerModelOutput{}, errors.New("unexpected generation")
					}
					want := AnswerModelInput{
						Purpose: req.Purpose, Input: req.Input, Missing: req.Missing, Evidence: req.VisibleEvidence,
						Fragments: req.Fragments[:1],
						Restrictions: []AnswerModelRestriction{
							{Target: "P7@2.send", Purpose: "dispatch", Uncertainty: "none"},
						},
					}
					if !reflect.DeepEqual(got, want) {
						return AnswerModelOutput{}, errors.New("incorrect model projection")
					}
					return AnswerModelOutput{Text: wantAnswer.Text, Evidence: wantAnswer.Evidence}, nil
				},
			}
			got, failure := planner.Answer(context.Background(), req, func() AnswerState { return state })
			if !reflect.DeepEqual(got, wantAnswer) || !reflect.DeepEqual(failure, wantFailure) || calls != replay.ModelCalls {
				t.Fatalf("candidate=%+v failure=%+v calls=%d, want candidate=%+v failure=%+v calls=%d",
					got, failure, calls, wantAnswer, wantFailure, replay.ModelCalls)
			}
		})
	}
}

func TestAnswerRefusesBeforeModel(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*AnswerRequest, *AnswerState, time.Time)
	}{
		{"undecided work", "failed", func(req *AnswerRequest, _ *AnswerState, _ time.Time) { req.Kind = "WorkRequest" }},
		{"missing generation", "failed", func(req *AnswerRequest, _ *AnswerState, _ time.Time) { req.Key.ConnectionGeneration = 0 }},
		{"wrong purpose", "denied", func(_ *AnswerRequest, state *AnswerState, _ time.Time) { state.Permission.Purpose = "report" }},
		{"expired scope", "denied", func(_ *AnswerRequest, state *AnswerState, now time.Time) { state.Permission.ExpiresAt = now }},
		{"expired request", "stale", func(req *AnswerRequest, _ *AnswerState, now time.Time) { req.Key.Deadline = now }},
		{"old evidence", "denied", func(_ *AnswerRequest, state *AnswerState, _ time.Time) {
			state.Permission.Evidence = []AnswerEvidence{{Ref: "final-1", Version: 1}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := syntheticAnswerRequest()
			state := answerTestState(req)
			now := req.Key.Deadline.Add(-time.Minute)
			tc.change(&req, &state, now)
			planner := AnswerPlanner{
				now: func() time.Time { return now },
				Model: func(context.Context, AnswerModelInput) (AnswerModelOutput, error) {
					t.Error("model called for refused request")
					return AnswerModelOutput{}, errors.New("unexpected generation")
				},
			}
			got, failure := planner.Answer(context.Background(), req, func() AnswerState { return state })
			checkAnswerFailure(t, req, got, failure, tc.reason)
		})
	}
}

func TestAnswerDropsInvalidatedModelResults(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*AnswerState, *time.Time, AnswerKey)
	}{
		{"deadline", "stale", func(_ *AnswerState, now *time.Time, key AnswerKey) { *now = key.Deadline }},
		{"reconnected", "stale", func(state *AnswerState, _ *time.Time, _ AnswerKey) { state.Key.ConnectionGeneration++ }},
		{"other conversation", "stale", func(state *AnswerState, _ *time.Time, _ AnswerKey) { state.Key.ConversationID = "c2" }},
		{"other call", "stale", func(state *AnswerState, _ *time.Time, _ AnswerKey) { state.Key.OriginalCallKey = "s/c2" }},
		{"revised final", "stale", func(state *AnswerState, _ *time.Time, _ AnswerKey) { state.Key.Revision++ }},
		{"revoked version", "stale", func(state *AnswerState, _ *time.Time, _ AnswerKey) { state.Permission.ScopeVersion++ }},
		{"revoked permission", "denied", func(state *AnswerState, _ *time.Time, _ AnswerKey) { state.Permission.Permitted = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := syntheticAnswerRequest()
			state := answerTestState(req)
			now := req.Key.Deadline.Add(-time.Minute)
			planner := AnswerPlanner{
				now: func() time.Time { return now },
				Model: func(context.Context, AnswerModelInput) (AnswerModelOutput, error) {
					tc.change(&state, &now, req.Key)
					return AnswerModelOutput{Text: "合成迟回答复", Evidence: req.VisibleEvidence}, nil
				},
			}
			got, failure := planner.Answer(context.Background(), req, func() AnswerState { return state })
			checkAnswerFailure(t, req, got, failure, tc.reason)
		})
	}
}

func TestAnswerCancelReturnsBeforeLateResult(t *testing.T) {
	req := syntheticAnswerRequest()
	state := answerTestState(req)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	defer close(release)
	planner := AnswerPlanner{
		now: func() time.Time { return req.Key.Deadline.Add(-time.Minute) },
		Model: func(ctx context.Context, _ AnswerModelInput) (AnswerModelOutput, error) {
			started <- ctx
			<-release
			return AnswerModelOutput{Text: "合成取消尾包"}, nil
		},
	}
	type outcome struct {
		candidate *AnswerCandidate
		failure   *AnswerFailure
	}
	result := make(chan outcome, 1)
	go func() {
		got, failure := planner.Answer(ctx, req, func() AnswerState { return state })
		result <- outcome{got, failure}
	}()

	var modelCtx context.Context
	select {
	case modelCtx = <-started:
	case <-time.After(time.Second):
		t.Fatal("model did not start")
	}
	cancel()
	select {
	case got := <-result:
		checkAnswerFailure(t, req, got.candidate, got.failure, "canceled")
	case <-time.After(time.Second):
		t.Fatal("cancel waited for the late result")
	}
	if modelCtx.Err() != context.Canceled {
		t.Fatalf("model context: %v", modelCtx.Err())
	}
}

func TestAnswerRejectsModelEvidenceOutsideProjection(t *testing.T) {
	req := syntheticAnswerRequest()
	state := answerTestState(req)
	planner := AnswerPlanner{
		now: func() time.Time { return req.Key.Deadline.Add(-time.Minute) },
		Model: func(_ context.Context, input AnswerModelInput) (AnswerModelOutput, error) {
			input.Evidence[0].Version--
			return AnswerModelOutput{Text: "合成答复", Evidence: input.Evidence}, nil
		},
	}
	got, failure := planner.Answer(context.Background(), req, func() AnswerState { return state })
	checkAnswerFailure(t, req, got, failure, "failed")
	if req.VisibleEvidence[0].Version != 2 {
		t.Fatal("model changed R3's scoped evidence")
	}
}

func readAnswerFixture(t *testing.T, name string, into any) {
	t.Helper()
	data, err := os.ReadFile("../../../../../contracts/v1/cases/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

func syntheticAnswerRequest() AnswerRequest {
	return AnswerRequest{
		Kind: "AnswerRequest", DecisionID: "decision-1", Purpose: "explain", Input: "合成终稿",
		Key: AnswerKey{
			OriginalCallKey: "s/c1", ConversationID: "c1", ConnectionGeneration: 2,
			InputEpoch: 43, TurnID: "t4", Revision: 2, RequestID: "answer-1",
			IntentID: "a4", PolicyVersion: 9, ScopeVersion: 6,
			Deadline: time.Date(2026, time.December, 15, 0, 0, 1, 0, time.UTC),
		},
		VisibleEvidence: []AnswerEvidence{{Ref: "final-1", Version: 2}},
	}
}

func checkAnswerFailure(t *testing.T, req AnswerRequest, candidate *AnswerCandidate, failure *AnswerFailure, reason string) {
	t.Helper()
	want := AnswerFailure{Kind: "HandoffFailure", Key: req.Key, DecisionID: req.DecisionID, Reason: reason}
	if candidate != nil || failure == nil || *failure != want {
		t.Fatalf("candidate=%+v failure=%+v, want failure=%+v", candidate, failure, want)
	}
}

func answerTestState(req AnswerRequest) AnswerState {
	return AnswerState{
		Key: req.Key, DecisionID: req.DecisionID,
		Permission: AnswerPermission{
			Purpose: req.Purpose, ScopeVersion: req.Key.ScopeVersion, Permitted: true,
			ExpiresAt: req.Key.Deadline.Add(time.Hour), Evidence: req.VisibleEvidence,
		},
	}
}
