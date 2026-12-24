package session

import (
	"slices"
	"time"
	"vfs.local/server/app/model"
)

type playbackQuality struct {
	alignment, clock, method string
	errorMS                  *int64
}

func (s *session) remember(role, text string) {
	if text == "" {
		return
	}
	s.rememberAt(len(s.history), model.Message{Role: role, Content: text})
}

// A stop acknowledgement can arrive after the next user turn. Insert the
// verified prefix next to its source, never after new speech or a withdrawal.
func (s *session) rememberAt(pos int, m model.Message) {
	s.history = slices.Insert(s.history, pos, m)
	if len(s.history) > 12 {
		s.history = s.history[len(s.history)-12:]
	}
}

func (r *reply) quality(m fields) {
	q := &r.qualityInfo
	if clock, ok := m["clock_segment"].(string); ok {
		q.clock = clock
	}
	if method, ok := m["method"].(string); ok {
		q.method = method
	}
	if a, ok := m["alignment"].(string); ok {
		switch a {
		case "sentence", "word", "estimated":
			q.alignment = a
		default:
			q.alignment = "unknown"
		}
	}
	for _, key := range []string{"error_bound_ms", "error_ms"} {
		if bound := integer(m[key]); bound >= 0 {
			q.errorMS = &bound
			break
		}
	}
}

func (s *session) playbackProgress(m fields, final bool) error {
	r := s.reply
	if r == nil || !r.matches(m) {
		// A real local stop can arrive after the server cancelled this track.
		// Accept that evidence without ever reinstating the old reply.
		r = s.retired
		if r == nil || !final || !r.matches(m) {
			return nil
		}
	}
	if m["item_id"] != r.ids["item_id"] {
		return nil
	}
	if r.grant != nil && !r.grant.allowed() {
		if r == s.reply {
			return s.cancel()
		}
		s.retired = nil
		return nil
	}
	ack, pos, played := integer(m["ack_seq"]), integer(m["position_ms"]), integer(m["played_ms"])
	if ack < 0 || ack < r.lastAck {
		return nil
	}
	if ack == r.lastAck {
		if pos != r.position || played != r.played {
			return s.emit("error", r.with(fields{"code": "ack_conflict", "message": "conflicting playback evidence", "fatal": false, "retryable": false}))
		}
		return nil
	}
	limit := (r.sentSamples + 23) / 24
	if pos < 0 || played < r.played || pos > limit || played > limit {
		return nil
	}
	reason, _ := m["reason"].(string)
	if final && reason == "done" && (r.pending == nil || pos < r.pending.samples/24 || played < r.pending.samples/24) {
		return nil
	}
	r.lastAck, r.position, r.played = ack, pos, played
	r.quality(m)
	q := r.qualityInfo
	if !final && q.method == "dma_lower_bound" && r.dmaProgress != nil {
		// The session loop is the sole producer. Replace a pending observation
		// without blocking it or treating an estimate as verified history.
		select {
		case <-r.dmaProgress:
		default:
		}
		r.dmaProgress <- played
	}
	e := Event{Kind: "PlaybackPrefix", TurnID: r.ids["turn_id"].(string), Revision: r.ids["revision"].(int), SegmentID: r.segmentID, InputEpoch: r.inputEpoch,
		ResponseID: r.ids["response_id"].(string), ItemID: r.ids["item_id"].(string), Epoch: r.epoch,
		Final: final, AckSeq: ack, PositionMS: pos, PlayedMS: played, Reason: reason, Alignment: q.alignment, Method: q.method, ClockSegment: q.clock, ErrorBoundMS: q.errorMS}
	if e.Alignment == "" {
		e.Alignment = "unknown"
	}
	rendered := integer(m["rendered_samples"])
	native := final && s.desk != nil && r.started && q.method == "native_render" && rendered > 0 && rendered <= r.sentSamples && rendered/24 == played
	if native && !r.invited && r.userFinal && r.grant == nil {
		var verified string
		switch {
		case reason == "done" && rendered == r.pending.samples && r.sentSamples == rendered:
			verified = r.pending.answer
		case reason != "done" && r.firstEnd > 0 && rendered >= r.firstEnd:
			verified = r.firstPart
		}
		if verified != "" {
			if r == s.reply {
				s.remember("assistant", verified)
			} else if i := slices.IndexFunc(s.history, func(m model.Message) bool { return m.Role == "user" && m.TurnID != "" && m.TurnID == r.ids["turn_id"] }); i >= 0 {
				s.rememberAt(i+1, model.Message{Role: "assistant", Content: verified})
			}
		}
	}
	if final && r == s.reply && reason == "done" {
		// The native final cursor counts samples actually rendered. A partial,
		// estimated or cancelled prefix cannot certify a sentence.
		if d := s.desk; d != nil && d.record != nil && r.discussionScope != 0 && r.discussionScope == d.scope &&
			r.started && r.invited && q.method == "native_render" && r.pending.samples > 0 && r.sentSamples == r.pending.samples &&
			integer(m["rendered_samples"]) == r.pending.samples && played == r.pending.samples/24 {
			s.archive("assistant", r.pending.answer, time.Now(), false)
		}
		// The original vfs.v1 sink had no quality fields. Keep its local
		// conversational history, but never promote it to external evidence.
		legacy := q.alignment == "" && q.method == "" && !s.snapshots
		complete := native && rendered == r.pending.samples && r.sentSamples == rendered
		if r.ids["purpose"] != "profile_name" && (e.Alignment == "word" || e.Alignment == "sentence") && (s.desk == nil || complete) {
			e.Text = r.pending.answer
		}
		if legacy && !r.userFinal && !r.invited && r.ids["purpose"] != "greeting" {
			s.remember("user", r.pending.text)
		}
		if !r.invited && r.ids["purpose"] != "greeting" && r.grant == nil && (legacy || e.Text != "" && (s.desk == nil || !r.userFinal)) {
			s.remember("assistant", r.pending.answer)
		}
	}
	s.observe(e)
	if !final {
		return nil
	}
	if r == s.retired {
		s.retired = nil
		return nil
	}
	if reason != "done" && (r.pending == nil || r.ids["purpose"] == "local_name") {
		err := s.cancel()
		s.retired = nil
		return err
	}
	r.stop()
	s.reply = nil
	if !r.terminal {
		return s.emit("response.done", r.with(fields{"status": "completed"}))
	}
	return nil
}
