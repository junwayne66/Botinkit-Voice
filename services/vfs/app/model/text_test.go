package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestT039Text(t *testing.T) {
	const system = "按给定结构返回候选。"
	const input = "合成投影\n用户说：先听。"
	const stream = `data: {"choices":[{"delta":{"content":"{\n  \"text\": \""}}]}

data: {"choices":[{"delta":{"content":"先听。**示例**\"\n}"},"finish_reason":"stop"}]}

data: [DONE]
`
	client, calls := t039TextClient(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.String() != "https://example.invalid/v1/chat/completions" ||
			req.Header.Get("X-Request-ID") != "t039-text" || req.Header.Get("Content-Type") != "application/json" ||
			req.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		var payload struct {
			Model              string
			Messages           []Message
			Stream             bool
			Temperature        *float64
			MaxTokens          int             `json:"max_tokens"`
			ReasoningEffort    string          `json:"reasoning_effort"`
			ChatTemplateKwargs map[string]bool `json:"chat_template_kwargs"`
			Tools              json.RawMessage
			ToolChoice         json.RawMessage `json:"tool_choice"`
		}
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		wantMessages := []Message{{Role: "system", Content: system}, {Role: "user", Content: input}}
		if payload.Model != "llm-test" || !payload.Stream || !slices.Equal(payload.Messages, wantMessages) ||
			payload.MaxTokens <= 128 || payload.Temperature == nil || *payload.Temperature != 0 || payload.ReasoningEffort != "none" ||
			len(payload.Tools) != 0 || len(payload.ToolChoice) != 0 {
			t.Fatalf("unexpected completion payload: %+v", payload)
		}
		if enabled, ok := payload.ChatTemplateKwargs["enable_thinking"]; !ok || enabled {
			t.Fatalf("unexpected template options: %v", payload.ChatTemplateKwargs)
		}
		return t039TextResponse(http.StatusOK, "text/event-stream", stream), nil
	})
	got, err := client.Text(context.Background(), "t039-text", system, input)
	if want := "{\n  \"text\": \"先听。**示例**\"\n}"; err != nil || got != want || *calls != 1 {
		t.Fatalf("Text = %q, %v, calls = %d; want %q, nil, 1", got, err, *calls, want)
	}
}

func TestT039TextRejectsInvalidOutput(t *testing.T) {
	const done = "\n\ndata: [DONE]\n"
	for _, tc := range []struct {
		name, body, code string
	}{
		{"malformed", "data: {" + done, "sse_error"},
		{"incomplete", `data: {"choices":[{"delta":{"content":"部分结果"},"finish_reason":"stop"}]}` + "\n", "incomplete"},
		{"truncated", `data: {"choices":[{"delta":{"content":"部分结果"},"finish_reason":"length"}]}` + done, "incomplete_display"},
		{"empty", `data: {"choices":[{"delta":{"content":"  "},"finish_reason":"stop"}]}` + done, "empty_answer"},
		{"tool", `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"display_board","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + done, "not_negotiated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, calls := t039TextClient(func(*http.Request) (*http.Response, error) {
				return t039TextResponse(http.StatusOK, "text/event-stream", tc.body), nil
			})
			got, err := client.Text(context.Background(), "t039-invalid", "系统提示", "合成输入")
			stage, code := Failure(err)
			if got != "" || stage != "llm" || code != tc.code || *calls != 1 {
				t.Fatalf("Text = %q, %v, calls = %d; want llm/%s, 1 call", got, err, *calls, tc.code)
			}
		})
	}
}

func TestT039TextPreservesPlainAnswer(t *testing.T) {
	const stream = `data: {"choices":[{"delta":{"content":"**\n下一行。"},"finish_reason":"stop"}]}

data: [DONE]
`
	client, _ := t039TextClient(func(*http.Request) (*http.Response, error) {
		return t039TextResponse(http.StatusOK, "text/event-stream", stream), nil
	})
	got, err := client.Text(context.Background(), "t039-answer", "系统提示", "合成输入")
	if want := "**\n下一行。"; err != nil || got != want {
		t.Fatalf("Text = %q, %v; want %q, nil", got, err, want)
	}
}

func TestT039TextDoesNotRetry(t *testing.T) {
	client, calls := t039TextClient(func(*http.Request) (*http.Response, error) {
		return t039TextResponse(http.StatusServiceUnavailable, "application/json", "{}"), nil
	})
	got, err := client.Text(context.Background(), "t039-unavailable", "系统提示", "合成输入")
	stage, code := Failure(err)
	if got != "" || stage != "llm" || code != "request_failed" || *calls != 1 {
		t.Fatalf("Text = %q, %v, calls = %d; want llm/request_failed, 1 call", got, err, *calls)
	}
}

func TestT039TextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, calls := t039TextClient(func(req *http.Request) (*http.Response, error) {
		cancel()
		if err := req.Context().Err(); !errors.Is(err, context.Canceled) {
			t.Fatalf("request context = %v, want cancellation", err)
		}
		const late = "data: {\"choices\":[{\"delta\":{\"content\":\"迟到结果\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n"
		return t039TextResponse(http.StatusOK, "text/event-stream", late), nil
	})
	for _, id := range []string{"t039-in-flight", "t039-already-canceled"} {
		got, err := client.Text(ctx, id, "系统提示", "合成输入")
		if got != "" || !errors.Is(err, context.Canceled) || *calls != 1 {
			t.Fatalf("%s: Text = %q, %v, calls = %d; want cancellation, 1 total call", id, got, err, *calls)
		}
	}
}

func t039TextClient(send c03Transport) (*Client, *int) {
	calls := 0
	transport := c03Transport(func(req *http.Request) (*http.Response, error) {
		calls++
		defer req.Body.Close()
		return send(req)
	})
	cfg := Config{Stages: map[string]Stage{
		"llm": {URL: "https://example.invalid/v1/", Model: "llm-test", KeyEnv: "T039_TEST_KEY", Protocol: "https", Probe: "request", TimeoutMS: 2000, Board: true},
	}}
	return newClient(cfg, &http.Client{Transport: transport}, func(string) string { return "synthetic-token" }), &calls
}

func t039TextResponse(status int, mime, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {mime}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}
