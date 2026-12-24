package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"vfs.local/server/app/intent"
	"vfs.local/server/app/session"
)

func TestESP32QuestionWithReplyFormat(t *testing.T) {
	const question = "请问，一加一等于几？"
	const input = question + "只说数字。"
	for _, tc := range []struct {
		name, span, evidence string
		heard                string
		failure              string
		denied               bool
		wantSpeech           session.SpeechIntent
		wantErr              error
	}{
		{name: "whole request", span: "[0,15]", evidence: input, wantSpeech: session.IntentAnswer},
		{name: "homophone in synthetic final", span: "[0,15]", heard: question + "知说数字。", evidence: question + "知说数字。", wantSpeech: session.IntentAnswer},
		{name: "rewritten evidence", span: "[0,15]", heard: question + "知说数字。", evidence: input, wantErr: intent.ErrInvalidOutput},
		// A valid but incomplete segment is withheld by policy, not a transport failure.
		{name: "format omitted", span: "[0,10]", evidence: question},
		{name: "punctuation excluded from count", span: "[0,12]", evidence: input, wantErr: intent.ErrInvalidOutput},
		{name: "parser declined", failure: `{"kind":"ParseFailure","reason":"unavailable"}`, wantErr: intent.ErrUnavailable},
		{name: "parse denied", denied: true, wantErr: intent.ErrNotPermitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := tc.heard
			if text == "" {
				text = input
			}
			o, key := policyPortFixture(t)
			var calls atomic.Int32
			attachPorts(&o, func(_ context.Context, _ string, system, payload string) (string, error) {
				calls.Add(1)
				var request intent.ModelInput
				if err := json.Unmarshal([]byte(payload), &request); err != nil || request.Text != text ||
					!strings.Contains(system, "回答格式") || !strings.Contains(system, "本次 text 的完整区间是 [0,15]。") {
					t.Error("parser must receive the complete request, range and format guidance")
				}
				if tc.failure != "" {
					return tc.failure, nil
				}
				return strings.NewReplacer("[0,8]", tc.span, policyQuestion, tc.evidence).Replace(policyQuestionFrame), nil
			})
			in := session.IntentInput{
				Key: key, Text: text, Policy: "normal", ParsePermitted: !tc.denied,
				Attribution: session.Attribution{Speaker: true, AddressedToAssistant: true},
			}
			got, err := o.Intent.Parse(context.Background(), in, o.Intent.Inspect(in))
			var want session.IntentCandidate
			if tc.wantSpeech != "" {
				want = session.IntentCandidate{IntentID: "a1", Input: text, Speech: tc.wantSpeech, AddressedToAssistant: true}
			}
			wantCalls := int32(1)
			if tc.denied {
				wantCalls = 0
			}
			if got != want || !errors.Is(err, tc.wantErr) || calls.Load() != wantCalls {
				t.Fatalf("candidate=%+v err=%v calls=%d, want candidate=%+v err=%v calls=%d", got, err, calls.Load(), want, tc.wantErr, wantCalls)
			}
		})
	}
}

func TestESP32FormatAnswerPort(t *testing.T) {
	for _, tc := range []struct{ input, answer string }{
		{"请问，一加一等于几？知说数字。", "2"},
		{"圆周率的最后一位是什么？只说数字。", "没有最后一位。"},
	} {
		o, k := policyPortFixture(t)
		k.RequestID = "answer-format"
		attachPorts(&o, func(_ context.Context, id, system, payload string) (string, error) {
			if id != k.RequestID || payload != tc.input || !strings.Contains(system, "真实性优先于格式") || !strings.Contains(system, "阿拉伯数字") {
				t.Error("answer request lost original text or format priority")
			}
			return tc.answer, nil
		})
		req := session.AnswerRequest{Key: k, DecisionID: "d1", IntentID: "a1", Purpose: "conversation", Input: tc.input}
		got, err := o.Answer.Answer(context.Background(), req)
		if err != nil || got.Text != tc.answer || got.Key != k || got.DecisionID != req.DecisionID {
			t.Fatal(got, err)
		}
	}
}
