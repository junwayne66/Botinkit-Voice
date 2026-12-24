package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/access"
	"vfs.local/server/app/model"
	"vfs.local/server/app/server"
	"vfs.local/server/app/session"
)

// The child owns the actual ESP32 C01 session. Only the transport and sample
// clock are simulated. A drained frame here is not acoustic playback evidence.
func runESPCall(t *testing.T, host string, upstream model.Provider, text func(context.Context, string, string, string) (string, error), inputs [2][]byte, disconnect bool) {
	t.Helper()
	runESPReplay(t, host, upstream, text, inputs, espReplay{disconnect: disconnect})
}

func runESPReplay(t *testing.T, host string, upstream model.Provider, text func(context.Context, string, string, string) (string, error), inputs [2][]byte, check espReplay) {
	t.Helper()
	disconnect := check.disconnect
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	dir := t.TempDir()
	var attempts atomic.Int32
	store := session.NewResumeStore(1)
	suspended := make(chan struct{}, 1)
	observe := func(e session.Event) {
		if e.Kind == "CallSuspended" {
			select {
			case suspended <- struct{}{}:
			default:
			}
		}
	}
	firstReason := "interrupt"
	if disconnect {
		firstReason = "disconnect"
	}
	bind := func(ctx context.Context, device string) (session.PolicyOptions, error) {
		reg := access.NewRegistry()
		o := session.PolicyOptions{Access: reg, OriginalCallKey: "synthetic-call", ConnectionGeneration: 1,
			ParseDestination: "test-route", AnswerDestination: "test-route",
			Attribute: func(session.TurnKey) session.Attribution {
				return session.Attribution{Speaker: true, AddressedToAssistant: true}
			}}
		if device != "esp-host" {
			return o, access.ErrDenied
		}
		err := reg.Bind(o.OriginalCallKey, access.Scope{Subject: "synthetic", Workspace: "test", Device: device, Purpose: "conversation", Version: 1, ExpiresAt: time.Now().Add(2 * time.Minute), Actions: []string{"intent_parse", "model.answer"}, Destinations: []string{"test-route"}, Private: true, Verified: true})
		if disconnect {
			o.Recovery = &session.ResumeBinding{Store: store, Owner: "synthetic/v1", Device: device, Active: func() bool { return true }, Resume: attempts.Add(1) > 1}
		}
		attachPorts(&o, text)
		return o, err
	}
	srv := httptest.NewTLSServer(server.NewWithPolicy([]string{"127.0.0.1"}, dir, upstream, observe, bind))
	defer srv.Close()
	dial := func() *websocket.Conn {
		token, err := server.Issue("esp-host", dir)
		if err != nil {
			t.Fatal("test admission")
		}
		d := websocket.Dialer{TLSClientConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig, Subprotocols: []string{"vfs.v1"}}
		ws, r, err := d.DialContext(ctx, "wss"+srv.URL[5:]+"/vfs", http.Header{"Authorization": {"Bearer " + token}, "Device-Id": {"esp-host"}})
		if err != nil || r.StatusCode != 101 || ws.Subprotocol() != "vfs.v1" {
			t.Fatal("device handshake")
		}
		t.Log("WSS 101 vfs.v1")
		return ws
	}
	ws := dial()
	defer func() { ws.Close() }()
	proc := exec.CommandContext(ctx, host, "--captions")
	proc.Env = []string{"LANG=C"}
	in, err := proc.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := proc.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = proc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		in.Close()
		if proc.Wait() != nil {
			t.Error("host exited abnormally")
		}
	}()
	scan := bufio.NewScanner(out)
	start := time.Now()
	ms := func() int64 { return time.Since(start).Milliseconds() }
	var capturing bool
	var played, ack, stops, clear, completed, cancelled, final, flush int
	var firstEpoch string
	var secondPlayed, resumed, ready bool
	turns := map[string]bool{}
	var caption, captionTurn string
	var revision int
	var early bool
	idx, pos := 0, 0
	var captionExpected, sealed bool
	var partials int
	step := func(op string, data []byte) {
		if _, err := fmt.Fprintf(in, "%d %s %x\n", ms(), op, data); err != nil {
			t.Fatal("host write")
		}
		for scan.Scan() {
			f := strings.Fields(scan.Text())
			if len(f) < 2 {
				t.Fatalf("host rejected %s at %d", op, ms())
			}
			switch f[0] {
			case "caption":
				if len(f) == 4 && caption == "" {
					f = append(f, "")
				}
				if len(f) != 5 || !captionExpected || f[2] != captionTurn || f[3] != strconv.Itoa(revision) || (f[1] != "0" && f[1] != "1") || (f[1] == "1") != sealed {
					t.Fatal("unexpected caption state")
				}
				raw, err := hex.DecodeString(f[4])
				if err != nil || string(raw) != caption {
					t.Fatal("C++ caption diverged from the VFS snapshot")
				}
				captionExpected = false
				if !sealed && strings.TrimSpace(caption) != "" {
					partials++
					if idx == 0 && pos < len(inputs[0]) {
						early = true
					}
					t.Logf("%d ms C++ partial turn=%d chars=%d", ms(), final+1, len([]rune(caption)))
				}
			case "ok":
				if captionExpected {
					t.Fatal("missing C++ caption")
				}
				if len(f) != 3 {
					t.Fatal("bad host status")
				}
				flush, err = strconv.Atoi(f[1])
				if err != nil {
					t.Fatal(err)
				}
				capturing = f[2] == "1"
				if resumed && !ready && capturing {
					t.Fatal("capturing before ready")
				}
				return
			case "play":
				if len(f) != 3 {
					t.Fatal("invalid render")
				}
				if resumed && !ready {
					t.Fatal("rendered before ready")
				}
				if clear == 0 && !resumed {
					if firstEpoch == "" {
						firstEpoch = f[1]
					} else if f[1] != firstEpoch {
						t.Fatal("multiple epochs before clear")
					}
				} else if f[1] == firstEpoch {
					t.Fatal("old epoch rendered after clear")
				}
				if strings.Trim(f[2], "0") == "" {
					continue
				}
				if played == 0 || (clear > 0 || resumed) && !secondPlayed {
					t.Logf("%d ms first nonzero render epoch %s", ms(), f[1])
				}
				if clear > 0 || resumed {
					secondPlayed = true
				}
				played++
			case "text", "audio":
				b, err := hex.DecodeString(f[1])
				if err != nil {
					t.Fatal(err)
				}
				if disconnect {
					check.uplink(t, f[0], b, resumed, ready)
				}
				kind := websocket.BinaryMessage
				if f[0] == "text" {
					kind = websocket.TextMessage
					var msg struct{ Type, Reason string }
					if json.Unmarshal(b, &msg) != nil {
						t.Fatal("bad control")
					}
					if msg.Type == "playback.ack" {
						ack++
					}
					if msg.Type == "playback.stopped" {
						stops++
						if (stops == 1 && msg.Reason != firstReason) || (stops == 2 && msg.Reason != "done") {
							t.Fatalf("unexpected stop %s", msg.Reason)
						}
						t.Logf("%d ms local stop %s", ms(), msg.Reason)
					}
				}
				ws.SetWriteDeadline(time.Now().Add(time.Second))
				if err := ws.WriteMessage(kind, b); err != nil {
					t.Fatal("device write")
				}
			default:
				t.Fatal("host format")
			}
		}
		t.Fatal("host disconnected")
	}
	step("open", nil)
	type packet struct {
		k int
		b []byte
	}
	startRead := func(ws *websocket.Conn) <-chan packet {
		ch := make(chan packet, 12)

		go func() {
			defer close(ch)
			for {
				k, b, err := ws.ReadMessage()
				if err != nil {
					return
				}
				select {
				case ch <- packet{k, b}:
				case <-ctx.Done():
					return
				}
			}
		}()
		return ch
	}
	ch := startRead(ws)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()

	for completed == 0 || stops < 2 {
		select {
		case <-ctx.Done():
			t.Fatalf("call timed out after %d finals, %d renders", final, played)
		case m, ok := <-ch:
			if !ok {
				t.Fatal("unexpected disconnect")
			}
			if m.k == websocket.BinaryMessage {
				if disconnect && !resumed && check.oldPCM == nil {
					check.oldPCM = m.b
				}
				step("audio", m.b)
				continue
			}
			var e espControl
			if json.Unmarshal(m.b, &e) != nil {
				t.Fatal("bad event")
			}
			check.event(t, e, m.b, resumed)
			if e.Type == "conversation.item.input_audio_transcription.delta" || e.Type == "conversation.item.input_audio_transcription.completed" {
				isFinal := e.Type == "conversation.item.input_audio_transcription.completed"
				captionExpected = e.Turn != captionTurn || e.Revision != revision || isFinal != sealed
				if !captionExpected && e.Text != caption {
					t.Fatal("changed caption without a new revision")
				}
				caption, captionTurn, revision = e.Text, e.Turn, e.Revision
				sealed = isFinal
			}
			switch e.Type {
			case "conversation.item.input_audio_transcription.completed":
				if e.Turn == "" || turns[e.Turn] {
					t.Fatal("duplicate or unbound final")
				}
				turns[e.Turn] = true
				final++
			case "output_audio_buffer.clear":
				clear++
			case "response.done":
				switch e.Status {
				case "completed":
					completed++
				case "cancelled":
					cancelled++
				default:
					t.Fatal("unexpected terminal")
				}
			case "response.created":
			case "session.ready":
				ready = true
			case "error":
				t.Fatalf("protocol error %s", e.Code)
			default:
				step("text", m.b)
				continue
			}
			t.Logf("%d ms %s %s", ms(), e.Type, e.Status)
			step("text", m.b)
			if resumed && e.Type == "response.created" {
				check.replayOld(t, step)
			}
		case <-tick.C:
			step("step", nil)
			if !capturing {
				continue
			}
			if idx == 0 && played >= 6 {
				idx = 1
				pos = 0
				if disconnect {
					step("lost", nil)
					ws.Close()
					for range ch {
					}
					select {
					case <-suspended:
					case <-time.After(2 * time.Second):
						t.Fatal("missing suspend")
					}
					ws = dial()
					ch = startRead(ws)
					resumed = true
					step("open", nil)
					continue
				}
			}
			b := make([]byte, 640)
			if pos < len(inputs[idx]) {
				if pos == 0 {
					t.Logf("%d ms input %d", ms(), idx+1)
				}
				pos += copy(b, inputs[idx][pos:])
			}
			step("pcm", b)
		}
	}
	step("bye", nil)
	t.Logf("accepted partial captions=%d early=%t", partials, early)
	if _, live := upstream.(interface{ CaptionASR() model.LiveASR }); live && !early {
		t.Fatal("no caption before first input drained")
	}
	t.Logf("finals=%d renders=%d ack=%d stops=%d clear=%d flush=%d cancelled=%d completed=%d", final, played, ack, stops, clear, flush, cancelled, completed)
	want := 1
	if disconnect {
		want = 0
	}
	check.finish(t, final)
	if ready != disconnect || !secondPlayed || played < 7 || ack == 0 || stops != 2 || clear != want || cancelled != want || completed != 1 {
		t.Fatal("missing interruption or completion evidence")
	}
}

type espCascade struct{ model.Provider }

func (espCascade) BeforeCall(context.Context) error { return nil }
func (espCascade) RollingMS() int                   { return 0 }
func (espCascade) Transcribe(context.Context, model.Request) (model.Transcript, error) {
	return model.Transcript{Text: "为什么"}, nil
}
func (espCascade) Respond(context.Context, model.Request, model.Transcript, model.Publish) (model.Result, error) {
	panic("policy bypass")
}
func (espCascade) Speak(_ context.Context, _ model.Request, _ model.Transcript, answer string, _ model.Publish) (model.Result, error) {
	b := make([]byte, 960*85)
	for i := 1; i < len(b); i += 2 {
		b[i] = 10
	}
	return model.Result{Answer: answer, Audio: b}, nil
}

func TestESP32HostPolicy(t *testing.T) { testESPCase(t, espCascade{}, false) }
func TestESP32HostRecovery(t *testing.T) {
	testESPCase(t, espZip(t, []string{"为什么", "为什么"}), true)
}

type espStreaming struct {
	espCascade
	asr model.LiveASR
}

func (p espStreaming) CaptionASR() model.LiveASR { return p.asr }

func TestESP32HostStreaming(t *testing.T) {
	testESPCase(t, espZip(t, []string{"为什么", "为什么"}), false)
}

func espZip(t *testing.T, pieces []string) espStreaming {
	t.Helper()
	var next atomic.Int32
	// Revisions arrive over the real transport before the ASR fixture sees Done.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		idx := int(next.Add(1) - 1)
		if idx >= len(pieces) {
			t.Error("unexpected ASR piece")
			return
		}
		phrase := pieces[idx]
		for n := 0; ; n++ {
			kind, b, err := ws.ReadMessage()
			if err != nil {
				t.Error(err)
				return
			}
			if kind == websocket.TextMessage && string(b) == "Done" {
				if err := ws.WriteJSON(map[string]any{"text": phrase, "final": true}); err != nil {
					t.Error(err)
				}
				return
			}
			if kind != websocket.BinaryMessage || len(b) != 640 {
				t.Error("expected 20ms PCM")
				return
			}
			if n == 3 {
				if err := ws.WriteJSON(map[string]any{"text": string([]rune(phrase)[:min(2, len([]rune(phrase)))]), "final": false}); err != nil {
					t.Error(err)
					return
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	return espStreaming{asr: model.LiveASR{ZipURL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/audio/stream"}}
}

func testESPCase(t *testing.T, upstream model.Provider, disconnect bool) {
	host := os.Getenv("VFS_TEST_ESP32_HOST")
	if host == "" {
		t.Skip("set VFS_TEST_ESP32_HOST to the local C++ host_session test binary")
	}
	var calls atomic.Int32
	text := func(ctx context.Context, id, sys, input string) (string, error) {
		calls.Add(1)
		if strings.HasPrefix(id, "parse-") {
			return `{"kind":"IntentFrame","segments":[{"id":"s","span":[0,3],"source":"speaker","addressee":"assistant","force":"request","acts":[{"id":"a","kind":"chat.ask","status":"resolved","slots":[],"links":[],"evidence":[{"span":[0,3],"text":"为什么"}]}]}]}`, nil
		}
		return "这是合成测试回答。", nil
	}
	b := make([]byte, 640*16)
	for i := 1; i < len(b); i += 2 {
		b[i] = 25
	}
	runESPCall(t, host, upstream, text, [2][]byte{b, b}, disconnect)
	if calls.Load() != 4 {
		t.Fatalf("model calls %d", calls.Load())
	}
}
