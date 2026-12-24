package session

import "vfs.local/server/app/model"

func (s *session) policyFloor(text string, voiced uint32, final bool) error {
	r := s.reply
	clean := normalized(text)
	if (r != nil || s.intent.active != nil) && !isFiller(clean) && s.takesFloor(r, text, clean, voiced, final) {
		s.stopPolicyTurn()
		return s.yieldPlayback(r)
	}
	return nil
}

func (s *session) recognizedPolicy(x *speech, job *recognition, text string) error {
	seg := job.final
	clean := normalized(text)
	r := s.reply
	ack := acknowledgement.MatchString(clean)
	echo := r != nil && clean == normalized(r.spoken)
	if !isFiller(clean) && !ack && !echo {
		if err := s.policyFloor(text, seg.voiced, true); err != nil {
			return err
		}
		x.prefix += text
		if len(x.prefix) > 3600 {
			return s.rejectSpeech("control_too_large")
		}
	}
	if next := x.queued; next != nil {
		x.queued = nil
		return s.decode(x, next)
	}
	if len(s.capture.buf) > 0 {
		return nil
	}
	if x.prefix == "" {
		return s.finishPolicyBackchannel(ack && !echo)
	}
	if r != nil && s.reply == r {
		s.stopPolicyTurn()
		return s.discardSpeech()
	}
	if question := s.continuationQuestion(x.prefix); directControl(commandText(x.prefix)) == "" && question != "" {
		return s.holdDraft(x, x.prefix, question, seg)
	}
	job.result.Text = x.prefix
	return s.seal(x, seg, job.result)
}

func (s *session) finishPolicyCaption(x *speech, text, clean, status string, seg *segment) error {
	var voiced uint32
	for _, part := range x.live.pieces {
		voiced += part.seg.voiced
	}
	r := x.overlap
	if isFiller(clean) || (r != nil || s.intent.active != nil) && !s.takesFloor(r, text, clean, voiced, true) {
		ack := status != "conflict" && acknowledgement.MatchString(clean)
		return s.finishPolicyBackchannel(ack)
	}
	if err := s.policyFloor(text, voiced, true); err != nil {
		return err
	}
	if s.jointVoice() {
		return s.routeVoice(x, seg, text, status)
	}
	if question := s.continuationQuestion(text); status == "conflict" {
		x.live.repeat = true
		if x.live.disputedControl || directControl(commandText(text)) != "" {
			return s.snapshot(x, text)
		}
		return s.holdDraft(x, text, "刚才的关键信息没听清，可以再说一遍吗？", seg)
	} else if directControl(commandText(text)) == "" && question != "" {
		return s.holdDraft(x, text, question, seg)
	}
	x.live.stop()
	return s.seal(x, seg, model.Transcript{Text: text, Metrics: x.live.metrics})
}

func (s *session) finishPolicyBackchannel(confirmed bool) error {
	if !confirmed {
		s.stopPolicyTurn()
	}
	if err := s.discardSpeech(); err != nil {
		return err
	}
	return s.advancePolicy()
}
