package session

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"vfs.local/server/app/model"
)

type policyTurn struct {
	ctx           context.Context
	stop          context.CancelFunc
	speech        *speech
	input         IntentInput
	restrictions  IntentRestrictions
	parse, answer policyGrant
	phase         policyPhase
	ready         *policyResult
}

type policyPhase uint8

const (
	policyParse policyPhase = iota
	policyAnswer
	policySynthesis
)

type policyResult struct {
	turn      *policyTurn
	phase     policyPhase
	intent    IntentCandidate
	candidate AnswerCandidate
	result    model.Result
	err       error
}

func (s *session) sealPolicy(x *speech, seg *segment, transcript model.Transcript) error {
	return s.finalizePolicy(x, seg, transcript, false)
}

// jointReply is set only by the checked, revision-bound streaming admission.
func (s *session) finalizePolicy(x *speech, seg *segment, transcript model.Transcript, jointReply bool) error {
	if x != s.speech || s.capture == nil || x.epoch != s.capture.epoch {
		return nil
	}
	t0 := time.Now()
	x.revision++
	msg := x.keys()
	msg["text"] = transcript.Text
	if err := s.emit(inputCompleted, msg); err != nil {
		if err == invalid("control_too_large") {
			return s.rejectSpeech("control_too_large")
		}
		return err
	}
	if err := s.commit(x, seg); err != nil {
		return err
	}
	s.stopPolicyTurn()
	if err := s.yieldPlayback(s.reply); err != nil {
		return err
	}
	x.cancelFollow()
	s.speech = nil
	p := s.intent
	parse := s.policyGrant(IntentParseAction, p.options.ParseDestination)
	answer := s.policyGrant(ModelAnswerAction, p.options.AnswerDestination)
	key := s.policyKey(x)
	key.RequestID = "parse-" + randomID(8)
	key.ScopeVersion = max(parse.scope.Version, answer.scope.Version)
	timeout := p.options.TurnTimeout
	if timeout <= 0 {
		timeout = 35 * time.Second
	}
	key.Deadline = t0.Add(timeout)
	in := IntentInput{Key: key, Text: transcript.Text, Policy: s.policy, ListenCondition: p.listen,
		Waiting: p.waiting, Attribution: s.attribution(key), ParsePermitted: parse.allowed() && parse.scope.Version == key.ScopeVersion}
	limits := s.policyRestrictions(in)
	if err := s.applyRestrictions(x, in.Text, limits, answer); err != nil {
		return err
	}
	s.observe(Event{Kind: "FinalEvent", TurnID: x.id, SegmentID: x.segmentID, InputEpoch: x.epoch, Revision: x.revision, Text: transcript.Text, Final: true})
	if !in.Attribution.Speaker || limits.Control != "" || limits.SuppressReply {
		return nil
	}
	if !in.ParsePermitted || p.options.Intent == nil || p.listen == ListenUntilResumed {
		s.retainListen(in.Text)
		return nil
	}
	ctx, stop := context.WithDeadline(s.ctx, key.Deadline)
	work := &policyTurn{ctx: ctx, stop: stop, speech: x, input: in, restrictions: limits, parse: parse, answer: answer}
	p.active = work
	if jointReply {
		s.requestPolicyAnswer(work, IntentCandidate{IntentID: "chat-" + x.id, Input: in.Text, Speech: IntentAnswer, AddressedToAssistant: in.Attribution.AddressedToAssistant})
		return nil
	}
	s.runPolicy(work, policyParse, func(ctx context.Context, out *policyResult) {
		if parse.allowed() {
			out.intent, out.err = p.options.Intent.Parse(ctx, in, limits)
		}
	})
	return nil
}

func (s *session) stopPolicyTurn() {
	if s.intent != nil && s.intent.active != nil {
		s.intent.active.stop()
		s.intent.active = nil
	}
}

func (s *session) retainListen(text string) {
	p := s.intent
	m := &p.material
	if !m.grant.allowed() || !time.Now().Before(m.expires) {
		*m = listenMaterial{}
		return
	}
	// Keep complete turns within a conservative byte budget for this projection.
	if s.policy == "listen_only" && len(m.text)+len(text)+1 <= 2048 {
		m.text += text + "\n"
	}
}

func (s *session) runPolicy(work *policyTurn, phase policyPhase, run func(context.Context, *policyResult)) bool {
	select {
	case s.slots <- struct{}{}:
	default:
		s.stopPolicyTurn()
		return false
	}
	work.phase = phase
	go func() {
		out := &policyResult{turn: work, phase: phase}
		if work.ctx.Err() == nil {
			run(work.ctx, out)
		}
		<-s.slots
		select {
		case <-s.ctx.Done():
		case s.updates <- update{policy: out}:
		}
	}()
	return true
}

func (s *session) applyPolicy(out *policyResult) error {
	if s.intent.active != out.turn || out.turn.phase != out.phase {
		return nil
	}
	out.turn.ready = out
	return s.advancePolicy()
}

func (s *session) advancePolicy() error {
	if s.intent == nil || s.intent.active == nil {
		return nil
	}
	p := s.intent
	work := p.active
	k := work.input.Key
	if work.ctx.Err() != nil || s.closed || s.muted || s.capture == nil || k.InputEpoch != s.capture.epoch ||
		k.PolicyVersion != p.version || !work.parse.allowed() || work.phase != policyParse && !work.answer.allowed() {
		s.stopPolicyTurn()
		return nil
	}
	// A new onset freezes admission. A confirmed backchannel can release it.
	out := work.ready
	if out == nil || s.speech != nil || len(s.capture.buf) != 0 {
		return nil
	}
	work.ready = nil
	if out.err != nil {
		s.stopPolicyTurn()
		return nil
	}
	switch out.phase {
	case policyParse:
		s.requestPolicyAnswer(work, out.intent)
	case policyAnswer:
		s.preparePolicyAudio(work, out.candidate)
	case policySynthesis:
		return s.playPolicyAnswer(work, out.result)
	}
	return nil
}

func (s *session) requestPolicyAnswer(work *policyTurn, candidate IntentCandidate) {
	p := s.intent
	k := work.input.Key
	allowedSpeech := candidate.Speech == IntentAnswer && s.policy == "normal" ||
		s.policy == "listen_only" && ((p.listen == ListenForInvitation || p.listen == ListenForOpinion) && candidate.Speech == IntentInvite ||
			p.listen == ListenUntilFinished && candidate.Speech == IntentFinished && !p.finishedUsed)
	if !allowedSpeech || !candidate.AddressedToAssistant || candidate.IntentID == "" || strings.TrimSpace(candidate.Input) == "" ||
		p.options.Answer == nil || !work.answer.allowed() || work.answer.scope.Version != k.ScopeVersion {
		if candidate.Speech == "" {
			s.retainListen(work.input.Text)
		}
		s.stopPolicyTurn()
		return
	}
	if _, ok := s.provider.(speaker); !ok {
		s.stopPolicyTurn()
		return
	}
	req := AnswerRequest{Key: k, DecisionID: "d-" + randomID(8), IntentID: candidate.IntentID,
		Purpose: work.answer.scope.Purpose, Input: candidate.Input, Restrictions: work.restrictions}
	req.Key.RequestID = "answer-" + randomID(8)
	if candidate.Speech == IntentFinished {
		m := p.material
		if m.text == "" || !time.Now().Before(m.expires) || !m.grant.allowed() ||
			m.grant.scope.Version != k.ScopeVersion || m.grant.scope.Require(ListenSummaryAction) != nil {
			s.stopPolicyTurn()
			return
		}
		req.ListenContext = m.text
	}
	if s.policy == "normal" {
		p.waiting = false
	}
	// One request consumes the invitation. There is no replay path after
	// cancellation, synthesis failure or a later mode change.
	admitted := s.runPolicy(work, policyAnswer, func(ctx context.Context, out *policyResult) {
		if !work.answer.allowed() {
			return
		}
		out.candidate, out.err = p.options.Answer.Answer(ctx, req)
		if out.candidate.Key != req.Key || out.candidate.DecisionID != req.DecisionID {
			out.candidate = AnswerCandidate{}
		}
	})
	if admitted && candidate.Speech == IntentFinished {
		p.finishedUsed = true
	}
}

func (s *session) preparePolicyAudio(work *policyTurn, answer AnswerCandidate) {
	encoded, _ := json.Marshal(answer.Text)
	if strings.TrimSpace(answer.Text) == "" || len(encoded) > 2048 {
		s.stopPolicyTurn()
		return
	}
	synth := s.provider.(speaker)
	s.runPolicy(work, policySynthesis, func(ctx context.Context, out *policyResult) {
		if !work.answer.allowed() {
			return
		}
		out.result, out.err = synth.Speak(ctx, model.Request{ID: answer.Key.RequestID}, model.Transcript{}, answer.Text, func(string, fields) error { return nil })
		out.result.Answer = answer.Text
	})
}

func (s *session) playPolicyAnswer(work *policyTurn, result model.Result) error {
	if len(result.Audio) == 0 || len(result.Audio)%2 != 0 {
		s.stopPolicyTurn()
		return nil
	}
	ctx, r, err := s.startReply(work.speech, nil)
	if err != nil {
		return err
	}
	r.grant = &work.answer
	r.spoken = result.Answer
	if !r.grant.allowed() || work.ctx.Err() != nil {
		s.stopPolicyTurn()
		return s.cancel()
	}
	if err := s.emit("response.output_audio_transcript.delta", r.with(fields{"delta": result.Answer})); err != nil {
		return err
	}
	if work.ctx.Err() != nil {
		s.stopPolicyTurn()
		return s.cancel()
	}
	start := time.Now()
	pcm := result.Audio[:min(len(result.Audio), downlinkBytes)]
	err = s.apply(update{owner: r, audioSamples: int64(len(result.Audio) / 2), audio: frame(r.epoch, 0, pcm, nowMS())})
	s.stopPolicyTurn()
	if err != nil || s.reply != r {
		return err
	}
	go s.streamFrom(ctx, r, result, len(pcm), start)
	return nil
}
