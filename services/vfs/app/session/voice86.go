package session

import (
	"context"
	"regexp"
	"strings"
	"time"

	"vfs.local/server/app/intent"
	"vfs.local/server/app/model"
)

// Only the classifier in a direct spoken request can vary between
// “讲一个故事” and “讲个故事”. The stream must independently support the
// request; a bare genre or reported speech cannot supply its subject.
// No change of quantity, negation, operation or policy can pass this way.
var storyRequest = regexp.MustCompile(`^(?:请|请你|你|请给我|给我|再|帮我|麻烦你)?讲(一个|个)?([\p{Han}]{0,18}故事)$`)

func storyClassifierOnly(stream, checked string) bool {
	if strings.ContainsAny(stream+checked, "“”‘’「」『』\"《》") {
		return false
	}
	a, b := normalized(stream), normalized(checked)
	// Keep every critical term outside the matched classifier, even in a title.
	for _, text := range []string{a, b} {
		match := storyRequest.FindStringSubmatch(text)
		if match == nil || criticalWords.MatchString(match[2]) {
			return false
		}
	}
	return true
}

type voiceJob struct {
	stop  context.CancelFunc
	in    IntentInput
	seg   *segment
	grant policyGrant
}
type voiceResult struct {
	job      *voiceJob
	decision intent.VoiceDecision
	err      error
}

func (s *session) jointVoice() bool {
	return s.intent != nil && s.intent.options.Joint != nil
}

func (s *session) voiceNote(x *speech, reason string) {
	s.observe(Event{Kind: "VoiceDecision", Reason: reason, TurnID: x.id, InputEpoch: x.epoch, Revision: x.revision})
}

// Called only after all streaming pieces and a bounded whole-turn check.
// barge-in has its own streaming evidence and never waits on this worker.
func (s *session) routeVoice(x *speech, seg *segment, text, status string) error {
	p, t := s.intent, x.live
	// Disputed speech stays replaceable. This profile cannot solicit a
	// follow-up without an approved, complete REPLY decision.
	if status == "conflict" {
		t.repeat = true
		s.voiceNote(x, "asr_conflict")
		return s.snapshot(x, text)
	}
	if acknowledgement.MatchString(normalized(text)) {
		s.voiceNote(x, "ack")
		return s.finishPolicyBackchannel(true)
	}
	if err := s.snapshot(x, text); err != nil {
		return err
	}
	// An oversized escaped snapshot is suppressed without advancing draft.
	if x.draft != text {
		return s.rejectSpeech("control_too_large")
	}
	k := s.policyKey(x)
	k.Revision++ // prospective final; only published after the gate admits it
	grant := s.policyGrant(IntentParseAction, p.options.ParseDestination)
	k.RequestID = "parse-" + randomID(8)
	k.ScopeVersion = grant.scope.Version
	timeout := p.options.TurnTimeout
	if timeout <= 0 {
		timeout = 35 * time.Second
	}
	k.Deadline = time.Now().Add(timeout)
	in := IntentInput{Key: k, Text: text, Policy: s.policy, ListenCondition: p.listen, Waiting: p.waiting, Attribution: s.attribution(k), ParsePermitted: grant.allowed()}
	if !in.Attribution.Speaker || !in.Attribution.AddressedToAssistant {
		s.voiceNote(x, "unaddressed")
		return s.discardSpeech()
	}
	limits := s.policyRestrictions(in)
	if limits.Control != "" || limits.SuppressReply {
		t.stop()
		return s.sealPolicy(x, seg, model.Transcript{Text: text, Metrics: t.metrics})
	}
	if s.continuationQuestion(text) != "" {
		s.voiceNote(x, "wait_local")
		return nil
	}
	if !in.ParsePermitted || p.options.Intent == nil {
		s.voiceNote(x, "denied")
		return s.discardSpeech()
	}
	if s.policy != "normal" {
		// Only rule-based invitations are recognized by the listen-only port.
		t.stop()
		return s.sealPolicy(x, seg, model.Transcript{Text: text, Metrics: t.metrics})
	}
	select {
	case s.slots <- struct{}{}:
	default:
		s.voiceNote(x, "busy")
		return s.discardSpeech()
	}
	ctx, stop := context.WithDeadline(t.ctx, k.Deadline)
	job := &voiceJob{stop: stop, in: in, seg: seg, grant: grant}
	t.routing = job
	parse := p.options.Joint
	go func() {
		defer stop()
		result := &voiceResult{job: job}
		if ctx.Err() == nil && grant.allowed() {
			result.decision, result.err = parse(ctx, in)
		}
		<-s.slots
		select {
		case s.updates <- update{caption: &captionResult{turn: t, decision: result}}:
		case <-t.ctx.Done():
		}
	}()
	return nil
}

func (s *session) voiceDecision(x *speech, result *voiceResult) error {
	t, job := x.live, result.job
	if t.routing != job {
		return nil
	}
	t.routing = nil
	k := job.in.Key
	if k.Revision != x.revision+1 || len(s.capture.buf) != 0 || k.InputEpoch != s.capture.epoch ||
		k.PolicyVersion != s.intent.version || s.policy != job.in.Policy {
		s.voiceNote(x, "stale")
		return nil
	}
	grant := s.policyGrant(IntentParseAction, s.intent.options.ParseDestination)
	if !job.grant.allowed() || !grant.allowed() || grant.scope.Version != k.ScopeVersion ||
		s.attribution(k) != job.in.Attribution {
		s.voiceNote(x, "revoked")
		return s.discardSpeech()
	}
	if !time.Now().Before(k.Deadline) || result.err != nil || result.decision == "" {
		s.voiceNote(x, "parse_failed")
		return s.discardSpeech()
	}
	s.voiceNote(x, string(result.decision))
	switch result.decision {
	case intent.VoiceWait:
		return nil
	case intent.VoiceTalk:
		t.stop()
		return s.finalizePolicy(x, job.seg, model.Transcript{Text: job.in.Text, Metrics: t.metrics}, true)
	default:
		return s.discardSpeech()
	}
}
