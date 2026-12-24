package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestT012CascadePairedReplay(t *testing.T) {
	const (
		asrPath   = "/v1/audio/transcriptions"
		llmPath   = "/v1/chat/completions"
		ttsPath   = "/v1/audio/speech"
		finalText = "不是三点，改四点，先别发。"
		proposal  = "提案：改到四点，先不发送。"
		toolCall  = `{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"dispatch_change","arguments":"{\"time\":\"04:00\"}"}}]},"finish_reason":"tool_calls"}]}`
	)
	draftPCM := pcmFixture(12, -35, 2)
	fullPCM := append(bytes.Clone(draftPCM), pcmFixture(-4, 26, 8)...)
	for _, tc := range []struct {
		name string
		live bool
	}{
		{name: "A0_segment"},
		{name: "A1_correction", live: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			oldCtx, cancelOld := context.WithCancel(ctx)
			defer cancelOld()
			live := LiveASR{CorrectURL: "http://127.0.0.1:1" + asrPath}
			var calls []string
			transport := c03Transport(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodPost {
					t.Fatalf("unexpected upstream request: %s %s", req.Method, req.URL)
				}
				defer req.Body.Close()
				var mime string
				var body []byte
				switch req.URL.Path {
				case asrPath:
					file, _, err := req.FormFile("file")
					if err != nil {
						t.Fatal(err)
					}
					defer file.Close()
					wav, err := io.ReadAll(file)
					if err != nil {
						t.Fatal(err)
					}
					mime, body = "application/json", []byte(`{"text":"`+finalText+`"}`)
					switch {
					case req.URL.String() == live.CorrectURL && bytes.Equal(wav, inputWAV(draftPCM)):
						calls = append(calls, "correct:old")
						// Replay the caller's continuation signal before the peer returns its old success.
						cancelOld()
						body = []byte(`{"text":"改到三点。"}`)
					case req.URL.String() == live.CorrectURL && bytes.Equal(wav, inputWAV(fullPCM)):
						calls = append(calls, "correct:full")
					case req.URL.Host == "example.invalid" && bytes.Equal(wav, inputWAV(fullPCM)):
						calls = append(calls, "asr:full")
					default:
						t.Fatalf("unexpected ASR input or destination %s", req.URL)
					}
				case llmPath:
					calls = append(calls, "llm")
					var payload struct {
						Messages []Message
						Tools    []struct{ Function struct{ Name string } }
					}
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
						t.Fatal(err)
					}
					if n := len(payload.Messages); n == 0 || !strings.HasPrefix(payload.Messages[n-1].Content, finalText+"\n") {
						t.Fatalf("completion input did not use the resumed transcript: %+v", payload.Messages)
					}
					if len(payload.Tools) != 1 || payload.Tools[0].Function.Name != "display_board" {
						t.Fatalf("advertised tools = %+v, want display_board only", payload.Tools)
					}
					event := `{"choices":[{"delta":{"content":"` + proposal + `"},"finish_reason":"stop"}]}`
					if req.Header.Get("X-Request-ID") == "t012-dispatch" {
						event = toolCall
					}
					mime, body = "text/event-stream", []byte("data: "+event+"\n\ndata: [DONE]\n")
				case ttsPath:
					calls = append(calls, "tts")
					var payload struct{ Input string }
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || payload.Input != proposal {
						t.Fatalf("speech input = %q, err = %v", payload.Input, err)
					}
					mime, body = "audio/wav", waveFixture(16000, 0, 3, 6)
				default:
					t.Fatalf("unexpected upstream request: %s %s", req.Method, req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {mime}},
					Body: io.NopCloser(bytes.NewReader(body))}, nil
			})
			cfg := Config{Stages: make(map[string]Stage)}
			for _, stage := range stageNames {
				cfg.Stages[stage] = Stage{URL: "https://example.invalid/v1/", Protocol: "https", Model: stage,
					KeyEnv: "T012_TEST_KEY", Probe: "request", TimeoutMS: 2000, Board: stage == "llm"}
			}
			client := newClient(cfg, &http.Client{Transport: transport}, func(string) string { return "synthetic-token" })
			in := Request{ID: "t012-proposal", PCM: fullPCM, Board: true}
			var transcript Transcript
			var err error
			wantCalls := []string{"asr:full"}
			// Listen-only drives the recognition port. Choosing a port is the caller's responsibility.
			if tc.live {
				original := correctionClient.Transport
				correctionClient.Transport = transport
				t.Cleanup(func() { correctionClient.Transport = original })
				if late, err := live.Correct(oldCtx, draftPCM); late != "" || !errors.Is(err, context.Canceled) {
					t.Fatalf("late correction = %q, err = %v", late, err)
				}
				transcript.Text, err = live.Correct(ctx, fullPCM)
				wantCalls = []string{"correct:old", "correct:full"}
			} else {
				transcript, err = client.Transcribe(ctx, in)
			}
			if err != nil || transcript.Text != finalText || !slices.Equal(calls, wantCalls) {
				t.Fatalf("recognition-only replay: text = %q, calls = %v, want %v, err = %v", transcript.Text, calls, wantCalls, err)
			}

			var events []string
			publish := func(kind string, _ map[string]any) error {
				events = append(events, kind)
				return nil
			}
			result, err := client.Respond(ctx, in, transcript, publish)
			wantCalls = append(wantCalls, "llm", "tts")
			if err != nil || result.Answer != proposal || len(result.Audio) == 0 || !slices.Equal(calls, wantCalls) ||
				!slices.Equal(events, []string{"response.output_audio_transcript.delta"}) {
				t.Fatalf("proposal replay: answer = %q, audio bytes = %d, calls = %v, events = %v, err = %v",
					result.Answer, len(result.Audio), calls, events, err)
			}

			in.ID = "t012-dispatch"
			events = nil
			result, err = client.Respond(ctx, in, transcript, publish)
			stage, code := Failure(err)
			if stage != "llm" || code != "invalid_display" || result.Answer != "" || len(result.Audio) != 0 ||
				len(events) != 0 || !slices.Equal(calls, append(wantCalls, "llm")) {
				t.Fatalf("business tool replay: answer = %q, audio bytes = %d, calls = %v, events = %v, err = %v",
					result.Answer, len(result.Audio), calls, events, err)
			}
		})
	}
}
