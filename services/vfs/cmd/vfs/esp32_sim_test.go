package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/access"
	"vfs.local/server/app/model"
	"vfs.local/server/app/server"
	"vfs.local/server/app/session"
)

// TestESP32Simulator is a single-device loopback harness. The browser gets
// pixels and PCM from a local bridge, never a ticket or the model credentials.
func TestESP32Simulator(t *testing.T) {
	dir := os.Getenv("VFS_TEST_ESP32_SIM_DIR")
	if dir == "" {
		t.Skip("opt-in ESP32 desktop simulator")
	}
	if !filepath.IsAbs(dir) || server.EnsurePrivateDir(dir) != nil {
		t.Fatal("private simulator directory required")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("use an empty simulator directory")
	}
	path := func(name string) string { return filepath.Join(dir, name) }
	publish := func(name string, data []byte) {
		tmp := path(name + ".new")
		if os.WriteFile(tmp, data, 0600) != nil || os.Rename(tmp, path(name)) != nil {
			t.Fatal("cannot publish simulator control")
		}
	}

	var piece atomic.Int32
	var p model.Provider
	var text = simAnswer
	live := os.Getenv("VFS_TEST_ESP32_SIM_LIVE")
	switch live {
	case "", "0":
		p = simScript(t, &piece)
	case "1":
		upstream := simLive(t)
		p, text = upstream, upstream.Text
	default:
		t.Fatal("invalid simulator mode")
	}

	const device = "esp-host"
	var options atomic.Pointer[session.PolicyOptions]
	bind := func(_ context.Context, id string) (session.PolicyOptions, error) {
		if o := options.Swap(nil); id == device && o != nil {
			return *o, nil
		}
		return session.PolicyOptions{}, access.ErrDenied
	}
	srv := httptest.NewTLSServer(server.NewWithPolicy([]string{"127.0.0.1"}, dir, p, nil, bind))
	defer srv.Close()
	publish("ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	info, _ := json.Marshal(map[string]any{"url": "wss" + srv.URL[5:] + "/vfs", "ca": path("ca.pem"), "device": device, "live": live == "1"})
	publish("connect.json", info)
	defer os.Remove(path("connect.json"))
	defer os.Remove(path("ticket"))
	defer os.Remove(path("ca.pem"))
	t.Logf("local simulator ready, live=%t", live == "1")
	var current session.PolicyOptions
	var recovery session.ResumeBinding
	var n int
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for range tick.C {
		if os.Remove(path("stop")) == nil {
			return
		}
		resume := os.Remove(path("resume")) == nil
		if !resume && os.Remove(path("issue")) != nil {
			continue
		}
		if !resume {
			n++
			piece.Store(0)
			key := fmt.Sprintf("sim-%d", n)
			reg := access.NewRegistry()
			const dst = "sim-route"
			if err := reg.Bind(key, access.Scope{Subject: "synthetic", Workspace: "test", Device: device, Purpose: "conversation",
				Version: 1, ExpiresAt: time.Now().Add(time.Hour), Actions: []string{session.IntentParseAction, session.ModelAnswerAction},
				Destinations: []string{dst}, Private: true, Verified: true}); err != nil {
				t.Fatal("test scope")
			}
			current = session.PolicyOptions{Access: reg, OriginalCallKey: key, ConnectionGeneration: 1,
				ParseDestination: dst, AnswerDestination: dst, Attribute: func(session.TurnKey) session.Attribution {
					return session.Attribution{Speaker: true, AddressedToAssistant: true}
				}}
			attachPorts(&current, text)
			recovery = session.ResumeBinding{Store: session.NewResumeStore(1), Owner: key, Device: device, Active: func() bool { return true }}
		} else if n == 0 {
			continue
		}
		o, r := current, recovery
		r.Resume = resume
		o.Recovery = &r
		options.Store(&o)
		ticket, err := server.Issue(device, dir)
		if err != nil {
			t.Fatal("cannot issue test ticket")
		}
		publish("ticket", []byte(ticket))
	}
}

// Only the local Zip and correction adapters receive PCM. The chat and
// synthesis client never follows a redirect or uses a proxy.
type simModel interface {
	model.SplitProvider
	Text(context.Context, string, string, string) (string, error)
}

func simLive(t *testing.T) simModel {
	t.Helper()
	u, err := url.Parse(os.Getenv("VOICE_BASE_URL"))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") != "" ||
		os.Getenv("VOICE_API_KEY") == "" || os.Getenv("VFS_ZIP_WS") == "" || os.Getenv("VFS_QWEN_POST") == "" {
		t.Fatal("missing approved gateway or loopback ASR")
	}
	u.Path = "/v1/"
	cfg := model.Config{Stages: map[string]model.Stage{}}
	for stage, id := range map[string]string{"llm": "botinkit", "tts": "tts"} {
		cfg.Stages[stage] = model.Stage{URL: u.String(), Model: id, Protocol: "https", KeyEnv: "VOICE_API_KEY", Probe: "request", TimeoutMS: 25000}
	}
	p, err := captionProvider(model.New(cfg, nil))
	if err != nil {
		t.Fatal("invalid loopback ASR")
	}
	return p.(simModel)
}

// One synthetic ASR stream per detected piece. The second piece deliberately
// disagrees with the whole-turn correction. No text comes from a person's mic.
type simFixture struct {
	espStreaming
	audio map[string][]byte
}

const (
	simRoute = "请告诉我出发地，我可以帮你比较高铁和飞机，再推荐合适的路线。"
	simWhy   = "因为需要知道从哪里出发。"
)

// Synthesize only these three public fixture strings, once before opening
// the call. Neither microphone samples nor runtime text enter a command.
func simVoice(t *testing.T) map[string][]byte {
	t.Helper()
	dir := t.TempDir()
	samples := make(map[string][]byte)
	for i, phrase := range []string{"你想去哪儿？需要我推荐吗？", simRoute, simWhy} {
		path := filepath.Join(dir, fmt.Sprintf("%d.aiff", i))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := exec.CommandContext(ctx, "/usr/bin/say", "-v", "Tingting", "-r", "150", "-o", path, phrase).Run(); err != nil {
			cancel()
			t.Fatal("offline simulator requires macOS say with Tingting")
		}
		pcm, err := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error", "-i", path, "-ar", "24000", "-ac", "1", "-f", "s16le", "-").Output()
		cancel()
		if err != nil || len(pcm) < 960 || len(pcm)%2 != 0 {
			t.Fatal("offline simulator requires ffmpeg PCM conversion")
		}
		samples[phrase] = pcm
		t.Logf("fixture=%d pcm_24k_samples=%d", i, len(pcm)/2)
	}
	return samples
}

func simScript(t *testing.T, piece *atomic.Int32) simFixture {
	pieces := []string{"我想去", "北经，怎么走？", "嗯", "为什么", "先听我说", "今天下午我准备去公园"}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/audio/stream", func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		phrase := pieces[min(int(piece.Add(1))-1, len(pieces)-1)]
		chars := []rune(phrase)
		for i := 0; ; i++ {
			kind, b, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.TextMessage && string(b) == "Done" {
				_ = ws.WriteJSON(map[string]any{"text": phrase, "final": true})
				return
			}
			if kind != websocket.BinaryMessage || len(b) != 640 {
				return
			}
			if i == 3 || i == 14 {
				n := min(2, len(chars))
				if i == 14 {
					n = len(chars)
				}
				if ws.WriteJSON(map[string]any{"text": string(chars[:n]), "final": false}) != nil {
					return
				}
			}
		}
	})
	mux.HandleFunc("/v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		n := int(piece.Load())
		if n == 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		text := pieces[min(n, len(pieces))-1]
		if n == 2 {
			text = "我想去北京，怎么走？"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": text})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return simFixture{audio: simVoice(t), espStreaming: espStreaming{asr: model.LiveASR{ZipURL: "ws" + srv.URL[4:] + "/v1/audio/stream", CorrectURL: srv.URL + "/v1/audio/transcriptions"}}}
}
func simAnswer(_ context.Context, id, _, input string) (string, error) {
	if !strings.HasPrefix(id, "parse-") {
		if strings.Contains(input, "北京") {
			return simRoute, nil
		}
		return simWhy, nil
	}
	var r struct{ Text string }
	if json.Unmarshal([]byte(input), &r) != nil || (r.Text != "我想去北京，怎么走？" && r.Text != "为什么") {
		return `{"kind":"ParseFailure","reason":"unavailable"}`, nil
	}
	span := fmt.Sprintf("[0,%d]", utf8.RuneCountInString(r.Text))
	return strings.NewReplacer(policyQuestion, r.Text, "[0,8]", span).Replace(policyQuestionFrame), nil
}

func (f simFixture) Speak(_ context.Context, _ model.Request, _ model.Transcript, answer string, _ model.Publish) (model.Result, error) {
	pcm, ok := f.audio[answer]
	if !ok {
		return model.Result{}, errors.New("unexpected scripted response")
	}
	return model.Result{Answer: answer, Audio: pcm}, nil
}
