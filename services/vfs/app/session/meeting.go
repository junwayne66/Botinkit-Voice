package session

import (
	"regexp"
	"time"

	"vfs.local/server/app/intent"
	"vfs.local/server/app/meeting"
)

func (d *discussion) rotateScope() {
	d.scope++
	d.lastTag = ""
	if d.members != nil {
		d.members.Rotate()
	}
}

func (d *discussion) historyStart(now time.Time) {
	if d.record != nil || !d.saveHistory || !d.keepNotes {
		return
	}
	d.record = meeting.New(now)
	d.lastSeen = now
}

// Withdraw the still-open consent interval, including pending attributions.
// An ordinary hangup, by contrast, closes a consented discussion.
func (s *session) withdrawDiscussion() error {
	d := s.desk
	s.clearDecisions()
	d.rotateScope()
	d.members = nil
	d.withinDiscussion = false
	d.notes, d.notesClipped = nil, false
	d.record = nil
	d.tags, d.keepNotes, d.saveHistory = false, false, false
	d.temporary, d.withdrawn = false, true
	s.history = nil
	d.evidence = nil
	if err := s.discardSpeech(); err != nil {
		return err
	}
	if err := s.cancel(); err != nil {
		return err
	}
	return s.sendDiscussionPolicy(nil)
}

func (s *session) sendDiscussionPolicy(turn *speech) error {
	d := s.desk
	status := fields{"policy": s.policy, "strict": d.strict, "speaker_scope": d.scope,
		"in_call_context_v1": d.keepNotes || d.temporary, "history_active": d.record != nil}
	if d.control {
		status["room_groups_active"] = d.groups && d.temporary
		// Forgetting the discussion leaves a separately chosen call roster
		// alone. A full withdrawal below also clears that roster.
		if d.withdrawn {
			status["context_withdrawn"] = true
		}
	}
	if d.withdrawn && !d.tags {
		status["withdrawn"] = true
	}
	if turn != nil {
		status["turn_id"], status["revision"] = turn.id, turn.revision
	}
	return s.emit("conversation.response_policy", status)
}

// A user action switches the same floor as speech without inventing an
// ASR turn, sending a model request, or consuming audio from the old room.
func (s *session) setDiscussion(m fields) error {
	d := s.desk
	if d == nil || !d.control {
		return invalid("unsupported")
	}
	var action intent.Floor
	switch m["action"] {
	case "start":
		if m["consent"] != true {
			return invalid("consent_required")
		}
		if d.withdrawn || d.strict || d.temporary {
			return s.sendDiscussionPolicy(nil)
		}
		action = intent.Listen
	case "end":
		if s.policy != "listen_only" {
			return s.sendDiscussionPolicy(nil)
		}
		action = intent.Resume
	default:
		return invalid("invalid_action")
	}
	s.clearDecisions()
	if err := s.discardSpeech(); err != nil {
		return err
	}
	if c := s.capture; c != nil {
		// A half-spoken instruction must not execute on the other side of
		// a button press. Keep the sample clock, drain through the next pause.
		if c.take() != nil {
			c.discardSegment = true
		}
	}
	return s.resolveFloor(&statement{manual: true}, action)
}

var identifyingText = regexp.MustCompile(`(?:我叫|我的名字|我姓|您的名字|你的名字|登记称呼|自我介绍|姓名是|声纹|我是谁|你是谁)`)

func (s *session) contribute(tag, text string, now time.Time) {
	d := s.desk
	if identifyingText.MatchString(normalized(text)) {
		return
	}
	correction := intent.IsCorrection(text)
	if s.profiles != nil {
		text = s.profiles.MaskNames(text)
	}
	d.notes = append(d.notes, contribution{tag, text, now})
	d.prune(now)
	if d.record != nil {
		d.record.Add(tag, text, now, correction)
	}
}

func (s *session) archive(tag, text string, now time.Time, correction bool) {
	d := s.desk
	if d.record == nil || identifyingText.MatchString(normalized(text)) {
		return
	}
	if s.profiles != nil {
		text = s.profiles.MaskNames(text)
	}
	d.record.Add(tag, text, now, correction)
}

func (s *session) closeDiscussion(end time.Time) {
	d := s.desk
	if d == nil || d.record == nil {
		return
	}
	record := d.record
	d.record = nil
	if len(record.Entries) == 0 {
		return
	}
	if err := s.records.Seal(record, end); err != nil {
		s.observe(Event{Kind: "MeetingSaveFailed"})
		if !s.closed && s.ctx.Err() == nil {
			_ = s.emit("discussion.history_error", nil)
		}
		return
	}
	s.observe(Event{Kind: "MeetingSaved"})
}
