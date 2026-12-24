package session

import (
	"encoding/binary"
	"strings"
	"time"

	"vfs.local/server/app/intent"
)

// A correction block is a caption boundary, not a change of floor. The
// microphone keeps advancing on the same sample clock during finalization.
type paragraph struct {
	last              uint32
	turn              *speech
	tag, text         string
	incomplete, ended bool
}

func (s *session) closingBlock() bool {
	return s.speech != nil && s.speech.trigger == "continuation"
}

func (s *session) blockBoundary() bool {
	c := s.capture
	if s.desk == nil || !s.desk.control || len(c.buf) < uplinkBytes || c.silent != 0 {
		return false
	}
	size := len(c.buf)
	if s.speech != nil && s.speech.live != nil {
		size += s.speech.live.bytes
	}
	if size < 15*32000 {
		return false
	}
	if size >= 22*32000 {
		return true
	}
	// Prefer a low-energy frame inside the VAD hangover. Real silence
	// still ends the turn normally, including at the correction boundary.
	for frame := c.buf[len(c.buf)-uplinkBytes:]; len(frame) > 0; frame = frame[2:] {
		v := int16(binary.LittleEndian.Uint16(frame))
		if v < -160 || v > 160 {
			return false
		}
	}
	return true
}

func (s *session) closeBlock() error {
	c := s.capture
	if c.paragraph == nil {
		c.paragraph = &paragraph{}
	}
	c.paragraph.last = c.ts
	return s.submit(c.take(), "continuation")
}

func (s *session) paragraphCaption(x *speech, tag, text, status string) error {
	d, p := s.desk, s.capture.paragraph
	switch {
	case tag == "mixed":
		p.incomplete = true
		if status == "accepted" {
			s.separateRemarks(x.live)
		}
	case status != "accepted" || x.live.incompleteZip || strings.Contains(text, "□"):
		p.incomplete = true
	case s.policy == "listen_only":
		if (d.keepNotes || d.temporary) && intent.ConversationControl(text, true, d.strict) == intent.Contribute {
			s.contribute(tag, text, time.Now())
		}
	case d.grouping() && (!knownTag(tag) || p.turn != nil && p.tag != tag):
		p.incomplete = true
	case !d.strict && !p.incomplete:
		// Keep text only. Never retain the previous block's PCM or grants.
		p.tag = tag
		p.turn = &speech{id: x.id, epoch: x.epoch, revision: x.revision, segmentID: x.segmentID}
		p.text += text
		if len(p.text) > 3600 {
			p.incomplete = true
			p.text = ""
		}
	}
	if x.trigger == "continuation" && !p.ended {
		return nil
	}
	return s.finishParagraph()
}

func (s *session) finishParagraph() error {
	p := s.capture.paragraph
	s.capture.paragraph = nil
	if s.policy != "normal" || p.incomplete || p.turn == nil || s.speech != nil || s.reply != nil || len(s.capture.buf) > 0 {
		return nil
	}
	// One public answer at a real pause. A recognizer cut may have split
	// a quoted or negated action, so it never grants access to a tool.
	return s.resolveFloor(&statement{turn: p.turn, text: p.text, isolated: true, status: "accepted"}, intent.Answer)
}
