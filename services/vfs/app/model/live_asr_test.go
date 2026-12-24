package model

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func zipFixture(t *testing.T, serve func(*websocket.Conn)) LiveASR {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		serve(ws)
	}))
	t.Cleanup(server.Close)
	return LiveASR{ZipURL: "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/audio/stream"}
}

func TestLiveASRIncremental(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	frames := make(chan []byte, 1)
	frames <- bytes.Repeat([]byte{1}, 640)
	a := zipFixture(t, func(ws *websocket.Conn) {
		for i, text := range []string{"你", "你好"} {
			kind, frame, err := ws.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(frame, bytes.Repeat([]byte{byte(i + 1)}, 640)) {
				t.Errorf("bad frame %d: %v", i, err)
				return
			}
			ws.WriteJSON(map[string]any{"text": text, "final": false})
		}
		kind, msg, err := ws.ReadMessage()
		if err != nil || kind != websocket.TextMessage || string(msg) != "Done" {
			t.Errorf("expected Done: %v", err)
			return
		}
		ws.WriteJSON(map[string]any{"text": "你好啊", "final": true})
	})
	var seen []string
	final, err := a.Stream(ctx, frames, func(text string) {
		seen = append(seen, text)
		// The second frame only exists after the first partial has arrived.
		if len(seen) == 1 {
			frames <- bytes.Repeat([]byte{2}, 640)
			close(frames)
		}
	})
	if err != nil || final != "你好啊" || strings.Join(seen, "/") != "你/你好" {
		t.Fatalf("partials=%v final=%q err=%v", seen, final, err)
	}
}

func TestLiveASRDisconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	disconnected := make(chan struct{})
	a := zipFixture(t, func(ws *websocket.Conn) {
		cancel()
		if _, _, err := ws.ReadMessage(); err != nil {
			close(disconnected)
		}
	})
	_, err := a.Stream(ctx, make(chan []byte), nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
	select {
	case <-disconnected:
	case <-time.After(time.Second):
		t.Fatal("socket stayed open")
	}
}

func TestLiveASREarlyFinal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	a := zipFixture(t, func(ws *websocket.Conn) {
		ws.WriteJSON(map[string]any{"final": true, "text": "早到的结果"})
	})
	if text, err := a.Stream(ctx, make(chan []byte), nil); err == nil || text != "" || ctx.Err() != nil {
		t.Fatalf("unexpected early final %q: %v", text, err)
	}
}

func TestLiveASRCorrect(t *testing.T) {
	pcm := bytes.Repeat([]byte{1, 2}, 640)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" ||
			r.FormValue("model") != "Qwen3-ASR-0.6B" || r.FormValue("language") != "zh" ||
			r.FormValue("response_format") != "json" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected correction request")
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		wav, err := io.ReadAll(f)
		if err != nil || !bytes.Equal(wav, inputWAV(pcm)) {
			t.Error("whole utterance PCM did not round-trip")
		}
		io.WriteString(w, `{"text":" 你好啊 "}`)
	}))
	defer s.Close()
	a := LiveASR{CorrectURL: s.URL + "/v1/audio/transcriptions"}
	if text, err := a.Correct(context.Background(), pcm); err != nil || text != "你好啊" {
		t.Fatalf("text=%q err=%v", text, err)
	}
}

func TestLiveASRCorrectionFailures(t *testing.T) {
	for _, mode := range []string{"timeout", "redirect", "server", "empty", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/audio/transcriptions" {
					t.Error("followed redirect")
					return
				}
				switch mode {
				case "timeout":
					io.Copy(io.Discard, r.Body)
					select {
					case <-r.Context().Done():
					case <-time.After(time.Second):
						t.Error("correction was not canceled")
					}
				case "redirect":
					http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
				case "server":
					w.WriteHeader(http.StatusServiceUnavailable)
					io.WriteString(w, `{"text":"不应采用"}`)
				case "empty":
					io.WriteString(w, `{"text":"  "}`)
				case "invalid":
					io.WriteString(w, `{"text":1}`)
				}
			}))
			defer s.Close()
			a := LiveASR{CorrectURL: s.URL + "/v1/audio/transcriptions", CorrectTimeout: 100 * time.Millisecond}
			text, err := a.Correct(context.Background(), make([]byte, 640))
			if text != "" || err == nil || mode == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("unexpected correction %q: %v", text, err)
			}
		})
	}
}

func TestLiveASRUnknownTokens(t *testing.T) {
	for source, want := range map[string]string{
		"今天<unk><unk>集合":     "今天□集合",
		"小<unk>婷开始旁听":        "小□婷开始旁听",
		"我想听朋克音乐":            "我想听朋克音乐",
		"<unk> <unk>":        "",
		"<unk>\u00a0<unk>":   "",
		"我<UNK>\u3000<unk>想": "我□想",
	} {
		got, _, err := liveResult([]byte(`{"final":true,"text":"` + source + `"}`))
		if got != want || (err != nil) != (want == "") {
			t.Errorf("got %q, %v for %q", got, err, source)
		}
	}
}

func TestEmptyStreamResultNeedsValidFinal(t *testing.T) {
	for _, bad := range []string{`{"text":""}`, `{"final":true}`, `{"final":true,"text":null}`} {
		a := zipFixture(t, func(ws *websocket.Conn) { ws.ReadMessage(); ws.WriteMessage(websocket.TextMessage, []byte(bad)) })
		frames := make(chan []byte)
		close(frames)
		_, err := a.Stream(context.Background(), frames, nil)
		if _, reason := Failure(err); reason != "invalid_asr" {
			t.Errorf("malformed response %s: %s", bad, reason)
		}
	}
}

func TestDesktopStreamHandshake(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		attempts int32
		success  bool
	}{
		{"upstream_unavailable", http.StatusBadGateway, 2, true},
		{"stalled_upgrade", 0, 2, true},
		{"denied", http.StatusUnauthorized, 1, false},
		{"after_upgrade", http.StatusSwitchingProtocols, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			frame := bytes.Repeat([]byte{5}, 640)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 && tc.code != http.StatusSwitchingProtocols {
					if tc.code == 0 {
						select {
						case <-r.Context().Done():
						case <-time.After(3 * time.Second):
						}
					} else {
						w.WriteHeader(tc.code)
					}
					return
				}
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.Close()
				typ, buf, err := ws.ReadMessage()
				if err != nil || typ != websocket.BinaryMessage || !bytes.Equal(buf, frame) {
					t.Error("first frame")
					return
				}
				if tc.code == http.StatusSwitchingProtocols {
					return
				}
				typ, buf, err = ws.ReadMessage()
				if err != nil || typ != websocket.TextMessage || string(buf) != "Done" {
					t.Error("extra frame")
					return
				}
				ws.WriteJSON(map[string]any{"text": "出门", "final": true})
			}))
			defer srv.Close()
			a := LiveASR{ZipURL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/audio/stream", desktop: &desktopLink{token: "fixture"}}
			frames := make(chan []byte, 1)
			frames <- frame
			close(frames)
			text, err := a.Stream(context.Background(), frames, nil)
			if (err == nil) != tc.success || tc.success && text != "出门" || attempts.Load() != tc.attempts {
				t.Fatalf("text=%q err=%v upgrades=%d", text, err, attempts.Load())
			}
		})
	}
}

func TestDesktopTwoStalledUpgradesShareOneDeadline(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
		}
	}))
	defer srv.Close()
	a := LiveASR{ZipURL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/audio/stream", desktop: &desktopLink{token: "fixture"}}
	frames := make(chan []byte, 1)
	frames <- make([]byte, 640)
	close(frames)
	start := time.Now()
	_, err := a.Stream(context.Background(), frames, nil)
	if elapsed := time.Since(start); err == nil || attempts.Load() != 2 || elapsed > StreamHandshakeTimeout+400*time.Millisecond || len(frames) != 1 {
		t.Fatalf("err=%v attempts=%d elapsed=%v untouched=%d", err, attempts.Load(), elapsed, len(frames))
	}
}
