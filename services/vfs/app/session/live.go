package session

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"

	"vfs.local/server/app/intent"
	"vfs.local/server/app/model"
	"vfs.local/server/app/voiceprint"
)

// The session loop owns the turn, including all pieces across a semantic
// pause. A Zipformer final only closes its piece, never the user turn.
type captionTurn struct {
	ctx             context.Context
	stop            context.CancelFunc
	pieces          []*captionPiece
	checking        *checkJob
	routing         *voiceJob
	wait            *speakerWait
	align           *alignmentJob
	aligned         []sourceSpan
	bytes           int
	metrics         fields
	repeat          bool
	disputedControl bool
	incompleteZip   bool
	privateDraft    bool
}
type captionPiece struct {
	personal         *voiceprint.PersonalGrant
	frames           chan []byte
	scope, spanCount int
	spans            []sourceSpan
	first            uint32
	tag              string
	maySpeakName     bool
	probed           bool
	stoppedPlayback  bool
	cancel           context.CancelFunc
	flush            *time.Timer
	sent             int
	seg              *segment
	end              time.Time
	text             string
	final            bool
}
type checkJob struct {
	stop              context.CancelFunc
	started, deadline time.Time
	revision          int
}
type captionResult struct {
	turn     *captionTurn
	align    *alignmentJob
	spans    []sourceSpan
	piece    *captionPiece
	check    *checkJob
	decision *voiceResult
	probeFor string
	text     string
	final    bool
	err      error
}

func (s *session) captionFrame(x *speech, end *segment) error {
	if x.live == nil {
		if s.desk != nil {
			s.desk.cancelName()
		}
		ctx, stop := context.WithCancel(s.ctx)
		x.live = &captionTurn{ctx: ctx, stop: stop}
	}
	t := x.live
	pcm := s.capture.buf
	if end != nil {
		pcm = end.pcm
	}
	var p *captionPiece
	if len(t.pieces) > 0 {
		p = t.pieces[len(t.pieces)-1]
	}
	if p == nil || p.seg != nil {
		x.cancelFollow()
		t.wait = nil
		t.aligned = nil
		if t.align != nil {
			t.align.stop()
			t.align = nil
		}
		if t.repeat {
			// A clarification replaces a disputed utterance; appending the disputed
			// audio to every retry would reproduce the conflict indefinitely.
			t.pieces = nil
			t.bytes = 0
			t.repeat = false
			t.disputedControl = false
			t.privateDraft = false
			x.prefix = ""
			if err := s.snapshot(x, ""); err != nil {
				return err
			}
		}
		if t.routing != nil {
			t.routing.stop()
			t.routing = nil
		}
		if t.checking != nil {
			t.checking.stop()
			t.checking = nil
		}
		if r := s.reply; r != nil && r.follow {
			if err := s.cancel(); err != nil {
				return err
			}
		}
		x.overlap = s.reply
		ctx, cancel := context.WithTimeout(t.ctx, 65*time.Second)
		queueFrames := 80
		if s.deviceVAD {
			// The Mac relay cannot read until the WebSocket upgrade completes.
			// The opening tick already includes the lead and first voiced frame.
			queueFrames = 1 + leadBytes/uplinkBytes + int(model.StreamHandshakeTimeout/(20*time.Millisecond))
			if s.capture.paragraph != nil {
				// The previous block was being checked while these frames arrived.
				queueFrames += len(pcm) / uplinkBytes
			}
		}
		p = &captionPiece{frames: make(chan []byte, queueFrames), cancel: cancel}
		t.pieces = append(t.pieces, p)
		go s.zip(ctx, t, p)
	}
	if t.bytes+len(pcm) > maxInputBytes {
		return s.rejectSpeech("utterance_too_long")
	}
	// Immutable slices of accepted PCM only. Never wait for the network here.
	for p.sent < len(pcm) {
		frame := pcm[p.sent:min(p.sent+uplinkBytes, len(pcm))]
		if len(frame) < uplinkBytes {
			if end == nil {
				break
			}
			tail := make([]byte, uplinkBytes)
			copy(tail, frame)
			frame = tail
		}
		select {
		case p.frames <- frame:
			p.sent += uplinkBytes
		default:
			return s.rejectSpeech("busy")
		}
	}
	if end != nil {
		t.bytes += len(pcm)
		p.seg = end
		p.end = time.Now()
		p.flush = time.AfterFunc(2*time.Second, p.cancel)
		close(p.frames)
		return s.requestSpeaker(x, p)
	}
	// The first streaming block may contain only the first syllable.
	// Wait for another 20 ms frame and at least 760 ms of voiced samples
	// before using the one read-only audio check for this interruption.
	if !p.probed && s.desk != nil && x.overlap == s.reply && x.overlap.audible() &&
		s.capture.voiced >= 38*320 && intent.RedirectOnset(p.text) {
		s.checkRedirect(t, p)
	}
	return nil
}

func (s *session) zip(ctx context.Context, t *captionTurn, p *captionPiece) {
	defer p.cancel()
	partial := func(text string) {
		select {
		case s.updates <- update{caption: &captionResult{turn: t, piece: p, text: text}}:
		case <-ctx.Done():
		}
	}
	text, err := s.live.Stream(ctx, p.frames, partial)
	select {
	case s.updates <- update{caption: &captionResult{turn: t, piece: p, text: text, final: true, err: err}}:
	case <-t.ctx.Done():
	}
}

func (s *session) captionResult(u *captionResult) error {
	x := s.speech
	if x == nil || x.live != u.turn || s.closed || s.muted || s.capture == nil || x.epoch != s.capture.epoch {
		return nil
	}
	if u.align != nil {
		return s.finishAlignment(x, u)
	}
	if u.decision != nil {
		return s.voiceDecision(x, u.decision)
	}
	if u.check != nil {
		return s.checked(x, u)
	}
	t, p := u.turn, u.piece
	if p.final {
		return nil
	}
	if u.probeFor != "" {
		r := x.overlap
		if p.seg != nil || r != s.reply || !r.audible() || s.policy != "normal" || s.desk.strict {
			return nil
		}
		onset := p.text == u.probeFor && intent.RedirectOnset(p.text) && intent.ConfirmsOnset(p.text, u.text)
		confirmed := p.text == u.probeFor && intent.ConfirmsRedirect(p.text, u.text) ||
			strings.HasPrefix(p.text, u.probeFor) && intent.CorrectedSpeechChange(p.text, u.text, true)
		if (onset || confirmed && s.takesFloor(r, p.text, normalized(p.text), s.capture.voiced, false)) &&
			s.takesFloor(r, u.text, normalized(u.text), s.capture.voiced, false) {
			p.stoppedPlayback = true
			return s.yieldPlayback(r)
		}
		return nil
	}
	if u.final && p.flush != nil {
		p.flush.Stop()
	}
	if u.err != nil {
		_, code := model.Failure(u.err)
		canRecover := code == "unavailable" || errors.Is(u.err, context.Canceled) && p.text != ""
		switch {
		case code == "empty_asr":
			u.text = ""
		case canRecover && u.final && t.ctx.Err() == nil && s.desk != nil && p.seg != nil &&
			p != t.pieces[len(t.pieces)-1] && s.live != nil && s.live.CorrectURL != "":
			// A previous piece lost its dial or flush after speech resumed.
			// Keep its PCM and the new stream. Only a checked full-turn
			// transcript may reach the isolated public-question path.
			t.incompleteZip = true
			u.text = p.text
		default:
			return s.rejectSpeech(code)
		}
	}
	// A click cannot take the floor. A longer untranscribed onset must
	// be checked independently before releasing a pending answer.
	if u.final && u.text == "" && x.draft == "" && len(t.pieces) == 1 &&
		p.seg != nil && s.intent != nil && s.intent.active != nil {
		if p.seg.voiced < minFloorSamples {
			return s.finishPolicyBackchannel(true)
		}
		if s.live.CorrectURL == "" || t.bytes > 30*32000 {
			return s.rejectSpeech("empty_asr")
		}
		p.final = true
		t.metrics = fields{}
		return s.checkCaption(x)
	}
	p.text, p.final = u.text, u.final
	last := t.pieces[len(t.pieces)-1]
	var draft strings.Builder
	ready := true
	for _, part := range t.pieces {
		draft.WriteString(part.text)
		ready = ready && part.final
	}
	text := draft.String()
	if len(text) > 3600 {
		return s.rejectSpeech("control_too_large")
	}
	cut := false
	if p == last && p.text != "" && x.overlap != nil && x.overlap == s.reply && x.overlap.audible() {
		voiced := s.capture.voiced
		if p.seg != nil {
			voiced = p.seg.voiced
		}
		clean := normalized(p.text)
		canCut := s.desk == nil || s.desk.canInterrupt(p.text, s.policy == "listen_only")
		cut = canCut && !isFiller(clean) && s.takesFloor(x.overlap, p.text, clean, voiced, false)
		if !canCut && !u.final && !p.probed && intent.PendingRedirect(p.text) {
			s.checkRedirect(t, p)
		}
		// One weak hypothesis while the Mac is rendering can come from
		// playback. Keep it for correction, even if the next piece opens
		// after playback has finished and replaces x.overlap.
		if s.desk != nil && len(t.pieces) == 1 && x.draft == "" && x.revision == 0 && !cut && !knownTag(p.tag) {
			t.privateDraft = true
		}
	}
	if t.privateDraft && (cut || knownTag(t.pieces[0].tag) || x.draft != "" && normalized(text) != normalized(x.draft)) {
		t.privateDraft = false
		x.draft = "" // No part of the private text was ever stable on screen.
	}
	if t.privateDraft {
		x.draft = text
	} else if err := s.snapshot(x, text); err != nil {
		return err
	}
	if cut {
		p.stoppedPlayback = true
		if err := s.yieldPlayback(x.overlap); err != nil {
			return err
		}
	}
	if s.intent != nil && s.intent.active != nil && p == last {
		voiced := s.capture.voiced
		if p.seg != nil {
			voiced = p.seg.voiced
		}
		if err := s.policyFloor(p.text, voiced, false); err != nil {
			return err
		}
	}
	if !ready || last.seg == nil || len(s.capture.buf) > 0 && !s.closingBlock() {
		return nil
	}
	if text == "" || text != x.draft {
		s.stopPolicyTurn()
		if err := s.discardSpeech(); err != nil {
			return err
		}
		if d := s.desk; d != nil && d.greeting != nil {
			if len(t.pieces) == 1 && x.revision == 0 && text == "" && last.seg.voiced < 8*320 {
				return s.playGreeting()
			}
			d.cancelGreeting()
		}
		return nil
	}
	t.metrics = fields{"zip_final_ms": time.Since(last.end).Milliseconds(), "correction_ms": int64(0)}
	if s.live.CorrectURL == "" {
		return s.finishCaption(x, text, "off")
	}
	if t.bytes > 30*32000 {
		return s.finishCaption(x, text, "too_long")
	}
	return s.checkCaption(x)
}

// A short, uncertain redirect may stay misspelled for the entire stream.
// Check the existing PCM once, in parallel. The result can only stop the
// matching playback, never publish text or replace the full-turn check.
func (s *session) checkRedirect(t *captionTurn, p *captionPiece) {
	if p.seg != nil || !s.deviceVAD || s.policy != "normal" || s.desk.strict || len(t.pieces) != 1 ||
		len(s.capture.buf) > leadBytes+2*16000*2 || s.live.CorrectURL == "" {
		return
	}
	select {
	case s.previewSlots <- struct{}{}:
	default:
		return
	}
	p.probed = true
	// feed appends after this prefix, and take detaches the slice.
	pcm, draft := s.capture.buf, p.text
	ctx, stop := context.WithTimeout(t.ctx, 450*time.Millisecond)
	go func() {
		defer func() { <-s.previewSlots }()
		defer stop()
		checked, err := s.live.Correct(ctx, pcm)
		if err == nil {
			select {
			case s.updates <- update{caption: &captionResult{turn: t, piece: p, probeFor: draft, text: checked}}:
			case <-ctx.Done():
			}
		}
	}()
}

func (s *session) checkCaption(x *speech) error {
	t := x.live
	select {
	case s.asrSlots <- struct{}{}:
	default:
		if x.draft == "" {
			return s.rejectSpeech("busy")
		}
		return s.finishCaption(x, x.draft, "busy")
	}
	budget := s.live.CorrectTimeout
	if budget <= 0 {
		budget = time.Second
	}
	begin := time.Now()
	deadline := begin.Add(budget)
	ctx, stop := context.WithDeadline(t.ctx, deadline)
	job := &checkJob{stop, begin, deadline, x.revision}
	t.checking = job
	// The next piece may already be recording by the time the HTTP body is read.
	// Only pass immutable, finished segments into the background worker.
	pieces := t.pieces
	size := t.bytes
	go func() {
		defer func() { <-s.asrSlots }()
		defer stop()
		pcm := make([]byte, 0, size)
		for _, p := range pieces {
			pcm = append(pcm, onsetCopy(p.seg.pcm)...)
		}
		corrected, err := s.live.Correct(ctx, pcm)
		select {
		case s.updates <- update{caption: &captionResult{turn: t, check: job, text: corrected, err: err}}:
		case <-t.ctx.Done():
		}
	}()
	return nil
}

func (s *session) checked(x *speech, u *captionResult) error {
	job := u.check
	t := x.live
	if t.checking != job || job.revision != x.revision || len(s.capture.buf) > 0 && !s.closingBlock() {
		return nil
	}
	t.checking = nil
	t.metrics["correction_ms"] = time.Since(job.started).Milliseconds()
	zip := x.draft
	_, code := model.Failure(u.err)
	if zip == "" {
		// This second pass may clear the hold, never supply a new command.
		if !time.Now().Before(job.deadline) || errors.Is(u.err, context.DeadlineExceeded) {
			return s.rejectSpeech("timeout")
		}
		if u.err != nil && code != "empty_asr" {
			return s.rejectSpeech(code)
		}
		clean := normalized(u.text)
		if isFiller(clean) || acknowledgement.MatchString(clean) {
			return s.finishPolicyBackchannel(true)
		}
		// No replay of this audio. The next utterance gets a fresh turn.
		return s.rejectSpeech("unconfirmed_asr")
	}
	disputedControl := s.policyControlConflict(zip, u.text)
	switch {
	case !time.Now().Before(job.deadline) || errors.Is(u.err, context.DeadlineExceeded):
		return s.finishCaption(x, zip, "timeout")
	case code == "empty_asr" || u.err == nil && normalized(u.text) == "":
		return s.finishCaption(x, zip, "empty")
	case u.err != nil || len(u.text) > 3600:
		return s.finishCaption(x, zip, "error")
	case disputedControl || intentConflict(zip, u.text) && !((s.jointVoice() || s.desk != nil) && storyClassifierOnly(zip, u.text)):
		if !disputedControl && s.desk != nil && s.policy == "normal" && !s.desk.strict &&
			!t.incompleteZip && len(t.pieces) == 1 && x.overlap != nil &&
			(x.overlap == s.reply && x.overlap.audible() || s.reply == nil && t.pieces[0].stoppedPlayback) &&
			intent.CorrectedSpeechChange(zip, u.text, false) {
			t.metrics["asr_speech_only"] = true
			return s.finishCaption(x, u.text, "accepted")
		}
		if !disputedControl && !t.incompleteZip && s.readOnlyCorrection(zip, u.text) {
			t.metrics["asr_read_only"] = true
			return s.finishCaption(x, u.text, "accepted")
		}
		t.disputedControl = disputedControl
		return s.finishCaption(x, zip, "conflict")
	}
	return s.finishCaption(x, u.text, "accepted")
}

var criticalWords = regexp.MustCompile("[零〇一二两三四五六七八九十百千万亿0-9]+|取消|撤销|不要|别|不|没有|没|改成|换成|停止|只听")

func intentConflict(first, second string) bool {
	a, b := normalized(first), normalized(second)
	if a == b {
		return false
	}
	pa, sa := policyCommand(a)
	pb, sb := policyCommand(b)
	return pa != pb || sa != sb || strings.Join(criticalWords.FindAllString(a, -1), "/") != strings.Join(criticalWords.FindAllString(b, -1), "/")
}

func (s *session) policyControlConflict(first, second string) bool {
	if s.intent == nil {
		return false
	}
	a, b := commandText(first), commandText(second)
	release := s.intent.resumeText
	return directControl(a) != directControl(b) || release != "" && (a == release) != (b == release)
}

func (s *session) finishCaption(x *speech, text, status string) error {
	t := x.live
	if t.incompleteZip && status != "accepted" {
		return s.rejectSpeech("unconfirmed_asr")
	}
	t.metrics["asr_correction"] = status
	last := t.pieces[len(t.pieces)-1]
	seg := last.seg
	clean := normalized(text)
	if s.intent != nil {
		return s.finishPolicyCaption(x, text, clean, status, seg)
	}
	if s.desk != nil {
		return s.awaitSpeaker(x, text, status)
	}
	if isFiller(clean) {
		return s.discardSpeech()
	}
	if r := x.overlap; r != nil {
		// The last VAD piece can be only an assent after meaningful speech.
		var voiced uint32
		for _, part := range t.pieces {
			voiced += part.seg.voiced
		}
		if !s.takesFloor(r, text, clean, voiced, true) {
			return s.discardSpeech()
		}
		if err := s.yieldPlayback(r); err != nil {
			return err
		}
	}
	if s.reply != nil {
		return s.discardSpeech()
	}
	if clean == "等一下" || clean == "稍等" || clean == "我还没说完" {
		return s.snapshot(x, text)
	}
	question := s.continuationQuestion(text)
	if status == "conflict" {
		t.repeat = true
		question = "刚才的关键信息没听清，可以再说一遍吗？"
	}
	if question != "" {
		return s.holdDraft(x, text, question, seg)
	}
	t.stop()
	return s.seal(x, seg, model.Transcript{Text: text, Metrics: t.metrics})
}
