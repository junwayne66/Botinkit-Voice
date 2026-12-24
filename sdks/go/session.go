package vfs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Command changes the current call. Cancel the context to hang up.
type Command int

const (
	Mute Command = iota + 1
	Unmute
	Interrupt
)

// Output accepts mono 24 kHz PCM16LE. Both methods must return promptly.
// Stop discards queued audio. Neither a write nor a file is an audibility receipt.
type Output interface {
	WritePCM([]byte) error
	Stop()
}

// InputSnapshot replaces the caption for TurnID, including when Text is empty.
// SegmentID identifies the current segment. StableChars counts stable graphemes
// in a draft. Final marks a sealed caption.
type InputSnapshot struct {
	SessionID, ConversationID string
	TurnID, SegmentID         string
	InputEpoch                uint16
	Revision                  uint64
	Text                      string
	StableChars               int
	Final                     bool
}

// Call consumes a paced mono 16 kHz PCM16LE reader. It closes mic on return.
// Physical capture permission, echo cancellation and hardware routing belong to the host.
func Call(ctx context.Context, c Config, mic io.ReadCloser, out Output, commands <-chan Command) error {
	if mic == nil || out == nil {
		return errors.New("missing audio adapter")
	}
	return run(ctx, c.dial, mic, nil, out, commands, c.OnInputSnapshot)
}

type call struct {
	*wire
	out                 Output
	file                bool
	started, muted      bool
	commitID            string
	turnSeen, commitAck bool
	finished            bool
	gate                atomic.Uint32
	up                  uint16
	seq, ts             uint64
	track               *track
	issued              bool
	lastEpoch           uint16
	awaiting            int64
	missed              int
	onInputSnapshot     func(InputSnapshot)
	snapshotsRequested  bool
	snapshotVersions    map[string]snapshotVersion
}

type snapshotVersion struct {
	revision uint64
	final    bool
}

type dialFunc func(context.Context) (*websocket.Conn, error)

func run(ctx context.Context, dial dialFunc, mic io.ReadCloser, file []byte, out Output, commands <-chan Command, onInputSnapshot func(InputSnapshot)) error {
	if mic != nil {
		defer mic.Close()
	}
	w, err := newWire()
	if err != nil {
		return err
	}
	s := &call{wire: w, out: out, file: file != nil, onInputSnapshot: onInputSnapshot}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var frames <-chan sample
	if !s.file {
		// External recorders start before the TLS handshake. Drain them with
		// the gate closed (odd generation) until the capture epoch is announced.
		s.gate.Store(1)
		frames = s.capture(ctx, mic, nil)
	}
	conn, err := dial(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	w.conn = conn
	incoming := make(chan message, 5)
	go read(ctx, conn, incoming)
	beat := time.NewTicker(5 * time.Second)
	defer beat.Stop()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	hangup := false
	defer func() {
		if !s.finished {
			out.Stop()
		}
		if s.started && (s.finished || hangup) {
			s.send("conversation.end", fields{"reason": "hangup"})
		}
		conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(100*time.Millisecond))
	}()
	for {
		select {
		case <-ctx.Done():
			hangup = ctx.Err() == context.Canceled
			return ctx.Err()
		case <-deadline.C:
			if !s.started {
				return ErrTimeout
			}
		case <-beat.C:
			if s.started {
				if s.awaiting != 0 {
					s.missed++
				}
				if s.missed >= 2 {
					return ErrTimeout
				}
				s.awaiting = s.ms()
				if err := s.send("session.heartbeat", fields{"t": s.awaiting, "last_server_event_seq": s.received}); err != nil {
					return err
				}
			}
		case cmd, ok := <-commands:
			if !ok {
				commands = nil
				continue
			}
			if err := s.command(cmd); err != nil {
				return err
			}
		case part, ok := <-frames:
			if !ok {
				frames = nil
				if !s.file {
					if err := ctx.Err(); err != nil {
						hangup = err == context.Canceled
						return err
					}
					hangup = true
					return io.EOF
				}
				continue
			}
			if err := s.upload(part); err != nil {
				return err
			}
		case m, ok := <-incoming:
			if !ok {
				return ErrDisconnected
			}
			if m.err != nil {
				return m.err
			}
			if m.frame != nil {
				if err := s.audio(*m.frame); err != nil {
					return err
				}
				continue
			}
			if err := s.control(m.event); err != nil {
				return err
			}
			if s.finished {
				return nil
			}
			if s.file && s.started && frames == nil && s.commitID == "" {
				frames = s.capture(ctx, mic, file)
			}
		}
	}
}

func (s *call) command(cmd Command) error {
	switch cmd {
	case Mute, Unmute:
		if s.muted == (cmd == Mute) {
			return nil
		}
		s.muted = cmd == Mute
		if !s.started {
			return nil
		}
		if s.muted {
			s.gate.Add(1)
			clear(s.snapshotVersions)
			return s.send("input_audio_mute.commit", nil)
		}
		if s.up == 65535 {
			return ErrProtocol
		}
		s.up++
		s.seq, s.ts = 0, 0
		if err := s.send("input_audio_unmute.commit", nil); err != nil {
			return err
		}
		return s.beginInput()
	case Interrupt:
		t := s.track
		if t != nil {
			s.out.Stop()
			s.track = nil
			if t.generated {
				return nil
			}
			return s.send("response.cancel", fields{"response_id": t.id, "epoch": t.epoch, "reason": "button"})
		}
	}
	return nil
}

func (s *call) beginInput() error {
	if !s.file {
		// The peer may observe the announcement before the write returns.
		// Open capture first; the call loop uploads only after the send succeeds.
		s.gate.Add(1)
	}
	return s.send("input_audio.started", fields{"epoch": s.up, "first_ts": 0})
}

func (s *call) control(e event) error {
	if s.session == "" {
		if e.Type != "session.created" || e.Session == "" || !e.Cap.usable() {
			return ErrProtocol
		}
		s.session = e.Session
		start := fields{"trigger": "call"}
		s.snapshotsRequested = s.onInputSnapshot != nil && e.Cap.Supports.InputSnapshots
		if s.snapshotsRequested {
			start["input_snapshots_v1"] = true
		}
		return s.send("conversation.start", start)
	}
	if e.Session != "" && e.Session != s.session {
		return ErrProtocol
	}
	if e.Type == "response.done" {
		switch e.Status {
		case "completed", "failed", "cancelled", "truncated":
		default:
			return ErrProtocol
		}
	}
	if e.Seq > 0 {
		if e.Seq <= s.received {
			return s.send("control.ack", fields{"last_server_event_seq": s.received})
		}
		if e.Seq != s.received+1 {
			s.send("control.ack", fields{"last_server_event_seq": s.received, "gap": true})
			return ErrGap
		}
		s.received = e.Seq
	}
	if e.Conversation != "" && e.Conversation != s.conversation {
		return nil
	}
	switch e.Type {
	case "conversation.started":
		if e.Conversation != s.conversation {
			return ErrProtocol
		}
		if s.started {
			return nil
		}
		s.started = true
		if s.snapshotsRequested && e.InputSnapshots {
			s.snapshotVersions = make(map[string]snapshotVersion)
		}
		if s.muted {
			return s.send("input_audio_mute.commit", nil)
		}
		return s.beginInput()
	case inputDelta, inputFinal:
		s.inputSnapshot(e)
	case "session.heartbeat_ack":
		if e.T == s.awaiting {
			s.awaiting = 0
			s.missed = 0
		}
	case "turn.committed":
		if s.file && s.turnSeen {
			return errors.New("multiple turns in WAV; smoke requires one utterance")
		}
		s.turnSeen = true
	case "control.ack":
		if s.commitID != "" && e.AckEventID == s.commitID {
			if e.Result != "ok" {
				return ErrProtocol
			}
			s.commitAck = true
		}
	case "response.created":
		if !s.started || e.Epoch == nil || e.Response == "" || e.Item == "" {
			return ErrProtocol
		}
		if s.issued && *e.Epoch <= s.lastEpoch {
			return nil
		}
		if s.track != nil {
			s.out.Stop()
		}
		s.issued, s.lastEpoch = true, *e.Epoch
		s.track = &track{id: e.Response, item: e.Item, epoch: *e.Epoch}
	case "response.cancel", "output_audio_buffer.clear", "response.done":
		t := s.track
		if t == nil || e.Response != t.id || e.Epoch == nil || *e.Epoch != t.epoch || (e.Item != "" && e.Item != t.item) {
			return nil
		}
		if e.Type != "response.done" || e.Status != "completed" {
			s.out.Stop()
			s.track = nil
			break
		}
		if s.file && t.ts == 0 {
			return ErrCanceled
		}
		// Generation may finish before the host drains its output queue.
		// Retain the binding for a later clear, without accepting more PCM.
		t.generated = true
	case "error", "session.error", "response.failed":
		if e.Type == "error" && !s.file && s.started && e.Fatal != nil && !*e.Fatal {
			return nil
		}
		return errors.New("VFS rejected the call or a request")
	case "conversation.ended", "session.closed":
		return ErrDisconnected
	}
	// VAD can finish a reply before EOF. A new turn clears that reply
	// before its turn.committed event, so wait for the final commit ACK.
	if s.file && s.commitAck && s.issued {
		if s.track == nil {
			return ErrCanceled
		}
		s.finished = s.track.generated
	}
	return nil
}

func (s *call) inputSnapshot(e event) {
	if s.snapshotVersions == nil || s.muted || e.Session != s.session || e.Conversation != s.conversation {
		return
	}
	var p struct {
		TurnID      string  `json:"turn_id"`
		SegmentID   string  `json:"segment_id"`
		InputEpoch  *uint16 `json:"input_epoch"`
		Revision    uint64  `json:"revision"`
		Text        *string `json:"text"`
		StableChars *int    `json:"stable_chars"`
	}
	if json.Unmarshal(e.snapshot, &p) != nil || p.InputEpoch == nil || *p.InputEpoch != s.up ||
		p.TurnID == "" || p.SegmentID == "" || p.Revision == 0 || p.Text == nil {
		return
	}
	final := e.Type == inputFinal
	stable := 0
	if final {
		if e.Seq == 0 || *p.Text == "" {
			return
		}
	} else {
		if p.StableChars == nil || *p.StableChars < 0 {
			return
		}
		stable = *p.StableChars
	}
	// Revisions belong to the entire turn, including when its segment changes.
	previous := s.snapshotVersions[p.TurnID]
	if previous.final || p.Revision <= previous.revision {
		return
	}
	s.snapshotVersions[p.TurnID] = snapshotVersion{revision: p.Revision, final: final}
	s.onInputSnapshot(InputSnapshot{
		SessionID: e.Session, ConversationID: e.Conversation,
		TurnID: p.TurnID, SegmentID: p.SegmentID, InputEpoch: *p.InputEpoch,
		Revision: p.Revision, Text: *p.Text, StableChars: stable, Final: final,
	})
}

func (s *call) audio(f Frame) error {
	ok, err := s.track.accept(f)
	if !ok {
		return err
	}
	return s.out.WritePCM(f.PCM)
}

type sample struct {
	pcm        []byte
	generation uint32
	ms         int64
	last       bool
	err        error
}

func (s *call) capture(ctx context.Context, mic io.Reader, file []byte) <-chan sample {
	q := make(chan sample, 5)
	go func() {
		defer close(q)
		var pace *time.Ticker
		if s.file {
			pace = time.NewTicker(20 * time.Millisecond)
			defer pace.Stop()
		}
		for ctx.Err() == nil {
			part := sample{generation: s.gate.Load(), ms: s.ms()}
			if s.file {
				n := min(len(file), UplinkBytes)
				part.pcm, file = file[:n], file[n:]
				part.last = len(file) == 0
			} else {
				b := make([]byte, UplinkBytes)
				n, err := io.ReadFull(mic, b)
				if err == io.EOF {
					return
				}
				if err != nil {
					part.err = ErrGap
				}
				part.pcm = b[:n]
				part.ms = s.ms() - int64(n/32)
				if part.ms < 0 {
					part.ms = 0
				}
			}
			if part.err == nil && (part.generation&1 != 0 || part.generation != s.gate.Load()) {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case q <- part:
			}
			if part.last || part.err != nil {
				return
			}
			if s.file {
				select {
				case <-ctx.Done():
					return
				case <-pace.C:
				}
			}
		}
	}()
	return q
}

func (s *call) upload(p sample) error {
	if p.err != nil {
		return p.err
	}
	if s.muted || s.gate.Load() != p.generation {
		return nil
	}
	if s.ms()-p.ms > 100 {
		s.send("input_audio.gap", fields{"epoch": s.up, "first_ts": uint32(s.ts), "reason": "congestion", "unknown": true})
		return ErrGap
	}
	flags := byte(0)
	if s.seq == 0 {
		flags |= Start
	}
	if p.last {
		flags |= End
	}
	b, err := (Frame{Direction: Up, Flags: flags, Epoch: s.up, Seq: uint16(s.seq), TS: uint32(s.ts), CapMS: uint32(p.ms), PCM: p.pcm}).MarshalBinary()
	if err != nil {
		return err
	}
	if err = s.write(websocket.BinaryMessage, b); err != nil {
		return err
	}
	s.seq++
	s.ts += uint64(len(p.pcm) / 2)
	if p.last {
		if err := s.send("input_audio_buffer.commit", nil); err != nil {
			return err
		}
		s.commitID = s.eventID()
	}
	return nil
}
