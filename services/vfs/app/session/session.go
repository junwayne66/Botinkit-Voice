// Package session runs one authenticated vfs.v1 call per WebSocket.
package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/access"
	"vfs.local/server/app/harness/tasks"
	"vfs.local/server/app/meeting"
	"vfs.local/server/app/model"
	"vfs.local/server/app/voiceprint"
)

type fields = map[string]any
type packet struct {
	kind int
	data []byte
}

// DefaultCallLimit applies to non-desktop sessions.
const DefaultCallLimit = time.Hour

var started = time.Now()

func nowMS() int64 { return time.Since(started).Milliseconds() }

func randomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Run owns the reader and data writer. The caller owns authentication, the
// call deadline and closing conn, which also releases an outstanding read.
func Run(ctx context.Context, conn *websocket.Conn, provider model.Provider) {
	RunWithObserver(ctx, conn, provider, nil)
}

func RunWithObserver(ctx context.Context, conn *websocket.Conn, provider model.Provider, observer Observer) {
	run(ctx, conn, provider, observer, nil, nil, nil, nil)
}

// RunWithPolicy enables the R3 final-turn gate on this connection.
func RunWithPolicy(ctx context.Context, conn *websocket.Conn, provider model.Provider, observer Observer, options PolicyOptions) {
	run(ctx, conn, provider, observer, &options, nil, nil, nil)
}

func RunDesktop(ctx context.Context, conn *websocket.Conn, provider model.Provider, observer Observer, profiles *voiceprint.Registry, records *meeting.Book, jobs *tasks.Queue) {
	run(ctx, conn, provider, observer, nil, profiles, records, jobs)
}

func run(ctx context.Context, conn *websocket.Conn, provider model.Provider, observer Observer, options *PolicyOptions, profiles *voiceprint.Registry, records *meeting.Book, jobs *tasks.Queue) {
	conn.SetReadLimit(4096)
	s := newSession(ctx, provider, nil)
	s.write = func(kind int, b []byte) error {
		limit := 250 * time.Millisecond
		if kind == websocket.BinaryMessage {
			limit = 100 * time.Millisecond
			if s.workspace {
				// A timed-out WebSocket write ends the entire call. Allow this
				// desktop packet to use the same lead as the playout scheduler.
				limit += desktopAudioLead
			}
		}
		if err := conn.SetWriteDeadline(time.Now().Add(limit)); err != nil {
			return err
		}
		return conn.WriteMessage(kind, b)
	}
	s.observer = observer
	s.profiles, s.records, s.jobs = profiles, records, jobs
	if options != nil {
		s.setPolicy(*options)
	}
	in := make(chan packet, 10)
	go func() {
		defer close(in)
		for {
			if err := conn.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
				return
			}
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			select {
			case in <- packet{kind, data}:
			case <-s.ctx.Done():
				return
			}
		}
	}()
	err := s.serve(in)
	code := websocket.CloseNormalClosure
	if _, ok := err.(invalid); ok {
		code = websocket.ClosePolicyViolation
	} else if !s.closed {
		return
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(250*time.Millisecond))
}

type session struct {
	ctx                  context.Context
	stop                 context.CancelFunc
	provider             model.Provider
	split                model.SplitProvider
	live                 *model.LiveASR
	write                func(int, []byte) error
	updates              chan update
	slots                chan struct{}
	observer             Observer
	observed             int
	connectionID, policy string

	sid, cid               string
	serial, seq            int
	closed, muted, board   bool
	snapshots              bool
	speech                 *speech
	asrSlots, previewSlots chan struct{}
	high                   int64
	recent                 map[string]fields
	ids                    []string

	origin       int64
	capture      *capture
	epoch        uint16
	reply        *reply
	retired      *reply
	history      []model.Message
	intent       *turnPolicy
	desk         *discussion
	profiles     *voiceprint.Registry
	records      *meeting.Book
	jobs         *tasks.Queue
	offer        *offer
	workspace    bool
	voices       []string
	voice        string
	deviceVAD    bool
	recovery     ResumeBinding
	resumeProof  [32]byte
	resumeCursor *reply
}

func (s *session) setPolicy(options PolicyOptions) {
	s.intent = &turnPolicy{options: options, version: 1}
	s.board = false
	if options.Recovery != nil {
		s.recovery = *options.Recovery
	}
}

func newSession(ctx context.Context, p model.Provider, write func(int, []byte) error) *session {
	ctx, cancel := context.WithCancel(ctx)
	s := &session{ctx: ctx, stop: cancel, provider: p, write: write,
		sid: "s-" + randomID(12), connectionID: "ws-" + randomID(8), policy: "normal", origin: -1, board: true, recent: make(map[string]fields),
		updates: make(chan update), slots: make(chan struct{}, 2),
		asrSlots: make(chan struct{}, 2), previewSlots: make(chan struct{}, 1)}
	s.split, _ = p.(model.SplitProvider)
	if desktop, ok := p.(interface{ DesktopVoices() []string }); ok {
		s.voices = desktop.DesktopVoices()
		if len(s.voices) > 0 {
			s.voice = s.voices[0]
		}
	}
	if provider, ok := p.(interface{ CaptionASR() model.LiveASR }); ok && s.split != nil {
		live := provider.CaptionASR()
		s.live = &live
	}
	if b, ok := p.(interface{ BoardEnabled() bool }); ok {
		s.board = b.BoardEnabled()
	}
	return s
}

func (s *session) hello() error {
	transcription := "final_only"
	policies := []string{"normal"}
	if s.split != nil {
		policies = append(policies, "listen_only")
		if s.live != nil {
			transcription = "streaming"
		} else if s.split.RollingMS() > 0 {
			transcription = "rolling"
		}
	}
	caps := fields{
		"input_audio":  fields{"codecs": []string{"pcm16"}, "sample_rates": []int{16000}, "chunk_period_ms": 20, "transcription": transcription},
		"output_audio": fields{"codecs": []string{"pcm16"}, "sample_rate": 24000, "chunk_period_ms": 20},
		"turn_modes":   []string{"FRONT"}, "interaction_modes": []string{"call"}, "response_policies": policies,
		"requires_continuous_uplink": false,
		"supports": fields{"board_markdown": s.board, "input_snapshots_v1": s.split != nil, "session_resume": s.recovery.enabled(), "playback_ack": true, "tools": false,
			"barge_in": true, "truncate": false, "text_input": false},
	}
	if s.profiles == nil {
		caps["max_session_s"] = int(DefaultCallLimit / time.Second)
	}
	if len(s.voices) > 0 {
		caps["supports"].(fields)["input_vad_v1"] = true
		if s.live != nil && s.intent == nil {
			caps["supports"].(fields)["speaker_segments_v1"] = true
			if s.jobs != nil {
				caps["supports"].(fields)["workspace_v1"] = true
				caps["supports"].(fields)["tools"] = true
			}
			caps["supports"].(fields)["speaker_timeline_v1"] = true
			caps["supports"].(fields)["local_name_v1"] = true
			if s.profiles != nil {
				caps["supports"].(fields)["voiceprints_v1"] = true
			}
			caps["supports"].(fields)["in_call_context_v1"] = true
			caps["supports"].(fields)["spoken_listen_v1"] = true
			caps["supports"].(fields)["discussion_control_v1"] = true
			if s.records != nil {
				caps["supports"].(fields)["discussion_history_v1"] = true
			}
			if _, ok := s.provider.(speaker); ok {
				caps["supports"].(fields)["greeting_v1"] = true
			}
		}
		caps["output_audio"].(fields)["voices"] = s.voices
	}
	m := fields{"capabilities": caps, "profile": fields{"id": "voice-call", "version": 1}, "resumed": s.recovery.Resume}
	if s.recovery.enabled() {
		token := randomID(24)
		s.resumeProof = sha256.Sum256([]byte(token))
		m["resume_token"], m["muted"] = token, s.muted
	}
	return s.emit("session.created", m)
}

// The loop owns all mutable call state. A numbered write finishes before a
// cancellation takes effect. Give queued controls priority over model output.
func (s *session) serve(in <-chan packet) (err error) {
	defer func() { s.finish(err) }()
	if err := s.handshake(in); err != nil {
		return err
	}
	var changes <-chan access.AccessChanged
	if s.intent != nil {
		changes = s.intent.options.AccessChanges
	}
	for !s.closed {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if !s.recovery.active() {
			return invalid("access_changed")
		}
		var p packet
		var ok bool
		select {
		case change, open := <-changes:
			if !open {
				changes = nil
			} else if err := s.accessChanged(change); err != nil {
				return err
			}
			continue
		default:
		}
		select {
		case p, ok = <-in:
		default:
			select {
			case <-s.ctx.Done():
				return s.ctx.Err()
			case p, ok = <-in:
			case change, open := <-changes:
				if !open {
					changes = nil
				} else if err := s.accessChanged(change); err != nil {
					return err
				}
				continue
			case u := <-s.updates:
				if !s.recovery.active() {
					return invalid("access_changed")
				}
				if err := s.apply(u); err != nil {
					return err
				}
				continue
			}
		}
		if !ok {
			return nil
		}
		if !s.recovery.active() {
			return invalid("access_changed")
		}
		if s.desk != nil && s.desk.record != nil {
			s.desk.lastSeen = time.Now()
		}
		if err := s.receive(p); err != nil {
			if code, ok := err.(invalid); ok {
				_ = s.emit("error", fields{"code": code, "message": "invalid event", "fatal": true, "retryable": false})
			}
			return err
		}
	}
	return nil
}

func (s *session) emit(kind string, m fields) error {
	if m == nil {
		m = fields{}
	}
	s.serial++
	m["type"] = kind
	m["session_id"] = s.sid
	m["event_id"] = "s-" + strconv.Itoa(s.serial)
	m["ts_ms"] = nowMS()
	if s.cid != "" {
		m["conversation_id"] = s.cid
	}
	switch kind {
	case "session.created", "session.snapshot", "session.ready", "control.ack", "session.heartbeat_ack", "metrics.turn", "response.output_audio_transcript.delta", inputDelta, "error":
	default:
		s.seq++
		m["server_event_seq"] = s.seq
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if len(b) > 4096 {
		// The oversized event was never visible to the peer.
		s.serial--
		if _, numbered := m["server_event_seq"]; numbered {
			s.seq--
		}
		return invalid("control_too_large")
	}
	return s.write(websocket.TextMessage, b)
}
