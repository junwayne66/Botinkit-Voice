package session

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"vfs.local/server/app/intent"
)

// Half-open bounds on the original 16 kHz input clock. No voice probe is
// copied into the transcript, replay ring, or meeting archive.
type sourceSpan struct {
	first, end uint32
	tag, text  string
}

type alignmentJob struct {
	stop            context.CancelFunc
	revision, scope int
	text, status    string
}

func (s *session) sourceBounds(p *captionPiece, m fields) (int, int, int, bool) {
	// The complete second pass includes the endpoint's trailing silence.
	// The requested speaker clip ends at the last voiced sample (inclusive).
	n := min(len(p.seg.pcm)/2, int(p.seg.last+1-p.first))
	if !s.desk.timeline {
		return 0, n, 1, true
	}
	if integer(m["speaker_scope"]) != int64(s.desk.scope) || p.scope != s.desk.scope {
		return 0, 0, 0, false
	}
	if _, many := m["span_count"]; !many {
		return 0, n, 1, len(p.spans) == 0
	}
	i, count := int(integer(m["span_index"])), int(integer(m["span_count"]))
	a, b := int(integer(m["start"])), int(integer(m["end"]))
	if count < 2 || count > 6 || i != len(p.spans) || i >= count || a < 0 || b > n || b-a < 7040 || a%320 != 0 || b%320 != 0 ||
		(b == n) != (i+1 == count) {
		return 0, 0, 0, false
	}
	if i == 0 {
		return a, b, count, a == 0
	}
	return a, b, count, count == p.spanCount && p.spans[i-1].end == p.first+uint32(a)
}

// Only an exact lexical match licenses attaching a piece of the corrected
// sentence to a voice. Use the final punctuation, never apportioned length.
func alignText(rows []sourceSpan, full string) bool {
	var words strings.Builder
	for _, row := range rows {
		part := normalized(row.text)
		if part == "" {
			return false
		}
		words.WriteString(part)
	}
	if words.String() != normalized(full) {
		return false
	}
	idx := 0
	for i := range rows {
		start := idx
		remaining := utf8.RuneCountInString(normalized(rows[i].text))
		for idx < len(full) {
			r, n := utf8.DecodeRuneInString(full[idx:])
			if !unicode.IsSpace(r) && !unicode.IsPunct(r) {
				if remaining == 0 {
					break
				}
				remaining--
			}
			idx += n
		}
		rows[i].text = full[start:idx]
	}
	return true
}

func (s *session) alignDiscussion(x *speech, text, status string) error {
	t := x.live
	if !s.desk.timeline || status != "accepted" || t.incompleteZip || !s.allLabeled(t) {
		return s.sealDiscussion(x, text, status)
	}
	var rows []sourceSpan
	var cuts [][]byte
	for _, p := range t.pieces {
		if len(p.spans) == 0 || p.scope != s.desk.scope {
			return s.sealDiscussion(x, text, status)
		}
		for _, row := range p.spans {
			if row.tag == "mixed" && len(p.spans) == 1 {
				return s.sealDiscussion(x, text, status)
			}
			var cut []byte
			if len(p.spans) > 1 {
				cut = p.seg.pcm[2*(row.first-p.first) : 2*(row.end-p.first)]
			} else {
				row.text = p.text
			}
			rows = append(rows, row)
			cuts = append(cuts, cut)
		}
	}
	if len(rows) < 2 || len(rows) > 6 {
		return s.sealDiscussion(x, text, status)
	}
	if alignText(rows, text) {
		t.aligned = rows
		return s.sealDiscussion(x, text, status)
	}
	// A change *within* a Zipformer piece has no word timestamps. Verify
	// each cut using the same authorized, stateless second pass, bounded by
	// one shared deadline and the session ASR slots. Never block capture.
	if len(rows) == len(t.pieces) {
		return s.sealDiscussion(x, text, status)
	}
	ctx, stop := context.WithTimeout(t.ctx, 1500*time.Millisecond)
	job := &alignmentJob{stop, x.revision, s.desk.scope, text, status}
	t.align = job
	go func() {
		defer stop()
		ok := true
		for i, cut := range cuts {
			if len(cut) == 0 {
				continue
			}
			select {
			case s.asrSlots <- struct{}{}:
				value, err := s.live.Correct(ctx, onsetCopy(cut))
				<-s.asrSlots
				if err != nil {
					ok = false
				} else {
					rows[i].text = value
				}
			case <-ctx.Done():
				ok = false
			}
			if !ok {
				break
			}
		}
		if !ok || ctx.Err() != nil || !alignText(rows, text) {
			rows = nil
		}
		select {
		case s.updates <- update{caption: &captionResult{turn: t, align: job, spans: rows}}:
		case <-t.ctx.Done():
		}
	}()
	return nil
}

func (s *session) finishAlignment(x *speech, u *captionResult) error {
	t, j := x.live, u.align
	if t.align != j || j.revision != x.revision {
		return nil
	}
	t.align = nil
	if s.desk.scope != j.scope {
		return s.discardSpeech()
	}
	t.aligned = u.spans
	if len(u.spans) == 0 {
		s.observe(Event{Kind: "SpeakerAlignmentMiss"})
	} else {
		s.observe(Event{Kind: "SpeakerAligned"})
	}
	return s.sealDiscussion(x, j.text, j.status)
}

func (d *discussion) captionSources(t *captionTurn, msg fields) {
	if !d.timeline {
		return
	}
	msg["speaker_scope"] = d.scope
	if len(t.aligned) == 0 {
		return
	}
	rows := make([]fields, 0, len(t.aligned))
	cursor := 0
	for _, span := range t.aligned {
		end := cursor + utf8.RuneCountInString(span.text)
		row := fields{"from": cursor, "to": end, "speaker": span.tag, "first_ts": span.first, "last_ts": span.end - 1}
		if d.members != nil {
			if name := d.members.Name(span.tag); name != "" {
				row["speaker_name"] = name
			}
		}
		rows = append(rows, row)
		cursor = end
	}
	msg["speaker_spans"] = rows
}

// Split voices may contribute separate remarks, never a composite
// invitation, new grant or action. A conflicting boundary stays anonymous.
func (s *session) separateRemarks(t *captionTurn) {
	if s.policy != "listen_only" || !(s.desk.keepNotes || s.desk.temporary) {
		return
	}
	now := time.Now()
	for _, row := range t.aligned {
		if row.tag == "mixed" {
			continue // Render without a name, never as one person's contribution.
		}
		text := strings.TrimSpace(row.text)
		if !isFiller(normalized(text)) && intent.ConversationControl(text, true, s.desk.strict) == intent.Contribute {
			s.contribute(row.tag, text, now)
		}
	}
}
