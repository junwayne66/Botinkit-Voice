package vfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The peer binds only the test process's ephemeral loopback, with its own TLS certificate.
func fixture(t *testing.T, runPeer func(*websocket.Conn, string)) Config {
	return gatedFixture(t, nil, runPeer)
}

func gatedFixture(t *testing.T, beforeStart func(), runPeer func(*websocket.Conn, string)) Config {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vfs" || r.Header.Get("Authorization") != "Bearer temporary-test-value" || r.Header.Get("Device-Id") != "fixture" {
			w.WriteHeader(403)
			return
		}
		upgrade := websocket.Upgrader{Subprotocols: []string{"vfs.v1"}}
		conn, err := upgrade.Upgrade(w, r, nil)
		if err != nil {
			t.Error("test upgrade")
			return
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(8 * time.Second))
		_ = conn.WriteJSON(fields{"type": "session.created", "session_id": "sid", "capabilities": fields{
			"input_audio":       fields{"codecs": []string{"pcm16"}, "sample_rates": []int{16000}, "chunk_period_ms": 20},
			"output_audio":      fields{"codecs": []string{"pcm16"}, "sample_rate": 24000},
			"interaction_modes": []string{"call", "wake"},
		}})
		start := receive(t, conn, 1, "conversation.start", "")
		cv, _ := start["conversation_id"].(string)
		if cv == "" || start["trigger"] != "call" {
			t.Error("missing call mode")
			return
		}
		if beforeStart != nil {
			beforeStart()
		}
		_ = conn.WriteJSON(fields{"type": "conversation.started", "conversation_id": cv, "session_id": "sid", "server_event_seq": 1})
		m := receive(t, conn, 2, "input_audio.started", cv)
		if m["epoch"] != float64(0) || m["first_ts"] != float64(0) {
			t.Error("capture origin")
			return
		}
		runPeer(conn, cv)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	token, ca := filepath.Join(dir, "test.token"), filepath.Join(dir, "test.crt")
	if err := os.WriteFile(token, []byte("temporary-test-value\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	return Config{URL: "wss" + strings.TrimPrefix(srv.URL, "https") + "/vfs", DeviceID: "fixture", TokenFile: token, CAFile: ca}
}

func TestDiscardBeforeReadyAndAcrossMute(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	mic, w := io.Pipe()
	defer w.Close()
	commands := make(chan Command, 2)
	end := make(chan struct{})
	// One full stale frame and one read that straddles the opening of the gate.
	before := func() { _, _ = w.Write(bytes.Repeat([]byte{0x11}, UplinkBytes+UplinkBytes/2)) }
	c := gatedFixture(t, before, func(ws *websocket.Conn, cv string) {
		defer close(end)
		check := func(epoch uint16) {
			fresh := bytes.Repeat([]byte{0x42}, UplinkBytes)
			if _, err := w.Write(append(bytes.Repeat([]byte{0x11}, UplinkBytes/2), fresh...)); err != nil {
				t.Error("capture not running before or during handshake")
				return
			}
			kind, b, err := ws.ReadMessage()
			f, parseErr := ParseFrame(b)
			if err != nil || parseErr != nil || kind != websocket.BinaryMessage || f.Epoch != epoch || f.Seq != 0 || f.TS != 0 || !bytes.Equal(f.PCM, fresh) {
				t.Errorf("epoch %d leaked stale microphone audio or lost its first clean frame", epoch)
			}
		}
		check(0)
		commands <- Mute
		receive(t, ws, 3, "input_audio_mute.commit", cv)
		before()
		commands <- Unmute
		receive(t, ws, 4, "input_audio_unmute.commit", cv)
		receive(t, ws, 5, "input_audio.started", cv)
		check(1)
		cancel()
		receive(t, ws, 6, "conversation.end", cv)
	})
	err := Call(ctx, c, mic, new(recording), commands)
	select {
	case <-end:
	case <-time.After(time.Second):
		t.Fatal("microphone was not drained before conversation.started")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func receive(t *testing.T, c *websocket.Conn, n int, kind, cv string) fields {
	t.Helper()
	var in fields
	if c.ReadJSON(&in) != nil || in["type"] != kind || in["session_id"] != "sid" || in["event_id"] != "c-"+strconv.Itoa(n) || cv != "" && in["conversation_id"] != cv {
		t.Errorf("expected %s #%d", kind, n)
	}
	return in
}
func inputWAV(t *testing.T) *bytes.Reader {
	p := vector(t, "uplink")[16:]
	return wavInput(append(bytes.Clone(p), p[:12]...))
}
func wavInput(data []byte) *bytes.Reader {
	b := make([]byte, 44)
	copy(b, "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(len(data)+36))
	copy(b[8:], "WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data")
	binary.LittleEndian.PutUint32(b[40:], uint32(len(data)))
	return bytes.NewReader(append(b, data...))
}

func TestTLSSmoke(t *testing.T) {
	down, tail := vector(t, "downlink"), vector(t, "tail")
	ended := make(chan struct{})
	c := fixture(t, func(ws *websocket.Conn, cv string) {
		defer close(ended)
		for i := 0; i < 2; i++ {
			kind, p, err := ws.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage {
				t.Error("missing media")
				return
			}
			f, err := ParseFrame(p)
			if err != nil || f.Direction != Up || f.Epoch != 0 || f.Seq != uint16(i) || f.TS != uint32(320*i) || f.Flags != byte(i+1) || (i == 1 && len(f.PCM) != 12) {
				t.Error("capture packet")
				return
			}
		}
		receive(t, ws, 3, "input_audio_buffer.commit", cv)
		_ = ws.WriteJSON(fields{"type": "control.ack", "ack_event_id": "c-3", "result": "ok"})
		_ = ws.WriteJSON(fields{"type": "response.created", "response_id": "r1", "item_id": "i1", "epoch": 1, "server_event_seq": 2})
		for _, b := range [][]byte{down, down, tail} {
			_ = ws.WriteMessage(websocket.BinaryMessage, b)
		}
		_ = ws.WriteJSON(fields{"type": "response.done", "status": "completed", "response_id": "r1", "epoch": 1, "server_event_seq": 3})
		receive(t, ws, 4, "conversation.end", cv)
	})
	var output bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := Smoke(ctx, c, inputWAV(t), &output); err != nil {
		t.Fatal(err)
	}
	<-ended
	b := output.Bytes()
	if len(b) != 44+960+128 || binary.LittleEndian.Uint32(b[24:]) != 24000 || binary.LittleEndian.Uint32(b[40:]) != 1088 || !bytes.Equal(b[44:], append(bytes.Clone(down[16:]), tail[16:]...)) {
		t.Fatal("wrong output WAV or repeated samples")
	}
}

func TestSmokeEarlyReply(t *testing.T) {
	replay := c01SDKCases(t).Replay
	for _, tc := range []struct {
		name   string
		ack    string
		second bool
		want   string
	}{
		{"trailing silence", "ok", false, ""},
		{"second turn after clear", "ok", true, "multiple turns"},
		{"commit rejected", "rejected", false, "unexpected vfs.v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			down := vector(t, "downlink")
			in := make([]byte, 8*UplinkBytes)
			copy(in, vector(t, "uplink")[16:])
			if tc.second {
				copy(in[7*UplinkBytes:], in[:UplinkBytes])
			}
			var out bytes.Buffer
			p, ctx, conn := c01SDKSocket(t, 4*time.Second)
			go func() {
				dial := func(context.Context) (*websocket.Conn, error) { return conn, nil }
				p.result <- smoke(ctx, dial, wavInput(in), &out, nil)
			}()
			p.event(replay.Server["hello"], nil)
			cv := p.control("conversation.start")["conversation_id"]
			p.event(replay.Server["started"], cv)
			start := p.control("input_audio.started")
			for i := 0; i < 8; i++ {
				kind, _, err := p.ReadMessage()
				if err != nil || kind != websocket.BinaryMessage {
					t.Fatalf("client stopped before sending the complete WAV: %v", err)
				}
				if i != 0 {
					continue
				}
				p.event(fields{"type": "turn.committed", "turn_id": "first", "server_event_seq": 2}, cv)
				p.event(fields{"type": "response.created", "response_id": "r", "item_id": "i", "epoch": 1, "server_event_seq": 3}, cv)
				p.send(websocket.BinaryMessage, down)
				p.event(fields{"type": "response.done", "response_id": "r", "epoch": 1, "status": "completed", "server_event_seq": 4}, cv)
				p.event(fields{"type": "control.ack", "ack_event_id": start["event_id"], "result": "ok"}, nil)
			}
			commit := p.control("input_audio_buffer.commit")
			if tc.second {
				p.event(fields{"type": "output_audio_buffer.clear", "response_id": "r", "epoch": 1, "server_event_seq": 5}, cv)
				p.event(fields{"type": "turn.committed", "turn_id": "second", "server_event_seq": 6}, cv)
			} else {
				p.event(fields{"type": "control.ack", "ack_event_id": commit["event_id"], "result": tc.ack}, nil)
			}
			if tc.want == "" {
				p.control("conversation.end")
			}
			p.wantClose()
			err := <-p.result
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || out.Len() != 0 {
					t.Fatalf("unexpected result: %v, %d bytes", err, out.Len())
				}
			} else if err != nil || out.Len() != 44+DownlinkBytes || !bytes.Equal(out.Bytes()[44:], down[16:]) {
				t.Fatalf("lost completed response: %v", err)
			}
		})
	}
}

func TestFailureScope(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		file bool
		keep bool
	}{
		{`{"type":"error","code":"stage_failed","fatal":false}`, false, true},
		{`{"type":"error","fatal":false}`, true, false},
		{`{"type":"error","fatal":true}`, false, false},
		{`{"type":"error"}`, false, false},
	} {
		var e event
		if err := json.Unmarshal([]byte(tc.raw), &e); err != nil {
			t.Fatal(err)
		}
		s := call{wire: &wire{session: "sid"}, started: true, file: tc.file}
		if err := s.control(e); (err == nil) != tc.keep {
			t.Errorf("file=%t %s: %v", tc.file, tc.raw, err)
		}
	}
}

func TestDisconnectDoesNotProduceWAV(t *testing.T) {
	c := fixture(t, func(ws *websocket.Conn, cv string) {})
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := Smoke(ctx, c, inputWAV(t), &out); !errors.Is(err, ErrDisconnected) || out.Len() != 0 {
		t.Fatal("lost connection produced output")
	}
}

func TestTLSOnly(t *testing.T) {
	for _, u := range []string{"ws://invalid.local/vfs", "wss://invalid.local/other", "wss://invalid.local/vfs?query=1"} {
		if _, err := (Config{URL: u, DeviceID: "fixture"}).dial(context.Background()); !errors.Is(err, errConfig) {
			t.Fatal("unsafe URL")
		}
	}
	c := fixture(t, func(ws *websocket.Conn, cv string) { t.Error("wrong TLS name accepted") })
	c.ServerName = "mismatched.invalid"
	if _, err := c.dial(context.Background()); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatal("missing name verification")
	}
}

func TestDeviceMuteCancelHangup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	in, w := io.Pipe()
	defer w.Close()
	commands := make(chan Command, 4)
	ended := make(chan struct{})
	c := fixture(t, func(ws *websocket.Conn, cv string) {
		defer close(ended)
		commands <- Mute
		receive(t, ws, 3, "input_audio_mute.commit", cv)
		commands <- Unmute
		receive(t, ws, 4, "input_audio_unmute.commit", cv)
		m := receive(t, ws, 5, "input_audio.started", cv)
		if m["epoch"] != float64(1) {
			t.Error("unmute reused epoch")
		}
		_ = ws.WriteJSON(fields{"type": "response.created", "epoch": 1, "item_id": "old", "response_id": "old"})
		_ = ws.WriteJSON(fields{"type": "error", "code": "stage_failed", "fatal": false, "response_id": "old"})
		_ = ws.WriteJSON(fields{"type": "output_audio_buffer.clear", "epoch": 1, "response_id": "old"})
		_ = ws.WriteJSON(fields{"type": "response.done", "epoch": 1, "response_id": "old", "status": "failed"})
		_ = ws.WriteJSON(fields{"type": "response.created", "epoch": 2, "item_id": "i", "response_id": "r"})
		down := vector(t, "downlink")
		binary.LittleEndian.PutUint16(down[4:], 2)
		_ = ws.WriteMessage(websocket.BinaryMessage, down)
		receive(t, ws, 6, "response.cancel", cv)
		cancel()
		receive(t, ws, 7, "conversation.end", cv)
	})
	out := &notifier{interrupt: commands}
	if err := Call(ctx, c, in, out, commands); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-ended
	if !out.stopped {
		t.Error("no local stop")
	}
}

type notifier struct {
	stopped   bool
	interrupt chan<- Command
}

func (n *notifier) WritePCM([]byte) error { n.interrupt <- Interrupt; return nil }
func (n *notifier) Stop()                 { n.stopped = true }

func TestRejectUnknownCapabilities(t *testing.T) {
	s := call{wire: new(wire)}
	if !errors.Is(s.control(event{Type: "session.created", Session: "sid"}), ErrProtocol) {
		t.Fatal("missing codecs accepted")
	}
}

func TestHeartbeatDuringMute(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the real five-second heartbeat")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	in, w := io.Pipe()
	defer w.Close()
	commands := make(chan Command, 2)
	ended := make(chan struct{})
	c := fixture(t, func(ws *websocket.Conn, cv string) {
		defer close(ended)
		commands <- Mute
		receive(t, ws, 3, "input_audio_mute.commit", cv)
		if _, err := w.Write(make([]byte, UplinkBytes)); err != nil {
			t.Error("input pipeline stopped during mute")
			return
		}
		m := receive(t, ws, 4, "session.heartbeat", cv)
		if stamp, ok := m["t"].(float64); !ok || stamp < 4900 || stamp > 7000 {
			t.Error("unexpected heartbeat time")
		}
		_ = ws.WriteJSON(fields{"type": "session.heartbeat_ack", "t": m["t"]})
		cancel()
		receive(t, ws, 5, "conversation.end", cv)
	})
	if err := Call(ctx, c, in, new(recording), commands); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-ended
}

func TestWAVRequirements(t *testing.T) {
	b, _ := io.ReadAll(inputWAV(t))
	for _, offset := range []int{0, 4, 20, 22, 24, 34, 40} {
		corrupted := bytes.Clone(b)
		corrupted[offset]++
		if _, err := readWAV(bytes.NewReader(corrupted)); !errors.Is(err, ErrWAV) {
			t.Fatalf("accepted invalid WAV field at %d", offset)
		}
	}
}

func TestBlockedInputAndOldGeneration(t *testing.T) {
	c := &call{wire: &wire{origin: time.Now()}}
	c.gate.Store(2)
	if err := c.upload(sample{generation: 0, pcm: make([]byte, UplinkBytes)}); err != nil || c.seq != 0 {
		t.Fatal("unmute replayed old input")
	}
	c.muted = true
	if err := c.upload(sample{generation: 2, pcm: make([]byte, UplinkBytes)}); err != nil || c.seq != 0 {
		t.Fatal("muted input sent")
	}
}

func TestCaptureAnnouncementBarrier(t *testing.T) {
	p, ctx, conn := c01SDKSocket(t, 2*time.Second)
	mic, w := io.Pipe()
	defer w.Close()
	go func() {
		dial := func(context.Context) (*websocket.Conn, error) { return conn, nil }
		p.result <- run(ctx, dial, mic, nil, new(recording), p.commands, nil)
	}()
	write := func(pcm []byte) {
		t.Helper()
		if _, err := w.Write(pcm); err != nil {
			t.Fatalf("write microphone PCM: %v", err)
		}
	}
	check := func(epoch uint16) {
		t.Helper()
		if m := p.control("input_audio.started"); m["epoch"] != float64(epoch) || m["first_ts"] != float64(0) {
			t.Fatalf("epoch %d capture origin: %v", epoch, m)
		}
		fresh := bytes.Repeat([]byte{0x42}, UplinkBytes)
		write(append(bytes.Repeat([]byte{0x22}, UplinkBytes/2), fresh...))
		kind, b, err := p.ReadMessage()
		f, parseErr := ParseFrame(b)
		if err != nil || parseErr != nil || kind != websocket.BinaryMessage || f.Direction != Up || f.Flags != Start ||
			f.Epoch != epoch || f.Seq != 0 || f.TS != 0 || !bytes.Equal(f.PCM, fresh) {
			t.Fatalf("epoch %d first clean frame: kind=%d epoch=%d seq=%d ts=%d errors=%v/%v", epoch, kind, f.Epoch, f.Seq, f.TS, err, parseErr)
		}
	}
	replay := c01SDKCases(t).Replay.Server
	p.event(replay["hello"], nil)
	cv := p.control("conversation.start")["conversation_id"]
	// The half-frame starts before the gate opens and ends after the announcement.
	stale := bytes.Repeat([]byte{0x11}, UplinkBytes+UplinkBytes/2)
	write(stale)
	p.event(replay["started"], cv)
	check(0)
	p.command(Mute)
	p.control("input_audio_mute.commit")
	write(stale)
	p.command(Unmute)
	p.control("input_audio_unmute.commit")
	check(1)
	p.cancel()
	p.control("conversation.end")
	p.wantExit(context.Canceled)
}
