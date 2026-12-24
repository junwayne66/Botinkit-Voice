package session

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/model"
)

type fake struct {
	before   func(context.Context) error
	generate func(context.Context, model.Request, model.Publish) (model.Result, error)
}

func (f fake) BeforeCall(ctx context.Context) error {
	if f.before == nil {
		return nil
	}
	return f.before(ctx)
}
func (f fake) Generate(ctx context.Context, r model.Request, pub model.Publish) (model.Result, error) {
	if f.generate == nil {
		return model.Result{}, errors.New("unexpected request")
	}
	return f.generate(ctx, r, pub)
}

type noBoard struct{ fake }

func (noBoard) BoardEnabled() bool { return false }

// Drive the real session loop with the same bounded queues, without a listener.
type harness struct {
	*testing.T
	in, out         chan packet
	stop            context.CancelFunc
	done, release   chan struct{}
	serial, seq, id int
	hello           fields
	evidence        chan Event
}

func openCall(t *testing.T, p model.Provider, blocked string) *harness {
	t.Helper()
	h := runCallHarness(t, p, blocked, nil)
	h.hello = h.next("session.created")
	return h
}

func runCallHarness(t *testing.T, p model.Provider, blocked string, configure func(*session)) *harness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{T: t, in: make(chan packet, 10), out: make(chan packet, 16), stop: cancel, done: make(chan struct{}), release: make(chan struct{})}
	s := newSession(ctx, p, func(kind int, data []byte) error {
		select {
		case h.out <- packet{kind, data}:
			if blocked == "binary" && kind == websocket.BinaryMessage || blocked != "" && bytes.Contains(data, []byte(`"type":"`+blocked+`"`)) {
				// The receiver will enqueue a cancel before this write can return.
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-h.release:
				}
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	s.sid = "s-gold"
	h.evidence = make(chan Event, 64)
	s.observer = func(e Event) { h.evidence <- e }
	if configure != nil {
		configure(s)
	}
	go func() { defer close(h.done); defer cancel(); s.serve(h.in) }()
	t.Cleanup(func() { cancel(); h.wait() })
	return h
}

func (h *harness) wait() {
	h.Helper()
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		h.Fatal("session did not return")
	}
}
func (h *harness) send(kind int, b []byte) {
	h.Helper()
	select {
	case h.in <- packet{kind, b}:
	case <-time.After(2 * time.Second):
		h.Fatal("input stalled")
	}
}
func (h *harness) event(m fields) {
	h.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		h.Fatal(err)
	}
	h.send(websocket.TextMessage, b)
}
func (h *harness) command(kind string, m fields) fields {
	h.Helper()
	h.id++
	if m == nil {
		m = fields{}
	}
	m["type"] = kind
	m["session_id"] = "s-gold"
	m["conversation_id"] = "gold"
	m["event_id"] = fmt.Sprintf("c-%d", h.id)
	h.event(m)
	return m
}
func (h *harness) read() packet {
	h.Helper()
	select {
	case p := <-h.out:
		return p
	case <-time.After(2 * time.Second):
		h.Fatalf("output stalled after event %d", h.serial)
	}
	return packet{}
}
func (h *harness) next(kind string) fields {
	h.Helper()
	p := h.read()
	if p.kind != websocket.TextMessage {
		h.Fatalf("unexpected audio, wanted %s", kind)
	}
	var m fields
	if err := json.Unmarshal(p.data, &m); err != nil {
		h.Fatal(err)
	}
	h.serial++
	if m["type"] != kind || m["session_id"] != "s-gold" || m["event_id"] != fmt.Sprintf("s-%d", h.serial) {
		h.Fatalf("wanted %d %s, got %v", h.serial, kind, m)
	}
	switch kind {
	case "session.created", "session.snapshot", "session.ready", "session.heartbeat_ack", "control.ack", "metrics.turn", "error", "response.output_audio_transcript.delta", "conversation.item.input_audio_transcription.delta":
		if m["server_event_seq"] != nil {
			h.Fatalf("unexpected server sequence on %s", kind)
		}
	default:
		h.seq++
		if m["server_event_seq"] != float64(h.seq) {
			h.Fatalf("wanted server sequence %d got %v", h.seq, m)
		}
	}
	return m
}
func (h *harness) ack() {
	h.Helper()
	if m := h.next("control.ack"); m["ack_event_id"] != fmt.Sprintf("c-%d", h.id) || m["result"] != "ok" {
		h.Fatal(m)
	}
}
func (h *harness) start() fields {
	h.Helper()
	m := h.command("conversation.start", fields{"trigger": "call", "board_format": "markdown"})
	h.next("conversation.started")
	h.ack()
	return m
}
func (h *harness) begin(ep uint16) {
	h.Helper()
	h.command("input_audio.started", fields{"epoch": ep, "first_ts": 0})
	h.ack()
}
func (h *harness) turn(ep uint16) fields {
	h.Helper()
	h.begin(ep)
	h.send(websocket.BinaryMessage, uplink(ep, 0, 0, 1000))
	h.command("input_audio_buffer.commit", nil)
	turn := h.next("turn.committed")
	r := h.next("response.created")
	if turn["last_speech_ts"] != float64(319) || turn["input_epoch"] != float64(ep) || turn["turn_id"] != r["turn_id"] || r["revision"] != float64(1) {
		h.Fatal(turn, r)
	}
	h.ack()
	return r
}
func (h *harness) end() {
	h.Helper()
	h.command("conversation.end", nil)
	h.next("conversation.ended")
	h.ack()
	h.wait()
	if len(h.out) != 0 {
		h.Fatal("extra events on hangup")
	}
}
func (h *harness) doneStatus(want string) {
	h.Helper()
	if m := h.next("response.done"); m["status"] != want {
		h.Fatal(m)
	}
}
func (h *harness) audio(r fields, seq, size int) {
	h.Helper()
	p := h.read()
	if p.kind != websocket.BinaryMessage || len(p.data) != size+16 {
		h.Fatalf("expected %d-byte frame, got %d bytes type=%d", size, len(p.data), p.kind)
	}
	if !bytes.Equal(p.data, frame(uint16(r["epoch"].(float64)), seq, p.data[16:], int64(binary.LittleEndian.Uint32(p.data[12:])))) {
		h.Fatal("invalid audio header")
	}
}

func TestGoldenControls(t *testing.T) {
	h := openCall(t, fake{}, "")
	var events []json.RawMessage
	if err := json.Unmarshal(gold(t, "controls.json"), &events); err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		h.send(websocket.TextMessage, e)
		var m fields
		json.Unmarshal(e, &m)
		switch m["type"] {
		case "conversation.start":
			h.next("conversation.started")
		case "session.heartbeat":
			if h.next("session.heartbeat_ack")["t"] != float64(101) {
				t.Fatal("heartbeat")
			}
			continue
		case "playback.ack":
			continue
		case "conversation.end":
			h.next("conversation.ended")
		}
		if ack := h.next("control.ack"); ack["ack_event_id"] != m["event_id"] {
			t.Fatal(ack)
		}
		if m["event_id"] == "c-3" || m["event_id"] == "c-5" {
			h.send(websocket.BinaryMessage, gold(t, "uplink.bin"))
		}
	}
	h.wait()
}

func TestReplayConflictAndLimits(t *testing.T) {
	for _, code := range []string{"invalid_event", "malformed", "invalid_id", "wrong_session", "conflict_or_expired", "invalid_start", "invalid_epoch", "bad_frame", "input_gap", "unsupported", "expired", "start_required"} {
		t.Run(code, func(t *testing.T) {
			h := openCall(t, fake{}, "")
			want := code
			if code != "start_required" {
				h.start()
			}
			switch code {
			case "invalid_event":
				h.event(fields{"type": 2})
			case "malformed":
				h.send(websocket.TextMessage, []byte("{}{}"))
			case "invalid_id":
				h.event(fields{"type": "input_audio.started", "session_id": "s-gold", "conversation_id": "gold", "event_id": "c-2.1"})
			case "wrong_session":
				h.event(fields{"type": "input_audio.started", "session_id": "other"})
			case "conflict_or_expired", "expired":
				m := h.command("input_audio_mute.commit", nil)
				h.ack()
				if code == "expired" {
					for i := 0; i < 64; i++ {
						h.command("input_audio_unmute.commit", nil)
						h.ack()
					}
					want = "reconcile_required"
				} else {
					m["type"] = "input_audio_unmute.commit"
					want = "conflict"
				}
				h.event(m)
				if ack := h.next("control.ack"); ack["ack_event_id"] != m["event_id"] || ack["result"] != want {
					t.Fatal(ack)
				}
				if code != "expired" {
					h.command("input_audio_unmute.commit", nil)
					h.ack()
					m["type"] = "input_audio_mute.commit"
					h.event(m)
					if ack := h.next("control.ack"); ack["ack_event_id"] != m["event_id"] || ack["result"] != "ok" {
						t.Fatal(ack)
					}
				}
				h.begin(0) // Neither an old nor a duplicate command may mute again.
				h.end()
				return
			case "invalid_start":
				h.command("conversation.start", fields{"trigger": "call"})
			case "invalid_epoch":
				h.command("input_audio.started", fields{"first_ts": true, "epoch": 0})
			case "bad_frame":
				h.begin(0)
				h.send(websocket.BinaryMessage, []byte{1})
			case "input_gap":
				h.begin(0)
				h.send(websocket.BinaryMessage, uplink(0, 1, 320, 500))
			default:
				h.command("unknown", nil)
			}
			if m := h.next("error"); m["code"] != want || m["fatal"] != true {
				t.Fatal(m)
			}
			h.wait()
		})
	}
}

func TestBeforeCallAndCancelledGeneration(t *testing.T) {
	var warms atomic.Int32
	warm, call := make(chan struct{}), make(chan struct{})
	started, cancelled := make(chan struct{}), make(chan struct{})
	p := fake{
		before: func(ctx context.Context) error {
			if warms.Add(1) == 1 {
				close(warm)
			}
			select {
			case <-call:
				return errors.New("late warm")
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		generate: func(ctx context.Context, r model.Request, pub model.Publish) (model.Result, error) {
			close(started)
			<-ctx.Done()
			_ = pub("response.output_audio_transcript.delta", fields{"delta": "stale"})
			close(cancelled)
			return model.Result{Audio: make([]byte, 960)}, nil
		},
	}
	h := openCall(t, p, "")
	if warms.Load() != 0 {
		t.Fatal("warm before conversation")
	}
	m := h.start()
	h.event(m)
	h.ack()
	select {
	case <-warm:
	case <-time.After(time.Second):
		t.Fatal("warm not triggered")
	}
	r := h.turn(0)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("blocked behind warmup")
	}
	close(call)
	h.event(fields{"type": "session.heartbeat", "t": 101})
	h.next("session.heartbeat_ack")
	h.command("response.cancel", fields{"epoch": r["epoch"], "response_id": r["response_id"]})
	h.next("output_audio_buffer.clear")
	h.doneStatus("cancelled")
	h.ack()
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("generation not cancelled")
	}
	h.end()
	if warms.Load() != 1 {
		t.Fatalf("got %d BeforeCall invocations", warms.Load())
	}
}

func TestStageFailureAndRetry(t *testing.T) {
	var attempts atomic.Int32
	p := fake{
		before: func(context.Context) error { return errors.New("private detail") },
		generate: func(ctx context.Context, r model.Request, p model.Publish) (model.Result, error) {
			if attempts.Add(1) == 1 {
				return model.Result{}, errors.New("private detail")
			}
			return model.Result{Text: "test", Answer: "ok", Audio: make([]byte, 960)}, nil
		},
	}
	h := openCall(t, p, "")
	h.start()
	for i := 0; i < 2; i++ {
		var r fields
		if i > 0 {
			r = h.turn(0)
		}
		m := h.next("error")
		if m["fatal"] != false || m["response_id"] != r["response_id"] || m["stage"] == nil || m["failure"] == nil || strings.Contains(fmt.Sprint(m), "private detail") {
			t.Fatal(m)
		}
	}
	h.next("output_audio_buffer.clear")
	h.doneStatus("failed")
	r := h.turn(1)
	h.audio(r, 0, 960)
	h.next("response.output_audio.done")
	h.next("metrics.turn")
	h.doneStatus("completed")
	h.command("conversation.end", nil)
	h.next("output_audio_buffer.clear")
	h.next("conversation.ended")
	h.ack()
	h.wait()
}

func TestPlaybackEvidence(t *testing.T) {
	requests := make(chan model.Request, 1)
	h := openCall(t, fake{generate: func(ctx context.Context, r model.Request, p model.Publish) (model.Result, error) {
		requests <- r
		if err := p("conversation.item.input_audio_transcription.completed", fields{"text": "test"}); err != nil {
			return model.Result{}, err
		}
		return model.Result{Text: "test", Answer: "ok", Audio: make([]byte, 960), Metrics: fields{"samples": 480}}, nil
	}}, "")
	h.start()
	for i := 0; i < 9; i++ {
		r := h.turn(uint16(i))
		h.next("conversation.item.input_audio_transcription.completed")
		req := <-requests
		if !req.Board || req.ID != r["turn_id"] || len(req.PCM) != 640 || len(req.History) != min(i, 6)*2 {
			t.Fatal("wrong request history or metadata", i, len(req.History))
		}
		h.audio(r, 0, 960)
		h.next("response.output_audio.done")
		if m := h.next("metrics.turn"); m["samples"] != float64(480) {
			t.Fatal(m)
		}
		h.doneStatus("completed")
		report := func(ack int, item any, position int) fields {
			return fields{
				"item_id": item, "epoch": r["epoch"], "response_id": r["response_id"], "ack_seq": ack, "played_ms": 20, "position_ms": position, "reason": "done",
			}
		}
		h.command("playback.ack", report(8, r["item_id"], 20))
		for _, bad := range []fields{report(9, "other", 20), report(7, r["item_id"], 20), report(9, r["item_id"], 0)} {
			h.command("playback.stopped", bad)
			h.ack()
		}
		h.command("playback.stopped", report(9, r["item_id"], 20))
		h.ack()
	}
	h.end()
}

func TestBoardCapabilityAndCancelDuringWrite(t *testing.T) {
	for _, kind := range []string{"conversation.item.input_audio_transcription.completed", "metrics.turn", "response.done"} {
		t.Run(kind, func(t *testing.T) {
			h := openCall(t, noBoard{fake{generate: func(ctx context.Context, r model.Request, p model.Publish) (model.Result, error) {
				if r.Board {
					return model.Result{}, errors.New("unexpected board")
				}
				if err := p("conversation.item.input_audio_transcription.completed", fields{"text": "test"}); err != nil {
					return model.Result{}, err
				}
				return model.Result{Text: "test", Answer: "ok", Audio: make([]byte, 960)}, nil
			}}}, kind)
			caps := h.hello["capabilities"].(map[string]any)
			if caps["supports"].(map[string]any)["board_markdown"] != false {
				t.Fatal(caps)
			}
			h.start()
			r := h.turn(0)
			h.next("conversation.item.input_audio_transcription.completed")
			if kind != "conversation.item.input_audio_transcription.completed" {
				h.audio(r, 0, 960)
				h.next("response.output_audio.done")
				h.next("metrics.turn")
			}
			if kind == "response.done" {
				h.doneStatus("completed")
			}
			h.command("response.cancel", fields{"epoch": r["epoch"], "response_id": r["response_id"]})
			close(h.release)
			h.next("output_audio_buffer.clear")
			if kind != "response.done" {
				h.doneStatus("cancelled")
			}
			h.ack()
			h.end()
		})
	}
}

func TestPacedCancelAndLateControl(t *testing.T) {
	var turns atomic.Int32
	release := make(chan struct{})
	h := openCall(t, fake{generate: func(ctx context.Context, r model.Request, p model.Publish) (model.Result, error) {
		if turns.Add(1) == 2 {
			select {
			case <-release:
			case <-ctx.Done():
				return model.Result{}, ctx.Err()
			}
		}
		if len(r.History) != 0 {
			return model.Result{}, errors.New("unplayed answer in history")
		}
		return model.Result{Text: "test", Answer: "ok", Audio: make([]byte, 960+128)}, nil
	}}, "binary")
	h.start()
	old := h.turn(0)
	h.audio(old, 0, 960)
	h.command("response.cancel", fields{"epoch": old["epoch"], "response_id": old["response_id"]})
	close(h.release)
	h.next("output_audio_buffer.clear")
	h.doneStatus("cancelled")
	h.ack()
	h.begin(1)
	h.send(websocket.BinaryMessage, uplink(1, 0, 0, 1200))
	h.command("input_audio_buffer.commit", nil)
	h.command("response.cancel", fields{"epoch": old["epoch"], "response_id": old["response_id"]})
	h.next("turn.committed")
	current := h.next("response.created")
	if current["epoch"] == old["epoch"] {
		t.Fatal("reused cancelled epoch")
	}
	h.next("control.ack")
	h.ack()
	close(release)
	h.audio(current, 0, 960)
	h.audio(current, 1, 128)
	h.next("response.output_audio.done")
	h.next("metrics.turn")
	h.doneStatus("completed")
	h.command("playback.stopped", fields{"epoch": current["epoch"], "response_id": current["response_id"], "item_id": current["item_id"],
		"ack_seq": 0, "position_ms": 22, "played_ms": 22, "reason": "done"})
	h.ack()
	h.end()
}

func TestBoundedReplacementAndRetiredOutput(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	started := make(chan struct{}, 2)
	h := openCall(t, fake{generate: func(ctx context.Context, r model.Request, p model.Publish) (model.Result, error) {
		started <- struct{}{}
		<-release
		_ = p("response.output_audio_transcript.delta", fields{"delta": "stale"})
		return model.Result{Audio: make([]byte, 960)}, nil
	}}, "")
	h.start()
	for i := 0; i < 2; i++ {
		r := h.turn(uint16(i))
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("generation blocked")
		}
		h.command("response.cancel", fields{"epoch": r["epoch"], "response_id": r["response_id"]})
		h.next("output_audio_buffer.clear")
		h.doneStatus("cancelled")
		h.ack()
	}
	h.begin(2)
	h.send(websocket.BinaryMessage, uplink(2, 0, 0, 1200))
	h.command("input_audio_buffer.commit", nil)
	h.next("turn.committed")
	r := h.next("response.created")
	if err := h.next("error"); err["response_id"] != r["response_id"] || err["failure"] != "busy" {
		t.Fatal(err)
	}
	h.next("output_audio_buffer.clear")
	h.doneStatus("failed")
	h.ack()
	h.end()
}

func TestBoardRequiresNegotiation(t *testing.T) {
	h := openCall(t, fake{generate: func(ctx context.Context, r model.Request, p model.Publish) (model.Result, error) {
		if r.Board {
			return model.Result{}, errors.New("board not requested")
		}
		if err := p("response.board.display", fields{"format": "markdown", "markdown": "hidden"}); err != nil {
			return model.Result{}, err
		}
		return model.Result{Text: "request", Answer: "ok", Audio: make([]byte, 960)}, nil
	}}, "")
	h.command("conversation.start", fields{"trigger": "call"})
	h.next("conversation.started")
	h.ack()
	r := h.turn(0)
	h.audio(r, 0, 960)
	h.next("response.output_audio.done")
	h.next("metrics.turn")
	h.doneStatus("completed")
	h.command("playback.stopped", fields{"epoch": r["epoch"], "response_id": r["response_id"], "item_id": r["item_id"],
		"reason": "flush", "ack_seq": 0, "position_ms": 0, "played_ms": 0})
	h.ack()
	h.end()
}

func TestGapsMuteAndNewEpoch(t *testing.T) {
	h := openCall(t, fake{}, "")
	h.start()
	for epoch, kind := range []string{"input_audio.gap", "input_audio_buffer.clear", "input_audio_mute.commit"} {
		h.begin(uint16(epoch))
		h.send(websocket.BinaryMessage, uplink(uint16(epoch), 0, 0, 500))
		h.command(kind, nil)
		h.ack()
		h.send(websocket.BinaryMessage, uplink(uint16(epoch), 1, 320, 500))
		h.command("input_audio_buffer.commit", nil)
		h.ack()
	}
	h.command("input_audio_unmute.commit", nil)
	h.ack()
	h.begin(3)
	h.send(websocket.BinaryMessage, uplink(2, 0, 0, 800))
	h.command("input_audio_buffer.commit", nil)
	h.ack()
	h.end()
}

func TestImmediatePlaybackStopAtAudioEnd(t *testing.T) {
	requests := make(chan model.Request, 2)
	h := openCall(t, fake{generate: func(ctx context.Context, r model.Request, p model.Publish) (model.Result, error) {
		requests <- r
		return model.Result{Text: "test", Answer: "ok", Audio: make([]byte, 128)}, nil
	}}, "response.output_audio.done")
	h.start()
	r := h.turn(0)
	<-requests
	h.audio(r, 0, 128)
	h.next("response.output_audio.done")
	h.command("playback.stopped", fields{"epoch": r["epoch"], "response_id": r["response_id"], "item_id": r["item_id"],
		"ack_seq": 0, "position_ms": 2, "played_ms": 2, "reason": "done"})
	close(h.release)
	// The ACK can interleave with the two remaining server events.
	seen := map[any]bool{}
	for i := 0; i < 3; i++ {
		var ev fields
		if err := json.Unmarshal(h.read().data, &ev); err != nil {
			t.Fatal(err)
		}
		h.serial++
		if ev["server_event_seq"] != nil {
			h.seq++
		}
		seen[ev["type"]] = true
	}
	if !seen["metrics.turn"] || !seen["response.done"] || !seen["control.ack"] {
		t.Fatal(seen)
	}
	h.turn(1)
	if req := <-requests; len(req.History) != 2 || req.History[1].Content != "ok" {
		t.Fatalf("history after immediate stop: %d entries", len(req.History))
	}
}
