package session

import (
	"bytes"
	"context"
	"maps"
	"strconv"
	"strings"
	"time"
	"unicode"

	"vfs.local/server/app/model"
	"vfs.local/server/app/voiceprint"
)

const (
	inputDelta     = "conversation.item.input_audio_transcription.delta"
	inputCompleted = "conversation.item.input_audio_transcription.completed"
)

// Only the session loop may revise a speech candidate. ASR workers receive
// immutable PCM and return via updates; discard/rotation invalidates the job.
type speech struct {
	personal              *voiceprint.PersonalGrant
	live                  *captionTurn
	discussion            []model.Message
	overlap               *reply
	follow                *followCandidate
	asked                 bool
	id, segmentID         string
	epoch                 uint16
	revision              int
	trigger               string
	prefix, draft         string
	nextPreview, previews int
	job                   *recognition
	queued                *segment
	ducked                *reply
}

type recognition struct {
	stop   context.CancelFunc
	final  *segment // nil for a speculative prefix
	result model.Transcript
	err    error
}

func (s *session) candidate() *speech {
	if s.speech == nil {
		s.speech = &speech{id: "t-" + randomID(8), segmentID: "seg-" + randomID(8), epoch: uint16(s.origin)}
	}
	return s.speech
}

func (x *speech) keys() fields {
	return fields{"turn_id": x.id, "revision": x.revision, "input_epoch": x.epoch, "segment_id": x.segmentID}
}

func (s *session) preview() error {
	if !s.snapshots && s.intent == nil || len(s.capture.buf) == 0 || s.capture.discardSegment {
		return nil
	}
	x := s.candidate()
	if s.live != nil {
		return s.captionFrame(x, nil)
	}
	if s.intent == nil && s.reply != nil && x.ducked == nil && s.capture.voiced >= 8*320 {
		x.ducked = s.reply
		if err := s.barge("duck", "vad"); err != nil {
			return err
		}
	}
	interval := s.split.RollingMS()
	if interval == 0 || s.capture.silent != 0 || x.job != nil {
		return nil
	}
	n := len(s.capture.buf)
	// Only compare windows anchored to the same utterance start. Once the
	// four-second window is full, wait for final ASR rather than guessing joins.
	if n > 4*32000 || n < x.nextPreview || n < interval*32 {
		return nil
	}
	x.nextPreview = n + interval*32
	x.previews++
	return s.decode(x, nil)
}

func (s *session) submit(seg *segment, trigger string) error {
	x := s.candidate()
	x.trigger = trigger
	if s.live != nil {
		return s.captionFrame(x, seg)
	}
	if s.intent == nil && !s.snapshots && (s.split == nil || s.reply == nil && x.job == nil && x.prefix == "") {
		s.speech = nil
		x.revision = 1
		return s.launch(x, seg, nil)
	}
	if x.job != nil && x.job.final != nil {
		// Another short pause arrived while final ASR was still running.
		// Keep a single bounded continuation, never overwrite earlier speech.
		if x.queued == nil {
			x.queued = seg
			return nil
		}
		if len(x.queued.pcm)+len(seg.pcm) > maxInputBytes {
			return s.rejectSpeech("utterance_too_long")
		}
		x.queued.pcm = append(x.queued.pcm, seg.pcm...)
		x.queued.last = seg.last
		x.queued.voiced += seg.voiced
		return nil
	}
	if x.job != nil {
		x.job.stop()
	}
	return s.decode(x, seg)
}

func (s *session) decode(x *speech, seg *segment) error {
	slots := s.asrSlots
	id := x.id + "-" + x.segmentID
	if seg == nil {
		slots = s.previewSlots
		id = x.segmentID + "-preview-" + strconv.Itoa(x.previews)
	}
	select {
	case slots <- struct{}{}:
	default:
		if seg == nil {
			return nil
		}
		return s.rejectSpeech("busy")
	}
	var pcm []byte
	if seg == nil {
		pcm = bytes.Clone(s.capture.buf)
	} else {
		pcm = seg.pcm
	}
	ctx, stop := context.WithTimeout(s.ctx, 35*time.Second)
	job := &recognition{stop: stop, final: seg}
	x.job = job
	go func() {
		defer stop()
		job.result, job.err = s.split.Transcribe(ctx, model.Request{PCM: pcm, ID: id})
		if job.err == nil {
			job.err = ctx.Err()
		}
		if ctx.Err() == context.Canceled {
			<-slots
			return
		}
		defer func() { <-slots }()
		select {
		case <-s.ctx.Done():
		case s.updates <- update{recognition: job}:
		}
	}()
	return nil
}

func (s *session) recognized(job *recognition) error {
	x := s.speech
	if x == nil || x.job != job {
		return nil
	}
	x.job = nil
	text := strings.TrimSpace(job.result.Text)
	if job.final == nil {
		if job.err == nil {
			if err := s.snapshot(x, x.prefix+text); err != nil {
				return err
			}
			if s.intent != nil {
				if err := s.policyFloor(text, s.capture.voiced, false); err != nil {
					return err
				}
			}
		}
		return s.preview()
	}
	if job.err != nil || text == "" {
		s.stopPolicyTurn()
		_, reason := model.Failure(job.err)
		var err error
		if reason == "empty_asr" || job.err == nil {
			err = s.discardSpeech()
		} else {
			err = s.rejectSpeech(reason)
		}
		// A later segment already finished while this ASR was in flight.
		// Start a fresh turn without carrying the rejected transcript forward.
		if err != nil || x.queued == nil {
			return err
		}
		return s.submit(x.queued, x.trigger)
	}
	if s.intent != nil {
		return s.recognizedPolicy(x, job, text)
	}
	clean := normalized(text)
	noise := isFiller(clean) || s.reply != nil && clean == normalized(s.reply.spoken) || x.ducked != nil && clean == normalized(x.ducked.spoken)
	wait := clean == "等一下" || clean == "稍等" || clean == "我还没说完"
	if noise || wait || isIncomplete(clean) || x.queued != nil || len(s.capture.buf) > 0 {
		if !noise && !wait {
			x.prefix += text
			if len(x.prefix) > 4096 {
				return s.rejectSpeech("control_too_large")
			}
		}
		if err := s.resume(); err != nil {
			return err
		}
		if !wait && x.prefix == "" && x.queued == nil && len(s.capture.buf) == 0 {
			return s.discardSpeech()
		}
		if x.draft != "" {
			if err := s.snapshot(x, x.prefix); err != nil {
				return err
			}
		}
		x.segmentID = "seg-" + randomID(8)
		x.nextPreview = 0
		if seg := x.queued; seg != nil {
			x.queued = nil
			return s.decode(x, seg)
		}
		return nil
	}
	job.result.Text = x.prefix + text
	return s.seal(x, job.final, job.result)
}

func (s *session) snapshot(x *speech, text string) error {
	if text == x.draft {
		return nil
	}
	if s.intent != nil && !s.snapshots {
		x.draft = text
		return nil
	}
	x.revision++
	msg := x.keys()
	msg["text"], msg["stable_chars"] = text, stablePrefix(x.draft, text)
	if err := s.emit(inputDelta, msg); err != nil {
		if err == invalid("control_too_large") {
			x.revision--
			return nil
		}
		return err
	}
	x.draft = text
	return nil
}

// A stable count is safe only where one rune maps to one grapheme. Without
// a segmentation library, complex scripts and emoji remain entirely interim.
func stablePrefix(previous, current string) int {
	for _, s := range []string{previous, current} {
		for _, r := range s {
			if !(r >= 32 && r <= 126 || unicode.Is(unicode.Han, r) || strings.ContainsRune("。！？，、；：", r)) {
				return 0
			}
		}
	}
	left, right := []rune(previous), []rune(current)
	n := 0
	for n < len(left) && n < len(right)-4 && left[n] == right[n] {
		n++
	}
	return n
}

func (s *session) discardSpeech() error {
	x := s.speech
	if x == nil {
		return nil
	}
	if s.capture != nil && s.capture.paragraph != nil {
		// A discarded tail must not absorb the next independent question.
		if s.closingBlock() && !s.capture.paragraph.ended {
			s.capture.paragraph.incomplete = true
		} else {
			s.capture.paragraph = nil
		}
	}
	x.cancelFollow()
	if x.live != nil {
		x.live.stop()
	}
	if x.job != nil {
		x.job.stop()
	}
	if err := s.resume(); err != nil {
		return err
	}
	s.speech = nil
	if x.draft != "" && (x.live == nil || !x.live.privateDraft) {
		return s.snapshot(x, "")
	}
	return nil
}

func (s *session) rejectSpeech(reason string) error {
	s.stopPolicyTurn()
	if s.desk != nil {
		s.desk.cancelGreeting()
	}
	// A failed in-flight Zip stream must not restart on every later frame
	// with the same audio. Drain only this segment up to its VAD boundary.
	if !s.closingBlock() && s.live != nil && s.capture != nil && len(s.capture.buf) > 0 {
		s.capture.discardSegment = true
	}
	x := s.speech
	if err := s.discardSpeech(); err != nil {
		return err
	}
	m := failure("asr", reason)
	maps.Copy(m, x.keys())
	return s.emit("error", m)
}

func (s *session) barge(action, reason string) error {
	if !s.snapshots || s.reply == nil {
		return nil
	}
	m := s.reply.with(fields{"action": action, "reason": reason})
	if action == "stop" {
		m["confirm_server_ms"] = nowMS()
	}
	return s.emit("barge_in.decision", m)
}

func (s *session) resume() error {
	if s.speech.ducked == nil || s.speech.ducked != s.reply {
		return nil
	}
	s.speech.ducked = nil
	return s.barge("resume", "unconfirmed")
}

func normalized(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsPunct(r) {
			return -1
		}
		return unicode.ToLower(r)
	}, text)
}

func isFiller(text string) bool {
	switch text {
	case "", "咳嗽", "咳嗽声", "咳咳", "咳", "咳嗽音", "背景音", "音乐", "噪音", "噪声", "旁人声", "旁人说话", "回声", "cough", "noise", "silence":
		return true
	}
	return strings.Trim(text, "嗯唔呃啊哦噢哼唉哎") == ""
}

func isIncomplete(text string) bool {
	for _, suffix := range []string{"不是", "改成", "我想", "等我说完", "也就是", "我还要"} {
		if strings.HasSuffix(text, suffix) {
			return true
		}
	}
	return false
}

// This is a deliberately narrow turn-taking rule, not speaker recognition.
// A generic transcript or sustained energy alone cannot cancel the track.
func interruptionIntent(text, raw string) bool {
	// Keep the correction marker distinct from an ordinary negation.
	parts := strings.Split(strings.ReplaceAll(raw, ",", "，"), "，")
	for i := 1; i < len(parts); i++ {
		if strings.TrimSpace(parts[i-1]) == "不" && !isFiller(normalized(parts[i])) {
			return true
		}
	}
	for _, prefix := range []string{"停", "别说", "等等", "等会", "打住", "不对", "改成", "换成", "纠正", "我要", "我想", "请", "帮我", "告诉我", "再说", "重说", "重新", "先别", "先说", "我问", "我说", "暂停", "stop", "wait", "please"} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	for _, question := range []string{"什么", "多少", "怎么", "怎样", "哪里", "哪一个", "几点", "为什么", "能不能", "可以吗", "是不是", "对吗"} {
		if strings.Contains(text, question) {
			return true
		}
	}
	return strings.HasPrefix(text, "不改") || strings.HasPrefix(text, "不是") || strings.HasSuffix(text, "吗")
}

func (s *session) seal(x *speech, seg *segment, input model.Transcript) error {
	if s.intent != nil {
		return s.sealPolicy(x, seg, input)
	}
	clean := normalized(input.Text)
	policy := s.policy
	stopOnly := false
	if s.snapshots {
		switch clean {
		case "只听", "只听不说", "只听不插话", "先听我说", "先听我讲完", "请只听不插话", "不要插话":
			policy = "listen_only"
		case "可以说了", "现在可以回答了", "可以回答了", "解除只听", "恢复回答":
			policy = "normal"
		case "停止", "停", "停下", "别说了", "别说话", "打住":
			stopOnly = true
		}
	}
	if s.live != nil {
		if p, stop := policyCommand(clean); p != "" || stop {
			if p != "" {
				policy = p
			}
			stopOnly = stop
		}
	}
	if s.reply != nil || x.ducked != nil {
		if seg.voiced < 8*320 || !stopOnly && policy == s.policy && !interruptionIntent(clean, input.Text) {
			return s.discardSpeech()
		}
	}
	x.revision++
	changed := policy != s.policy
	if s.snapshots {
		msg := x.keys()
		msg["text"] = input.Text
		if err := s.emit(inputCompleted, msg); err != nil {
			if err == invalid("control_too_large") {
				return s.rejectSpeech("control_too_large")
			}
			return err
		}
		if err := s.commit(x, seg); err != nil {
			return err
		}
		if err := s.barge("stop", "confirmed"); err != nil {
			return err
		}
	}
	s.speech = nil
	s.policy = policy
	if s.snapshots {
		s.observe(Event{Kind: "FinalEvent", TurnID: x.id, SegmentID: x.segmentID, InputEpoch: x.epoch, Revision: x.revision, Text: input.Text, Final: true})
	}
	if changed || stopOnly || s.policy == "listen_only" {
		if err := s.cancel(); err != nil {
			return err
		}
		if changed {
			return s.emit("conversation.response_policy", fields{"policy": s.policy, "turn_id": x.id, "revision": x.revision})
		}
		if !stopOnly {
			s.remember("user", input.Text)
		}
		return nil
	}
	return s.launch(x, seg, &input)
}

func (s *session) commit(x *speech, seg *segment) error {
	m := x.keys()
	m["last_speech_ts"], m["server_eot_ms"], m["trigger"] = seg.last, nowMS(), x.trigger
	if x.live != nil {
		maps.Copy(m, x.live.metrics)
	}
	return s.emit("turn.committed", m)
}

func (s *session) legacyFinal(r *reply, text string) error {
	if err := s.emit(inputCompleted, r.with(fields{"text": text})); err != nil {
		if err == invalid("control_too_large") {
			return s.fail(failure("asr", "control_too_large"))
		}
		return err
	}
	s.remember("user", text)
	r.userFinal = true
	s.observe(Event{Kind: "FinalEvent", TurnID: r.ids["turn_id"].(string), SegmentID: r.segmentID, InputEpoch: r.inputEpoch, Revision: r.ids["revision"].(int), Text: text, Final: true})
	return nil
}
