package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

type c03Transport func(*http.Request) (*http.Response, error)

func (send c03Transport) RoundTrip(req *http.Request) (*http.Response, error) { return send(req) }

func TestC03ModelProducerReplay(t *testing.T) {
	data, err := os.ReadFile("../../../../contracts/v1/cases/C03.json")
	if err != nil {
		t.Fatal(err)
	}
	var suite struct {
		Valid   []json.RawMessage
		Replays []struct {
			Name, Probe, Entry, Transcript, Answer, Interrupt string
			RequestID                                         string `json:"request_id"`
			Status                                            int
			PublishedAnswer                                   bool `json:"published_answer"`
			Failure, Calls                                    []string
		} `json:"cascade_replays"`
	}
	if err := json.Unmarshal(data, &suite); err != nil {
		t.Fatal(err)
	}
	for _, tc := range suite.Replays {
		t.Run(tc.Name, func(t *testing.T) {
			cfg, err := Decode(bytes.NewReader(suite.Valid[0]))
			if err != nil {
				t.Fatal(err)
			}
			for name, stage := range cfg.Stages {
				stage.Probe, stage.TimeoutMS = tc.Probe, 2000
				if tc.Interrupt == "timeout" && name == "llm" {
					stage.TimeoutMS = 30
				}
				cfg.Stages[name] = stage
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			in := Request{ID: tc.RequestID, PCM: pcmFixture(12, -35, 2)}
			var mu sync.Mutex
			var calls []string
			snapshot := func() []string {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(calls)
			}
			reply := func(status int, mime string, body []byte) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {mime}},
					Body: io.NopCloser(bytes.NewReader(body))}, nil
			}
			client := newClient(cfg, &http.Client{Transport: c03Transport(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				calls = append(calls, r.Method+" "+r.URL.Path)
				mu.Unlock()
				if r.Host != "example.invalid" || r.Header.Get("Authorization") != "Bearer synthetic-token" {
					t.Error("unexpected destination or fixture authorization")
				}
				if r.Method == http.MethodGet {
					return reply(200, "application/json", []byte(`{"data":[{"id":"asr"},{"id":"botinkit"},{"id":"tts"}]}`))
				}
				defer r.Body.Close()
				if r.Header.Get("X-Request-ID") != in.ID {
					t.Error("lost request identity", r.Header)
				}
				switch r.URL.Path {
				case "/v1/audio/transcriptions":
					if r.FormValue("model") != cfg.Stages["asr"].Model {
						t.Error("wrong ASR model")
					}
					f, _, err := r.FormFile("file")
					if err != nil {
						return nil, err
					}
					defer f.Close()
					if pcm, err := io.ReadAll(f); err != nil || !bytes.Equal(pcm, inputWAV(in.PCM)) {
						t.Error("incorrect ASR input", err)
					}
					b, _ := json.Marshal(map[string]string{"text": tc.Transcript})
					return reply(200, "application/json", b)
				case "/v1/chat/completions":
					var req struct {
						Model    string
						Messages []Message
						Stream   bool
					}
					if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != cfg.Stages["llm"].Model || !req.Stream ||
						len(req.Messages) == 0 || !strings.HasPrefix(req.Messages[len(req.Messages)-1].Content, tc.Transcript+"\n") {
						t.Error("LLM did not receive the frozen transcript", req)
					}
					if tc.Interrupt == "cancel" {
						cancel()
					}
					if tc.Interrupt == "cancel" || tc.Interrupt == "timeout" {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					if tc.Status != 0 {
						return reply(tc.Status, "application/json", nil)
					}
					delta, _ := json.Marshal(tc.Answer)
					sse := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n", delta)
					return reply(200, "text/event-stream", []byte(sse))
				case "/v1/audio/speech":
					var req struct{ Model, Input string }
					if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != cfg.Stages["tts"].Model || req.Input != tc.Answer {
						t.Error("wrong TTS request", req)
					}
					if tc.Interrupt == "cancel_tts" {
						cancel()
						<-r.Context().Done()
					}
					return reply(200, "audio/wav", waveFixture(16000, 0, 3, 6))
				default:
					return nil, fmt.Errorf("unexpected upstream path %s", r.URL.Path)
				}
			})}, func(string) string { return "synthetic-token" })
			for range 3 {
				ready, status := Status(client)
				b, _ := json.Marshal(status)
				if !ready || bytes.Count(b, []byte(`"unknown"`)) != 3 {
					t.Fatal("initial status", ready, string(b))
				}
			}
			if len(snapshot()) != 0 {
				t.Fatal("status performed upstream I/O", snapshot())
			}
			if err := client.BeforeCall(ctx); err != nil {
				t.Fatal(err)
			}
			prefix := 0
			if tc.Probe == "catalog" {
				prefix = 1
			}
			if !slices.Equal(snapshot(), tc.Calls[:prefix]) {
				t.Fatal("unexpected call.before traffic", snapshot())
			}
			var published []string
			publish := func(kind string, fields map[string]any) error {
				published = append(published, kind)
				switch kind {
				case "conversation.item.input_audio_transcription.completed":
					if fields["text"] != tc.Transcript {
						t.Error(fields)
					}
				case "response.output_audio_transcript.delta":
					if fields["delta"] != tc.Answer {
						t.Error(fields)
					}
				}
				return nil
			}
			var result Result
			if tc.Entry == "whole" {
				result, err = client.Generate(ctx, in, publish)
			} else {
				transcript, asrErr := client.Transcribe(ctx, in)
				if asrErr != nil || transcript.Text != tc.Transcript || !slices.Equal(snapshot(), tc.Calls[:2*prefix+1]) {
					t.Fatalf("ASR-only before response: %+v %v %v", transcript, asrErr, snapshot())
				}
				result, err = client.Respond(ctx, in, transcript, publish)
			}
			if got := snapshot(); !slices.Equal(got, tc.Calls) {
				t.Fatalf("requests %v, want %v (error %v)", got, tc.Calls, err)
			}
			if len(tc.Failure) > 0 {
				stage, code := Failure(err)
				var wantPublished []string
				if tc.PublishedAnswer {
					wantPublished = []string{"response.output_audio_transcript.delta"}
				}
				if err == nil || !slices.Equal([]string{stage, code}, tc.Failure) || len(result.Audio) != 0 || !slices.Equal(published, wantPublished) {
					t.Fatalf("failure %v; events %v; audio bytes %d", err, published, len(result.Audio))
				}
				return
			}
			wantEvents := []string{"response.output_audio_transcript.delta"}
			if tc.Entry == "whole" {
				wantEvents = append([]string{"conversation.item.input_audio_transcription.completed"}, wantEvents...)
			}
			if err != nil || result.Text != tc.Transcript || result.Answer != tc.Answer ||
				!bytes.Equal(result.Audio, pcmFixture(0, 2, 4, 6)) || !slices.Equal(published, wantEvents) {
				t.Fatalf("result %+v, events %v, error %v", result, published, err)
			}
		})
	}
}
