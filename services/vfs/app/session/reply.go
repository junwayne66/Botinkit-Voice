package session

import (
	"context"
	"maps"
	"math"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/harness/tasks"
	"vfs.local/server/app/model"
	"vfs.local/server/app/voiceprint"
)

type playback struct {
	text, answer string
	samples      int64
}

type reply struct {
	personal                      *voiceprint.PersonalGrant
	scope                         *model.Scope
	firstEnd                      int64
	firstPart                     string
	started, follow               bool
	invited                       bool
	discussionScope               int
	audioSamples                  int64
	ids                           fields
	epoch                         uint16
	stop                          context.CancelFunc
	lastAck                       int64
	terminal                      bool
	userFinal                     bool
	pending                       *playback
	inputEpoch                    uint16
	segmentID                     string
	spoken                        string
	sentSamples, position, played int64
	qualityInfo                   playbackQuality
	dmaProgress                   chan int64
	grant                         *policyGrant
}

// Only the session loop may
// advance the active reply, serialize an event, or commit playback.
type update struct {
	memoryCheck  chan bool
	noteResult   chan bool
	lookup       *lookup
	result       *readResult
	draft        *tasks.Draft
	boundary     int64
	caption      *captionResult
	speaker      *speakerWait
	question     *followCandidate
	prepared     *model.Result
	policy       *policyResult
	audioSamples int64
	owner        *reply
	kind         string
	fields       fields
	audio        []byte
	pending      *playback
	recognition  *recognition
}

func (s *session) prepare() {
	if err := s.provider.BeforeCall(s.ctx); err != nil {
		stage, code := model.Failure(err)
		select {
		case s.updates <- update{kind: "error", fields: failure(stage, code)}:
		case <-s.ctx.Done():
		}
	}
}

func failure(stage, code string) fields {
	return fields{"code": "stage_failed", "stage": stage, "failure": code, "message": "request failed", "retryable": false, "fatal": false}
}

func (s *session) startReply(x *speech, extra fields) (context.Context, *reply, error) {
	if s.epoch == math.MaxUint16 {
		return nil, nil, invalid("rotate_session")
	}
	s.epoch++
	tag := randomID(8)
	ctx, cancel := context.WithCancel(s.ctx)
	r := &reply{
		epoch: s.epoch, lastAck: -1, stop: cancel,
		dmaProgress: make(chan int64, 1),
		ids:         fields{"turn_id": x.id, "revision": x.revision, "response_id": "r-" + tag, "item_id": "i-" + tag, "epoch": s.epoch},
		inputEpoch:  x.epoch, segmentID: x.segmentID, personal: x.personal,
	}
	maps.Copy(r.ids, extra)
	s.reply = r
	if err := s.emit("response.created", maps.Clone(r.ids)); err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, r, nil
}

func (s *session) launch(x *speech, seg *segment, transcript *model.Transcript) error {
	if err := s.cancel(); err != nil {
		return err
	}
	if !s.snapshots {
		if err := s.commit(x, seg); err != nil {
			return err
		}
	}
	ctx, r, err := s.startReply(x, nil)
	if err != nil {
		return err
	}
	id := x.id
	// The current transcript is sent separately, even if playback later fails.
	history := append([]model.Message(nil), s.history...)
	if x.discussion != nil {
		history = x.discussion
		r.invited = true
	} else if transcript != nil {
		if s.snapshots {
			s.remember("user", transcript.Text)
			if transcript.Text != "" && s.desk != nil {
				s.history[len(s.history)-1].TurnID = x.id
			}
			r.userFinal = true
		} else if err := s.legacyFinal(r, transcript.Text); err != nil || s.reply != r {
			return err
		}
	}
	// Allow a replacement while a cancelled request drains, without letting
	// rapid commits accumulate arbitrarily many in-flight model calls.
	select {
	case s.slots <- struct{}{}:
		req := model.Request{PCM: seg.pcm, History: history, ID: id, Board: s.board && !r.invited, Voice: s.voice}
		r.scope = s.scopeFor(r, transcript)
		go s.generate(ctx, r, req, transcript)
		return nil
	default:
		return s.fail(failure("model", "busy"))
	}
}

func (s *session) retirePlayback() *reply {
	old := s.reply
	if old.sentSamples > 0 && (old.grant == nil || old.grant.allowed()) {
		s.retired = old
	}
	old.stop()
	s.reply = nil
	return old
}

func (s *session) cancel() error {
	if s.reply == nil {
		return nil
	}
	old := s.retirePlayback()
	if err := s.emit("output_audio_buffer.clear", maps.Clone(old.ids)); err != nil {
		return err
	}
	if !old.terminal {
		return s.emit("response.done", old.with(fields{"status": "cancelled"}))
	}
	return nil
}

func (r *reply) with(m fields) fields {
	out := make(fields, len(m)+len(r.ids))
	maps.Copy(out, m)
	maps.Copy(out, r.ids)
	return out
}

func (s *session) fail(report fields) error {
	r := s.retirePlayback()
	if err := s.emit("error", r.with(report)); err != nil {
		return err
	}
	if err := s.emit("output_audio_buffer.clear", maps.Clone(r.ids)); err != nil {
		return err
	}
	return s.emit("response.done", r.with(fields{"status": "failed"}))
}

func (s *session) apply(u update) error {
	if u.speaker != nil {
		return s.finishSpeaker(u.speaker)
	}
	if u.policy != nil {
		return s.applyPolicy(u.policy)
	}
	if u.caption != nil {
		return s.captionResult(u.caption)
	}
	if u.question != nil {
		if d := s.desk; d != nil && d.naming != nil && d.naming.prompt == u.question {
			return s.playName(d.naming, u)
		}
		if d := s.desk; d != nil && d.greeting == u.question {
			if u.fields != nil {
				d.cancelGreeting()
				return nil
			}
			d.greeting.ready = u.prepared
			return s.playGreeting()
		}
		if x := s.speech; x != nil && x.follow == u.question {
			if q := x.follow; q.grant != nil && !q.grant.allowed() {
				x.cancelFollow()
				return nil
			}
			if u.fields != nil {
				x.cancelFollow()
				return s.emit("error", u.fields)
			}
			x.follow.ready = u.prepared
		}
		return nil
	}
	if u.recognition != nil {
		return s.recognized(u.recognition)
	}
	if u.owner == nil {
		// A late preflight failure must never flush a newer turn in the H5.
		if s.epoch == 0 {
			return s.emit(u.kind, u.fields)
		}
		return nil
	}
	if u.result != nil {
		return s.finishRead(u)
	}
	if s.reply != u.owner {
		return nil
	}
	if u.owner.grant != nil && !u.owner.grant.allowed() {
		return s.cancel()
	}
	if u.memoryCheck != nil {
		u.memoryCheck <- s.mayWrite(u.owner) && u.owner.scope.AutoMemory
		return nil
	}
	if u.draft != nil {
		return s.handleDraft(u.owner, *u.draft, u.noteResult)
	}
	if u.lookup != nil {
		return s.startRead(u)
	}
	if u.kind == "quiet" {
		s.observe(Event{Kind: "DesktopAside", Epoch: u.owner.epoch})
		if u.owner.userFinal && len(s.history) > 0 && s.history[len(s.history)-1].Role == "user" {
			s.history = s.history[:len(s.history)-1]
		}
		return s.cancel()
	}
	if u.audio != nil {
		if err := s.write(websocket.BinaryMessage, u.audio); err != nil {
			return err
		}
		s.reply.audioSamples = u.audioSamples
		s.reply.sentSamples += int64(len(u.audio)-headerLen) / 2
		return nil
	}
	if u.kind == inputCompleted {
		text, _ := u.fields["text"].(string)
		return s.legacyFinal(s.reply, text)
	}
	if u.kind == "response.output_audio_transcript.delta" {
		text, _ := u.fields["delta"].(string)
		if u.boundary > 0 {
			s.reply.firstEnd = u.boundary
			s.reply.firstPart = text
		}
		s.reply.spoken += text
	}
	if u.kind == "error" {
		return s.fail(u.fields)
	}
	if u.pending != nil {
		// A short tail can be acknowledged as soon as audio.done is sent.
		// Publish metrics in the same loop turn before accepting that report.
		s.reply.pending = u.pending
		if err := s.emit("response.output_audio.done", u.owner.with(fields{"status": "completed"})); err != nil {
			return err
		}
	}
	if u.kind == "response.done" {
		s.reply.terminal = true
	}
	err := s.emit(u.kind, u.owner.with(u.fields))
	if err == invalid("control_too_large") {
		return s.fail(failure("llm", "control_too_large"))
	}
	return err
}

func (s *session) sender(r *reply) func(context.Context, update) error {
	return func(ctx context.Context, u update) error {
		u.owner = r
		select {
		case <-ctx.Done():
			return ctx.Err()
		case s.updates <- u:
			return nil
		}
	}
}

func (s *session) generate(ctx context.Context, r *reply, req model.Request, transcript *model.Transcript) {
	defer func() { <-s.slots }()
	if r.scope != nil {
		s.converse(ctx, r, req, *transcript)
		return
	}
	send := s.sender(r)
	gen, done := context.WithTimeout(ctx, 35*time.Second)
	emit := func(kind string, m fields) error {
		if kind == "response.board.display" && !req.Board {
			return nil
		}
		return send(gen, update{kind: kind, fields: maps.Clone(m)})
	}
	var result model.Result
	var err error
	if transcript != nil {
		result, err = s.split.Respond(gen, req, *transcript, emit)
	} else {
		result, err = s.provider.Generate(gen, req, emit)
	}
	if err == nil {
		err = gen.Err()
	}
	done()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		stage, code := model.Failure(err)
		send(ctx, update{kind: "error", fields: failure(stage, code)})
		return
	}
	if len(result.Audio) == 0 || len(result.Audio)%2 != 0 {
		send(ctx, update{kind: "error", fields: failure("tts", "invalid_audio")})
		return
	}

	s.stream(ctx, r, result)
}
func (s *session) stream(ctx context.Context, r *reply, result model.Result) {
	s.streamFrom(ctx, r, result, 0, time.Now())
}

func (s *session) streamFrom(ctx context.Context, r *reply, result model.Result, offset int, start time.Time) {
	send := s.sender(r)
	if !s.streamRange(ctx, r, result, offset, len(result.Audio), start) {
		return
	}
	if send(ctx, update{kind: "metrics.turn", fields: result.Metrics,
		pending: &playback{result.Text, result.Answer, int64(len(result.Audio) / 2)}}) != nil {
		return
	}
	send(ctx, update{kind: "response.done", fields: fields{"status": "completed"}})
}

const desktopAudioLead = 80 * time.Millisecond

func (s *session) audioSchedule(seq int) time.Duration {
	due := time.Duration(seq) * 20 * time.Millisecond
	if !s.workspace {
		return due
	}
	// Keep Mac's first six packets on time. Then build 80 ms of lead
	// over 20 packets, without a burst or changing the PCM sample clock.
	return due - min(time.Duration(max(seq-5, 0))*4*time.Millisecond, desktopAudioLead)
}

func (s *session) streamRange(ctx context.Context, r *reply, result model.Result, offset, until int, start time.Time) bool {
	send := s.sender(r)
	playedMS := int64(-1)
	var refill time.Duration
	var earliest time.Time
	for i := offset; i < until; i += downlinkBytes {
		seq := i / downlinkBytes
		elapsed := time.Duration(seq) * 20 * time.Millisecond
		// The early transmit target is headroom, not the PCM deadline.
		if time.Since(start) > elapsed+100*time.Millisecond {
			send(ctx, update{kind: "error", fields: failure("media", "timeout")})
			return false
		}
		delay := time.Until(start.Add(s.audioSchedule(seq)))
		if !earliest.IsZero() {
			delay = max(delay, time.Until(earliest))
		}
		if delay > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(delay):
			}
		}
		// Only the streaming worker waits. The session loop continues to
		// receive speech, validate progress and interrupt this response.
		select {
		case playedMS = <-r.dmaProgress:
		default:
		}
		const dmaLeadMS = 10 * 20 // Reserve two of the ESP32's 12 slots.
		if limit := elapsed.Milliseconds() + 20 - dmaLeadMS; playedMS >= 0 && playedMS < limit {
			timer := time.NewTimer(2 * time.Second)
			for playedMS < limit {
				select {
				case <-ctx.Done():
					timer.Stop()
					return false
				case <-timer.C:
					send(ctx, update{kind: "error", fields: failure("media", "playback_stalled")})
					return false
				case playedMS = <-r.dmaProgress:
				}
			}
			timer.Stop()
			// Rebuild only the lead lost waiting on this DMA consumer.
			// Account for at most its 120 ms pre-roll; never send a burst.
			now := time.Now()
			refill = min(120*time.Millisecond, refill+now.Sub(start.Add(elapsed)))
			start = now.Add(-elapsed)
		}
		if refill > 0 {
			step := min(8*time.Millisecond, refill)
			refill -= step
			start = start.Add(-step)
		}
		pcm := result.Audio[i:min(len(result.Audio), i+downlinkBytes)]
		if send(ctx, update{audioSamples: int64(len(result.Audio) / 2), audio: frame(r.epoch, seq, pcm, nowMS())}) != nil {
			return false
		}
		if s.workspace {
			// Catch up at most twice as fast as the 16 ms lead-in interval.
			earliest = time.Now().Add(8 * time.Millisecond)
		}
	}
	return true
}
