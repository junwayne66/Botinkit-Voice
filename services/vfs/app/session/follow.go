package session

import (
	"context"
	"strings"
	"time"

	"vfs.local/server/app/model"
)

type speaker interface {
	Speak(context.Context, model.Request, model.Transcript, string, model.Publish) (model.Result, error)
}
type followCandidate struct {
	question        string
	revision        int
	last, triggerMS uint32
	stop            context.CancelFunc
	ready           *model.Result
	grant           *policyGrant
}

func (s *session) continuationQuestion(text string) string {
	clean := normalized(text)
	destination := clean == "想去" || strings.HasSuffix(clean, "我想去") || strings.HasSuffix(clean, "我打算去") || strings.HasSuffix(clean, "我准备去") || strings.HasSuffix(clean, "我要去")
	incomplete := destination || isIncomplete(clean) ||
		strings.HasSuffix(clean, "我打算") || strings.HasSuffix(clean, "请帮我") || strings.HasSuffix(clean, "想把")
	if !incomplete {
		return ""
	}
	switch {
	case destination:
		return "你想去哪儿？需要我推荐吗？"
	case strings.HasSuffix(clean, "改成"):
		return "你想改成什么？"
	default:
		return "你刚才想说什么？可以接着说。"
	}
}

func (s *session) holdDraft(x *speech, text, question string, seg *segment) error {
	if len(text) > 4096 {
		return s.rejectSpeech("control_too_large")
	}
	x.prefix = text
	if err := s.snapshot(x, text); err != nil {
		return err
	}
	x.overlap = nil

	// After one prompt an unfinished reply remains editable. Only new speech
	// advances it; never convert silence into a final or loop the prompt.
	if !x.asked && x.draft == text && s.policy == "normal" && seg.voiced >= 2*320 {
		var allowed *policyGrant
		if p := s.intent; p != nil {
			key := s.policyKey(x)
			attribution := s.attribution(key)
			grant := s.policyGrant(ModelAnswerAction, p.options.AnswerDestination)
			if p.waiting || strings.HasSuffix(normalized(text), "等我说完") || !attribution.Speaker || !attribution.AddressedToAssistant || !grant.allowed() {
				return nil
			}
			allowed = &grant
		}
		x.follow = &followCandidate{question: question, revision: x.revision, last: seg.last, grant: allowed}
	}
	return nil
}

func (x *speech) cancelFollow() {
	if q := x.follow; q != nil && q.stop != nil {
		q.stop()
	}
	x.follow = nil
}

// Advance only on newly accepted PCM. Duplicate packets, heartbeat traffic,
// an ASR completion or elapsed wall time cannot add any silent samples.
func (s *session) advanceFollow(x *speech) error {
	q := x.follow

	if x.epoch != s.capture.epoch || x.revision != q.revision || x.prefix != x.draft || s.reply != nil || s.muted || s.closed || s.policy != "normal" || s.ctx.Err() != nil ||
		q.grant != nil && !q.grant.allowed() {
		x.cancelFollow()
		return nil
	}
	quiet := s.capture.ts - (q.last + 1)
	if quiet < 5000*16 {
		return nil
	}
	if !x.asked {
		x.asked = true
		q.triggerMS = quiet / 16
		speaker, ok := s.provider.(speaker)
		if !ok {
			x.cancelFollow()
			return s.emit("error", failure("tts", "unavailable"))
		}
		select {
		case s.slots <- struct{}{}:
		default:
			x.cancelFollow()
			return s.emit("error", failure("tts", "busy"))
		}
		ctx, cancel := context.WithTimeout(s.ctx, 35*time.Second)
		q.stop = cancel
		go s.prepareQuestion(ctx, speaker, q, x.id+"-follow", s.voice)
		return nil
	}
	if q.ready == nil {
		return nil
	}
	// Synthesis succeeded. A new silent packet must still win against speech
	// before the question gets an output epoch or becomes visible.
	x.cancelFollow()
	return s.playPrompt(x, q, *q.ready, fields{
		"purpose": "follow_up", "input_epoch": x.epoch, "last_speech_ts": q.last,
		"trigger_silence_ms": q.triggerMS, "observed_silence_ms": quiet / 16,
	})
}

func (s *session) playPrompt(x *speech, q *followCandidate, audio model.Result, meta fields) error {
	ctx, r, err := s.startReply(x, meta)
	if err != nil {
		return err
	}
	r.follow = meta["purpose"] == "follow_up"
	r.invited = meta["purpose"] == "profile_name"
	r.grant = q.grant
	r.spoken = q.question
	if err := s.emit("response.output_audio_transcript.delta", r.with(fields{"delta": q.question})); err != nil {
		return err
	}
	go s.stream(ctx, r, audio)
	return nil
}

func (s *session) prepareQuestion(ctx context.Context, speaker speaker, q *followCandidate, id, voice string) {
	defer func() { <-s.slots }()
	defer q.stop()
	// Do not give the external synthesizer the draft, history or a live
	// publisher. Even the transcript must await a fresh input frame.
	if q.grant != nil && !q.grant.allowed() {
		return
	}
	result, err := speaker.Speak(ctx, model.Request{ID: id, Voice: voice}, model.Transcript{}, q.question, func(string, fields) error { return nil })
	u := update{question: q, prepared: &result}
	if err != nil {
		_, code := model.Failure(err)
		u.fields = failure("tts", code)
	} else if len(result.Audio) == 0 || len(result.Audio)%2 != 0 {
		u.fields = failure("tts", "invalid_audio")
	}
	select {
	case <-ctx.Done():
	case s.updates <- u:
	}
}
