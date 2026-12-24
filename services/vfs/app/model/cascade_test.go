package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const plainSSE = `: ping
data: {"choices":[{"delta":{"content":"**好"}}]}

data: {"choices":[{"delta":{"content":"的。**第二句。"},"finish_reason":"stop"}]}
data: {"choices":[]}
data: [DONE]
`
const displaySSE = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"display_board","arguments":"{\"speech\":\"请看。\","}}]}}]}
data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"markdown\":\"## 清单\"}"}}]},"finish_reason":"tool_calls"}]}
data: [DONE]
`

func cascadeFixture(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cfg := Config{Stages: map[string]Stage{}}
	for _, name := range []string{"asr", "llm", "tts"} {
		key := "TEST_" + strings.ToUpper(name) + "_KEY"
		t.Setenv(key, "local-fixture")
		cfg.Stages[name] = Stage{URL: srv.URL + "/", Model: name + "1", KeyEnv: key, Protocol: "http", Probe: "request", TimeoutMS: 3000, Board: name == "llm"}
	}
	return New(cfg, srv.Client())
}

func TestCascade(t *testing.T) {
	for _, tc := range []struct {
		name, sse, want string
		board           bool
	}{
		{"plain", plainSSE, "好的。", false},
		{"board-enabled-plain", plainSSE, "好的。", true},
		{"display", displaySSE, "请看。", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := Request{ID: "turn-id", PCM: pcmFixture(12, -35, 2), Board: tc.board, History: []Message{{Role: "user", Content: "历史"}}}
			var n atomic.Int32
			c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.Header.Get("X-Request-ID") != in.ID {
					t.Error("missing turn identity")
				}
				switch n.Add(1) {
				case 1:
					if r.URL.Path != "/audio/transcriptions" || r.FormValue("model") != "asr1" || r.FormValue("language") != "zh" || r.FormValue("response_format") != "json" {
						t.Error("ASR form mismatch")
					}
					f, h, err := r.FormFile("file")
					if err != nil {
						t.Error(err)
						return
					}
					defer f.Close()
					data, _ := io.ReadAll(f)
					if h.Filename != "turn.wav" || h.Header.Get("Content-Type") != "audio/wav" || len(data) != 44+len(in.PCM) || string(data[:4]) != "RIFF" || !bytes.Equal(data[24:28], []byte{0x80, 0x3e, 0, 0}) || !bytes.Equal(data[44:], in.PCM) {
						t.Error("ASR WAV mismatch")
					}
					io.WriteString(w, `{"text":" 你好 "}`)
				case 2:
					var body struct {
						Model    string
						Messages []Message
						Stream   bool
						Tools    []struct{ Function struct{ Name string } }
						Choice   string `json:"tool_choice"`
						Max      int    `json:"max_tokens"`
					}
					if r.URL.Path != "/chat/completions" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "llm1" || !body.Stream ||
						len(body.Messages) != 3 || body.Messages[1] != in.History[0] || !strings.HasPrefix(body.Messages[2].Content, "你好\n") {
						t.Error("LLM request mismatch")
					}
					if tc.board {
						if len(body.Tools) != 1 || body.Tools[0].Function.Name != "display_board" || body.Choice != "auto" || body.Max != 512 {
							t.Error("missing display tool")
						}
					} else if body.Tools != nil || body.Max != 128 || body.Choice != "" {
						t.Error("unexpected tool")
					}
					w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
					io.WriteString(w, tc.sse)
				case 3:
					var body map[string]any
					if r.URL.Path != "/audio/speech" || json.NewDecoder(r.Body).Decode(&body) != nil || body["model"] != "tts1" || body["voice"] != "alloy" || body["input"] != tc.want || body["response_format"] != "wav" || body["speed"] != float64(1) {
						t.Error("speech request mismatch")
					}
					w.Write(waveFixture(16000, 0, 3, 6))
				default:
					t.Error("unexpected replay")
				}
			})
			var events []string
			result, err := c.Generate(context.Background(), in, func(kind string, fields map[string]any) error {
				events = append(events, kind)
				switch kind {
				case "conversation.item.input_audio_transcription.completed":
					if fields["text"] != "你好" {
						t.Error("transcription")
					}
				case "response.board.display":
					if fields["markdown"] != "## 清单" || fields["format"] != "markdown" {
						t.Error("board")
					}
				case "response.output_audio_transcript.delta":
					if fields["delta"] != tc.want {
						t.Error("transcript")
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			expected := []string{"conversation.item.input_audio_transcription.completed"}
			if tc.sse == displaySSE {
				expected = append(expected, "response.board.display")
			}
			expected = append(expected, "response.output_audio_transcript.delta")
			if !reflect.DeepEqual(events, expected) || result.Answer != tc.want || result.Text != "你好" || !bytes.Equal(result.Audio, pcmFixture(0, 2, 4, 6)) {
				t.Errorf("events %v result %+v", events, result)
			}
			if result.Metrics["samples"] != 4 || result.Metrics["native_rate"] != 16000 || result.Metrics["stage"] != "media" || (tc.sse == plainSSE && (result.Metrics["deltas"] != 2 || result.Metrics["first_text_ms"] == nil)) {
				t.Errorf("metrics %+v", result.Metrics)
			}
			for _, name := range []string{"asr", "llm", "tts"} {
				if c.states[name].State != "verified" {
					t.Errorf("stage %s not verified", name)
				}
				if result.Metrics[name+"_http"] != 200 || result.Metrics[name+"_ms"] == nil {
					t.Errorf("missing %s metrics", name)
				}
			}
		})
	}
}

func TestCascadeStopsOnFirstFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stage int32
		body  string
	}{
		{"asr", 1, `{"text":" "}`},
		{"long-asr", 1, `{"text":"` + strings.Repeat("x", 16385) + `"}`},
		{"invalid", 1, "invalid"},
		{"non-sse", 2, plainSSE},
		{"no-done", 2, strings.TrimSuffix(plainSSE, "data: [DONE]\n")},
		{"bad-json", 2, "data: {\n"},
		{"long-llm", 2, strings.Replace(plainSSE, "**好", strings.Repeat("x", 16384), 1)},
		{"long-line", 2, strings.Repeat("!", 1<<20) + "\n" + plainSSE},
		{"model-error", 2, `data: {"error":"sensitive"}`},
		{"no-answer", 2, "data: [DONE]\n"},
		{"unnegotiated", 2, displaySSE},
		{"invalid-board", 2, strings.Replace(displaySSE, "## 清单", "<b>标题</b>", 1)},
		{"bad-wav", 3, string(waveFixture(24000, 0))},
		{"oversize", 3, ""},
		{"upstream", 3, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var n atomic.Int32
			c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				step := n.Add(1)
				if step == 2 && tc.name != "non-sse" {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				if step == tc.stage {
					switch tc.name {
					case "oversize":
						w.Write(make([]byte, 8<<20+1))
					case "upstream":
						http.Error(w, "sensitive", 503)
					default:
						io.WriteString(w, tc.body)
					}
					return
				}
				if step == 1 {
					io.WriteString(w, `{"text":"ok"}`)
				} else {
					io.WriteString(w, plainSSE)
				}
			})
			got, err := c.Generate(context.Background(), Request{ID: "t", PCM: pcmFixture(42), Board: tc.name == "invalid-board"}, func(kind string, _ map[string]any) error {
				if kind == "response.board.display" {
					t.Error("unexpected display")
				}
				return nil
			})
			name, _ := Failure(err)
			if err == nil || name != stageNames[tc.stage-1] || strings.Contains(err.Error(), "sensitive") || len(got.Audio) != 0 || n.Load() != tc.stage {
				t.Errorf("err %v; dispatched %d requests", err, n.Load())
			}
		})
	}
}

func TestCancelDuringHTTPBody(t *testing.T) {
	for _, stage := range []int32{1, 2, 3} {
		ctx, cancel := context.WithCancel(context.Background())
		var n atomic.Int32
		closed := make(chan struct{})
		c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			step := n.Add(1)
			io.Copy(io.Discard, r.Body)
			if step == 2 {
				w.Header().Set("Content-Type", "text/event-stream")
			}
			if step == stage {
				w.(http.Flusher).Flush()
				cancel()
				select {
				case <-r.Context().Done():
					close(closed)
				case <-time.After(2 * time.Second):
					t.Error("upstream did not close")
				}
				return
			}
			if step == 1 {
				io.WriteString(w, `{"text":"ok"}`)
			} else {
				io.WriteString(w, plainSSE)
			}
		})
		_, err := c.Generate(ctx, Request{ID: "t", PCM: pcmFixture(42)}, func(string, map[string]any) error { return nil })
		cancel()
		if !errors.Is(err, context.Canceled) || n.Load() != stage || c.states[stageNames[stage-1]].State != "unknown" {
			t.Fatalf("stage %d rejection %v calls %d", stage, err, n.Load())
		}
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("request still running")
		}
	}
}

func TestCancelOnBoardSuppressesLaterTranscriptAndSpeech(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var n atomic.Int32
	c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			io.WriteString(w, `{"text":"ok"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, displaySSE)
	})
	_, err := c.Generate(ctx, Request{ID: "t", PCM: pcmFixture(1), Board: true}, func(kind string, _ map[string]any) error {
		if ctx.Err() != nil {
			t.Error("published after cancellation")
		}
		if kind == "response.board.display" {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || n.Load() != 2 {
		t.Errorf("err %v requests %d", err, n.Load())
	}
}

func TestPublishFailurePreventsNextRequest(t *testing.T) {
	var n atomic.Int32
	c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		io.WriteString(w, `{"text":"ok"}`)
	})
	_, err := c.Generate(context.Background(), Request{ID: "t", PCM: pcmFixture(1)}, func(string, map[string]any) error { return errors.New("sensitive") })
	if err == nil || n.Load() != 1 || strings.Contains(err.Error(), "sensitive") {
		t.Errorf("publish failure %v requests %d", err, n.Load())
	}
}

func TestCascadeProbesBeforeEachPost(t *testing.T) {
	var n atomic.Int32
	c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		step := n.Add(1)
		switch step {
		case 1, 3, 5:
			if r.Method != "GET" || r.URL.Path != "/models" {
				t.Error("missing catalog check")
			}
			io.WriteString(w, `{"data":[{"id":"asr1"},{"id":"llm1"}]}`)
		case 2:
			if r.URL.Path != "/audio/transcriptions" {
				t.Error("unexpected ASR path")
			}
			io.WriteString(w, `{"text":"ok"}`)
		case 4:
			if r.URL.Path != "/chat/completions" {
				t.Error("unexpected LLM path")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, plainSSE)
		default:
			t.Error("unexpected replay or unlisted speech model")
		}
	})
	for name, s := range c.stages {
		s.Probe = "catalog"
		c.stages[name] = s
	}
	_, err := c.Generate(context.Background(), Request{ID: "t", PCM: pcmFixture(1)}, func(string, map[string]any) error { return nil })
	stage, code := Failure(err)
	if stage != "tts" || code != "model_missing" || n.Load() != 5 {
		t.Errorf("err %v requests %d", err, n.Load())
	}
}

func TestCascadeReadDeadline(t *testing.T) {
	var n atomic.Int32
	c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		io.Copy(io.Discard, r.Body)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			t.Error("body timeout did not close request")
		}
	})
	s := c.stages["asr"]
	s.TimeoutMS = 150
	c.stages["asr"] = s
	_, err := c.Generate(context.Background(), Request{ID: "t", PCM: pcmFixture(1)}, func(string, map[string]any) error { return nil })
	stage, code := Failure(err)
	if stage != "asr" || code != "timeout" || n.Load() != 1 {
		t.Errorf("err %v requests %d", err, n.Load())
	}
}
