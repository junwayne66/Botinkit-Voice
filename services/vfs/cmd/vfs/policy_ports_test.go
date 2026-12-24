package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/intent"
	"vfs.local/server/app/session"
)

const policyQuestion = "你能解释潮汐吗？"

const policyQuestionFrame = `{"kind":"IntentFrame","segments":[{"id":"s1","span":[0,8],"source":"speaker","addressee":"assistant","force":"request","acts":[{"id":"a1","kind":"chat.ask","slots":[],"links":[],"evidence":[{"span":[0,8],"text":"你能解释潮汐吗？"}],"status":"resolved"}]}]}`

func policyPortFixture(t *testing.T) (session.PolicyOptions, session.TurnKey) {
	t.Helper()
	key := session.TurnKey{
		OriginalCallKey: "test-call", ConversationID: "c1", ConnectionGeneration: 2,
		TurnID: "t1", SegmentID: "s1", InputEpoch: 4, Revision: 2, RequestID: "parse-1",
		PolicyVersion: 3, ParseVersion: intent.ParseVersion, ScopeVersion: 7,
		Deadline: time.Now().Add(time.Minute),
	}
	reg := access.NewRegistry()
	if err := reg.Bind(key.OriginalCallKey, access.Scope{
		Subject: "test-speaker", Workspace: "test", Device: "test-device",
		Purpose: "conversation", Version: key.ScopeVersion, ExpiresAt: key.Deadline,
		Actions:      []string{session.IntentParseAction, session.ModelAnswerAction},
		Destinations: []string{"parse-fixture", "answer-fixture"}, Verified: true, Private: true,
	}); err != nil {
		t.Fatal(err)
	}
	return session.PolicyOptions{
		Access: reg, OriginalCallKey: key.OriginalCallKey, ConnectionGeneration: key.ConnectionGeneration,
		ParseDestination: "parse-fixture", AnswerDestination: "answer-fixture",
	}, key
}

func TestT039PolicyPortsIntent(t *testing.T) {
	for _, tc := range []struct {
		name, text, policy, body string
		listen                   session.ListenCondition
		unaddressed, other       bool
		denied, revokeInModel    bool
		control                  session.TurnControl
		condition                session.ListenCondition
		resume, replyInput       string
		suppress, noRetain       bool
		speech                   session.SpeechIntent
		calls                    int32
		err                      error
	}{
		{name: "local listen", text: "请先只听。", policy: "normal", control: session.ControlListen, suppress: true},
		{name: "agreed invitation", text: "你先听，等我问你怎么看再说", policy: "normal", control: session.ControlListen, condition: session.ListenForOpinion, suppress: true, denied: true},
		{name: "strict agreement", text: "我说恢复对话前，任何问题都先别答", policy: "normal", control: session.ControlListen,
			condition: session.ListenUntilResumed, resume: "恢复对话", suppress: true, denied: true},
		{name: "summary agreement", text: "你先听，等我说完总结，摘要发我之前先给我看", policy: "normal", control: session.ControlListen,
			condition: session.ListenUntilFinished, suppress: true, denied: true},
		{name: "reported strict agreement", text: "她说“我说恢复对话前，任何问题都先别答”", policy: "listen_only"},
		{name: "negated agreement", text: "我不是让你先听，等我说完总结，摘要发我之前先给我看", policy: "listen_only"},
		{name: "non-speaker agreement", text: "你先听，等我说完总结，摘要发我之前先给我看", policy: "normal", other: true},
		{name: "unaddressed agreement", text: "你先听，等我说完总结，摘要发我之前先给我看", policy: "normal", unaddressed: true, suppress: true},
		{name: "single invitation", text: "你怎么看？", policy: "listen_only", speech: session.IntentInvite},
		{name: "handoff with invitation", text: "我讲完了，你怎么看？答完继续听", policy: "listen_only", speech: session.IntentInvite, replyInput: "你怎么看"},
		{name: "no agreed question", text: "可以说一次", policy: "listen_only", listen: session.ListenForOpinion},
		{name: "agreed question", text: "我讲完了，你怎么看？答完继续听", policy: "listen_only", listen: session.ListenForOpinion, speech: session.IntentInvite, replyInput: "你怎么看"},
		{name: "explicit single invitation", text: "可以说一次", policy: "listen_only", speech: session.IntentInvite},
		{name: "viewpoint invitation", text: "说说你的看法", policy: "listen_only", speech: session.IntentInvite},
		{name: "english invitation", text: "what do you think", policy: "listen_only", speech: session.IntentInvite},
		{name: "hypothetical invitation", text: "如果你怎么看", policy: "listen_only"},
		{name: "not yet asked", text: "等我问你怎么看再说", policy: "listen_only"},
		{name: "completion without summary agreement", text: "我讲完了。", policy: "listen_only"},
		{name: "strict listen", text: "你怎么看？", policy: "listen_only", listen: session.ListenUntilResumed},
		{name: "strict alternate release", text: "可以回答了。", policy: "listen_only", listen: session.ListenUntilResumed},
		{name: "agreed summary handoff", text: "我讲完了。", policy: "listen_only", listen: session.ListenUntilFinished, speech: session.IntentFinished},
		{name: "summary still listening", text: "你怎么看？", policy: "listen_only", listen: session.ListenUntilFinished},
		{name: "reported handoff", text: "她说：“我讲完了。”", policy: "listen_only", listen: session.ListenUntilFinished},
		{name: "negated handoff", text: "我没说完。", policy: "listen_only", listen: session.ListenUntilFinished},
		{name: "handoff with retention denied", text: "我讲完了，也别记这一条", policy: "listen_only", listen: session.ListenUntilFinished, noRetain: true},
		{name: "model egress denied", text: "这段别发给模型", policy: "listen_only", listen: session.ListenUntilFinished, suppress: true, noRetain: true},
		{name: "direct question", text: policyQuestion, policy: "normal", body: policyQuestionFrame, speech: session.IntentAnswer, calls: 1},
		{name: "question without invitation", text: policyQuestion, policy: "listen_only", body: policyQuestionFrame},
		{name: "unverified addressee", text: policyQuestion, policy: "normal", unaddressed: true},
		{name: "reported invitation", text: "她问我“你怎么看”", policy: "listen_only"},
		{name: "withdrawn invitation", text: "你怎么看，先别回答。", policy: "listen_only", suppress: true},
		{name: "denied by R3", text: policyQuestion, policy: "normal", denied: true, err: intent.ErrNotPermitted},
		{name: "revoked during parse", text: policyQuestion, policy: "normal", body: policyQuestionFrame, revokeInModel: true, calls: 1, err: intent.ErrStale},
		{name: "refused parse", text: policyQuestion, policy: "normal", body: `{"kind":"ParseFailure","reason":"not_permitted"}`, calls: 1, err: intent.ErrNotPermitted},
		{name: "bad output", text: policyQuestion, policy: "normal", body: `{"kind":"IntentFrame","segments":[]}`, calls: 1, err: intent.ErrInvalidOutput},
		{name: "model omitted second clause", text: policyQuestion + "先别做决定。", policy: "normal", body: policyQuestionFrame, calls: 1},
		{name: "business act", text: "请发送报告。", policy: "normal",
			body:  `{"kind":"IntentFrame","segments":[{"id":"s1","span":[0,6],"source":"speaker","addressee":"assistant","force":"request","acts":[{"id":"a1","kind":"task.delegate","slots":[],"links":[],"evidence":[{"span":[0,6],"text":"请发送报告。"}],"status":"resolved"}]}]}`,
			calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, key := policyPortFixture(t)
			var calls atomic.Int32
			attachPorts(&o, func(_ context.Context, id, system, input string) (string, error) {
				calls.Add(1)
				var got intent.ModelInput
				err := json.Unmarshal([]byte(input), &got)
				if err != nil || id != key.RequestID || !strings.Contains(system, policyQuestionFrame) ||
					got.Text != tc.text || got.Source != "speaker" || got.Addressee != "assistant" ||
					got.Mode.Policy != tc.policy || len(got.VisibleRefs) != 0 || len(got.Capabilities) != 0 {
					t.Errorf("unexpected model request: id=%q input=%s err=%v", id, input, err)
				}
				if tc.revokeInModel && !o.Access.Revoke(key.OriginalCallKey, key.ScopeVersion+1) {
					t.Error("fixture revocation failed")
				}
				return tc.body, nil
			})
			in := session.IntentInput{Key: key, Text: tc.text, Policy: tc.policy, ListenCondition: tc.listen,
				ParsePermitted: !tc.denied, Attribution: session.Attribution{Speaker: !tc.other, AddressedToAssistant: !tc.unaddressed}}
			limits := o.Intent.Inspect(in)
			if limits.Control != tc.control || limits.ListenCondition != tc.condition || limits.ResumeText != tc.resume ||
				limits.SuppressReply != tc.suppress || limits.SuppressRetain != tc.noRetain {
				t.Fatalf("restrictions = %+v", limits)
			}
			candidate, err := o.Intent.Parse(context.Background(), in, limits)
			if !errors.Is(err, tc.err) || calls.Load() != tc.calls || candidate.Speech != tc.speech {
				t.Fatalf("candidate=%+v err=%v calls=%d", candidate, err, calls.Load())
			}
			if tc.speech == "" && candidate != (session.IntentCandidate{}) {
				t.Fatalf("silent projection = %+v", candidate)
			}
			wantInput := tc.replyInput
			if wantInput == "" {
				wantInput = strings.TrimRight(tc.text, "？。")
				if candidate.Input == tc.text {
					wantInput = tc.text
				}
			}
			if tc.speech != "" && (!candidate.AddressedToAssistant || candidate.IntentID == "" ||
				candidate.Input != wantInput) {
				t.Fatalf("speech projection = %+v", candidate)
			}
		})
	}
}

func TestT039PolicyPortsSummary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action bool
		edit   func(*session.PolicyOptions, *session.AnswerRequest, *access.Scope)
		revoke bool
		calls  int
		want   bool
	}{
		{name: "only authorized material", action: true, calls: 1, want: true},
		{name: "only ordinary answer grant"},
		{name: "missing ordinary answer grant", action: true, edit: func(_ *session.PolicyOptions, _ *session.AnswerRequest, scope *access.Scope) {
			scope.Actions = []string{session.ListenSummaryAction}
		}},
		{name: "wrong destination", action: true, edit: func(o *session.PolicyOptions, _ *session.AnswerRequest, _ *access.Scope) {
			o.AnswerDestination = "other"
		}},
		{name: "wrong purpose", action: true, edit: func(_ *session.PolicyOptions, req *session.AnswerRequest, _ *access.Scope) {
			req.Purpose = "other"
		}},
		{name: "stale version", action: true, edit: func(_ *session.PolicyOptions, req *session.AnswerRequest, _ *access.Scope) {
			req.Key.ScopeVersion--
		}},
		{name: "expired turn", action: true, edit: func(_ *session.PolicyOptions, req *session.AnswerRequest, _ *access.Scope) {
			req.Key.Deadline = time.Now().Add(-time.Second)
		}},
		{name: "retention denied", action: true, edit: func(_ *session.PolicyOptions, req *session.AnswerRequest, _ *access.Scope) {
			req.Restrictions.SuppressRetain = true
		}},
		{name: "revoked during summary", action: true, revoke: true, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, key := policyPortFixture(t)
			scope, err := o.Access.Resolve(key.OriginalCallKey, session.ModelAnswerAction)
			if err != nil {
				t.Fatal(err)
			}
			o.Access = access.NewRegistry()
			req := session.AnswerRequest{Key: key, DecisionID: "d1", IntentID: "a1", Purpose: scope.Purpose,
				Input: "我讲完了", ListenContext: "第一段合成材料。\n第二段合成材料。\n"}
			if tc.action {
				scope.Actions = append(scope.Actions, session.ListenSummaryAction)
			}
			if tc.edit != nil {
				tc.edit(&o, &req, &scope)
			}
			if err := o.Access.Bind(key.OriginalCallKey, scope); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			attachPorts(&o, func(_ context.Context, id, system, input string) (string, error) {
				calls.Add(1)
				if id != req.Key.RequestID || system == policyAnswerPrompt || input != req.ListenContext {
					t.Errorf("unexpected summary model input: id=%q input=%q", id, input)
				}
				if tc.revoke && !o.Access.Revoke(key.OriginalCallKey, key.ScopeVersion+1) {
					t.Error("fixture revocation failed")
				}
				return "合成摘要。", nil
			})
			got, err := o.Answer.Answer(context.Background(), req)
			want := session.AnswerCandidate{}
			if tc.want {
				want = session.AnswerCandidate{Key: req.Key, DecisionID: req.DecisionID, Text: "合成摘要。"}
			}
			if got != want || (err == nil) != tc.want || int(calls.Load()) != tc.calls {
				t.Fatalf("candidate=%+v err=%v model calls=%d, want %d", got, err, calls.Load(), tc.calls)
			}
		})
	}
}

func TestT039PolicyPortsAnswer(t *testing.T) {
	for _, tc := range []struct {
		name          string
		edit          func(*session.PolicyOptions, *session.AnswerRequest)
		modelErr      error
		cancel        bool
		revokeInModel bool
		calls         int32
		want          string
	}{
		{name: "bound answer", calls: 1, want: "潮汐主要由月球和太阳的引力造成。"},
		{name: "no registry", edit: func(o *session.PolicyOptions, _ *session.AnswerRequest) { o.Access = nil }},
		{name: "wrong destination", edit: func(o *session.PolicyOptions, _ *session.AnswerRequest) { o.AnswerDestination = "other" }},
		{name: "wrong purpose", edit: func(_ *session.PolicyOptions, req *session.AnswerRequest) { req.Purpose = "other" }},
		{name: "stale scope", edit: func(_ *session.PolicyOptions, req *session.AnswerRequest) { req.Key.ScopeVersion-- }},
		{name: "cross-turn material", edit: func(_ *session.PolicyOptions, req *session.AnswerRequest) { req.ListenContext = "前轮合成材料" }},
		{name: "canceled", cancel: true},
		{name: "model error", modelErr: errors.New("fixture model error"), calls: 1},
		{name: "revoked during answer", revokeInModel: true, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, key := policyPortFixture(t)
			key.RequestID = "answer-1"
			req := session.AnswerRequest{Key: key, DecisionID: "d1", IntentID: "a1", Purpose: "conversation", Input: policyQuestion}
			if tc.edit != nil {
				tc.edit(&o, &req)
			}
			var calls atomic.Int32
			attachPorts(&o, func(ctx context.Context, id, system, input string) (string, error) {
				calls.Add(1)
				if ctx.Err() != nil || id != key.RequestID || system == "" || input != req.Input {
					t.Errorf("unexpected answer model input: id=%q input=%q err=%v", id, input, ctx.Err())
				}
				if tc.revokeInModel && !o.Access.Revoke(key.OriginalCallKey, key.ScopeVersion+1) {
					t.Error("fixture revocation failed")
				}
				return "潮汐主要由月球和太阳的引力造成。", tc.modelErr
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			got, err := o.Answer.Answer(ctx, req)
			if tc.want == "" {
				if err == nil || got != (session.AnswerCandidate{}) {
					t.Fatalf("refused answer=%+v err=%v", got, err)
				}
			} else if err != nil || got != (session.AnswerCandidate{Key: key, DecisionID: req.DecisionID, Text: tc.want}) {
				t.Fatalf("answer=%+v err=%v", got, err)
			}
			if calls.Load() != tc.calls {
				t.Fatalf("model calls = %d, want %d", calls.Load(), tc.calls)
			}
		})
	}
}

func TestWholeQuestionSpanHint(t *testing.T) {
	const question = "请介绍一下春夏秋冬四季有什么区别？"
	for _, tc := range []struct {
		name, span string
		allowed    bool
	}{
		{"equal", "[0,17]", true}, {"past end", "[0,18]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, k := policyPortFixture(t)
			calls := 0
			attachPorts(&o, func(_ context.Context, id, system, payload string) (string, error) {
				calls++
				if !strings.Contains(system, "[0,17]") || strings.Contains(system, question) {
					t.Error("expected only the code point range as a question-specific hint")
				}
				return strings.NewReplacer(policyQuestion, question, "[0,8]", tc.span).Replace(policyQuestionFrame), nil
			})
			in := session.IntentInput{Key: k, Text: question, Policy: "normal", ParsePermitted: true, Attribution: session.Attribution{Speaker: true, AddressedToAssistant: true}}
			c, err := o.Intent.Parse(context.Background(), in, o.Intent.Inspect(in))
			if calls != 1 || tc.allowed && (err != nil || c.Speech != session.IntentAnswer || c.Input != question) || !tc.allowed && (!errors.Is(err, intent.ErrInvalidOutput) || c.Speech != "") {
				t.Fatal(c, err, calls)
			}
		})
	}
}

func TestVoice86JointPort(t *testing.T) {
	o, key := policyPortFixture(t)
	calls := 0
	attachVoice86(&o, func(_ context.Context, id, system, body string) (string, error) {
		calls++
		var request map[string]string
		if id != key.RequestID || system != voicePrompt || json.Unmarshal([]byte(body), &request) != nil || len(request) != 1 || request["text"] != policyQuestion {
			t.Fatal("wrong scope or request binding")
		}
		return `{"eou_complete":true,"reply_decision":"REPLY","route_target":"CHITCHAT","device_action":{"command":null,"params":{}},"clarification":{"need_followup":false,"round":0,"missing_slots":[],"followup_tts":null},"extracted_slots":{},"memory_action":{"should_store":false,"trigger_compress":false},"keep_conversation_window":false}`, nil
	})
	got, err := o.Joint(context.Background(), session.IntentInput{Key: key, Text: policyQuestion, Policy: "normal", ParsePermitted: true})
	if err != nil || got != intent.VoiceTalk || calls != 1 || o.Answer == nil || o.Intent == nil {
		t.Fatalf("got %q err %v calls %d", got, err, calls)
	}
}
