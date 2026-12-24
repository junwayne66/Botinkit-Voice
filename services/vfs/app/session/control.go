package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

var eventID = regexp.MustCompile(`^c-[0-9]{1,16}$`)

func integer(x any) int64 {
	n, ok := x.(json.Number)
	if !ok {
		return -1
	}
	i, err := n.Int64()
	if err != nil {
		return -1
	}
	return i
}

func controlNumber(m fields) (string, int64) {
	id, _ := m["event_id"].(string)
	if !eventID.MatchString(id) {
		return "", -1
	}
	number, _ := strconv.ParseInt(id[2:], 10, 64)
	return id, number
}

func (s *session) receive(p packet) error {
	if r := s.reply; r != nil && r.grant != nil && !r.grant.allowed() {
		if err := s.cancel(); err != nil {
			return err
		}
	}
	if p.kind == websocket.BinaryMessage {
		if s.muted || s.capture == nil {
			return nil
		}
		before := s.capture.ts
		wasQuiet := len(s.capture.buf) == 0
		s.capture.holdEnd = s.closingBlock()
		seg, err := s.capture.feed(p.data)
		if err == invalid("utterance_too_long") && s.desk != nil && s.speech != nil {
			s.clearDecisions()
			return s.rejectSpeech("utterance_too_long")
		}
		if err != nil {
			s.capture = nil
			s.clearDecisions()
			s.stopPolicyTurn()
			if err == invalid("input_gap") && s.snapshots {
				if err := s.discardSpeech(); err != nil {
					return err
				}
				return s.emit("error", fields{"code": "input_gap", "input_epoch": s.origin, "message": "restart input", "fatal": false, "retryable": false})
			}
			return err
		}
		if s.live != nil || s.intent != nil {
			if before == s.capture.ts {
				return nil
			}
			if para := s.capture.paragraph; para != nil && len(s.capture.buf) == 0 && seg == nil && s.capture.ts-para.last >= quietSamples {
				// The speaker may have stopped exactly on a block boundary.
				if s.speech == nil {
					return s.finishParagraph()
				}
				if s.capture.holdEnd {
					para.ended = true
				}
			}
			if s.capture.holdEnd {
				return nil
			}
			if s.speech != nil && s.speech.follow != nil && len(s.capture.buf) == 0 && seg == nil {
				return s.advanceFollow(s.speech)
			}
		}
		if s.intent != nil && s.live == nil && wasQuiet && len(s.capture.buf) > 0 {
			if x := s.speech; x != nil {
				x.cancelFollow()
			}
			if r := s.reply; r != nil && r.follow {
				return s.cancel()
			}
		}
		if seg != nil {
			return s.submit(seg, "vad")
		}
		if s.blockBoundary() {
			return s.closeBlock()
		}
		return s.preview()
	}
	m, err := decodeControl(p.data)
	if err != nil {
		return err
	}
	return s.acceptControl(m)
}

func decodeControl(data []byte) (fields, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if !utf8.Valid(data) || dec.Decode(&v) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, invalid("malformed")
	}
	m, _ := v.(fields)
	return m, nil
}

func (s *session) acceptControl(m fields) error {
	kind, ok := m["type"].(string)
	if !ok {
		return invalid("invalid_event")
	}
	switch kind {
	case "session.heartbeat":
		return s.emit("session.heartbeat_ack", fields{"t": m["t"]})
	case "control.ack":
		return nil
	}
	if m["session_id"] != s.sid || s.cid != "" && m["conversation_id"] != s.cid {
		return invalid("wrong_session")
	}
	if kind == "playback.ack" {
		return s.playbackProgress(m, false)
	}
	id, number := controlNumber(m)
	if number < 0 {
		return invalid("invalid_id")
	}
	// Keep replay protection without retaining request embeddings in the
	// control ring. The room discards both crops after this one comparison.
	stored := m
	if kind == "input_audio.speaker" {
		data, _ := json.Marshal(m)
		stored = fields{"speaker_digest": sha256.Sum256(data)}
	}
	result := "ok"
	if number <= s.high {
		previous, known := s.recent[id]
		switch {
		case !known:
			// A high-water mark prevents replay but cannot prove the old result.
			result = "reconcile_required"
		case !reflect.DeepEqual(previous, stored):
			result = "conflict"
		}
	} else {
		if err := s.control(kind, m); err != nil {
			return err
		}
		s.high = number
		s.recent[id] = stored
		s.ids = append(s.ids, id)
		if len(s.ids) > 64 {
			delete(s.recent, s.ids[0])
			s.ids = s.ids[1:]
		}
	}
	return s.emit("control.ack", fields{"ack_event_id": id, "result": result})
}

func (s *session) control(kind string, m fields) error {
	switch kind {
	case "conversation.start":
		cid, _ := m["conversation_id"].(string)
		if s.cid != "" || m["trigger"] != "call" || cid == "" || utf8.RuneCountInString(cid) > 100 {
			return invalid("invalid_start")
		}
		if m["input_vad_v1"] == true {
			if len(s.voices) == 0 || m["input_snapshots_v1"] != true {
				return invalid("unsupported_vad")
			}
			s.deviceVAD = true
		}
		if value, exists := m["voice"]; exists && len(s.voices) > 0 {
			v, _ := value.(string)
			if !slices.Contains(s.voices, v) {
				return invalid("unsupported_voice")
			}
			s.voice = v
		}
		if m["speaker_segments_v1"] == true {
			if !s.deviceVAD || s.live == nil || s.intent != nil {
				return invalid("unsupported_speaker")
			}
			// Notes affect what may be quoted, never who may speak. Respect
			// an older client's explicit opt-out even if both fields arrive.
			notes := m["in_call_context_v1"] == true
			legacy, legacyConsent := m["discussion_consent"]
			if legacyConsent {
				notes = legacy == true && m["speaker_tags"] == true
			}
			s.desk = &discussion{tags: m["speaker_tags"] == true, keepNotes: notes, greet: m["greeting_v1"] == true, localName: m["local_name_v1"] == true}
			s.desk.timeline = m["speaker_timeline_v1"] == true
			s.desk.spokenListen = s.desk.timeline && m["spoken_listen_v1"] == true && !legacyConsent
			s.desk.control = s.desk.spokenListen && m["discussion_control_v1"] == true
			s.desk.groups = s.desk.control && m["room_groups_v1"] == true
			if s.records != nil && s.desk.timeline && notes && m["discussion_history_v1"] == true {
				s.desk.saveHistory = s.records.Claim(cid)
			}
			if m["voiceprints_v1"] == true {
				if s.profiles == nil || s.desk.localName {
					return invalid("unsupported_voiceprints")
				}
				s.desk.vfsProfiles = true
				if m["match_profiles"] == true {
					if !s.desk.tags {
						return invalid("missing_segments")
					}
					s.desk.members = s.profiles.Claim(cid)
				}
			}
		}
		s.cid = cid
		s.board = s.board && m["board_format"] == "markdown"
		s.snapshots = s.split != nil && m["input_snapshots_v1"] == true
		if s.live != nil && !s.snapshots {
			return invalid("snapshots_required")
		}
		if s.intent != nil && s.split == nil {
			return invalid("split_required")
		}
		go s.prepare()
		started := fields{"mode": "call", "policy": s.policy, "idle_timeout_s": 0, "config_version": 1, "input_snapshots_v1": s.snapshots}
		if len(s.voices) > 0 {
			started["input_vad_v1"], started["voice"] = s.deviceVAD, s.voice
		}
		if s.desk != nil {
			started["speaker_segments_v1"] = true
			s.workspace = s.jobs != nil && m["workspace_v1"] == true
			started["workspace_v1"] = s.workspace
			if s.desk.timeline {
				started["speaker_timeline_v1"] = true
				started["spoken_listen_v1"] = s.desk.spokenListen
				if s.desk.control {
					started["discussion_control_v1"] = true
					started["room_groups_v1"] = s.desk.groups
				}
				started["discussion_history_v1"] = s.desk.saveHistory
			}
			if s.desk.vfsProfiles {
				started["voiceprints_v1"] = true
				started["match_profiles"] = s.desk.members != nil
			}
			if s.desk.localName {
				started["local_name_v1"] = true
			}
		}
		return s.emit("conversation.started", started)
	case "conversation.end", "session.close":
		explicit := kind == "conversation.end" && m["reason"] == "hangup"
		reason := "disconnect"
		// Legacy resume clients send bare conversation.end with their
		// resume proof. A workspace always requires the explicit reason.
		if explicit || !s.workspace && kind == "conversation.end" && m["reason"] == nil {
			reason = "hangup"
		}
		if s.workspace {
			if err := s.jobs.End(s.sid, explicit); err != nil {
				return invalid("task_storage_unavailable")
			}
		}
		s.clearDecisions()
		if s.desk != nil && s.speech != nil {
			s.speech.cancelFollow()
			if s.speech.live != nil {
				s.speech.live.stop()
			}
			s.speech = nil
		}
		s.closeDiscussion(time.Now())
		s.desk = nil
		s.stopPolicyTurn()
		err := s.cancel()
		if err != nil && !s.recovery.enabled() {
			return err
		}
		s.closed = true
		s.capture = nil
		s.observe(Event{Kind: "CallEnded", Reason: reason, EndConfirmed: reason == "hangup", Final: true})
		if err != nil {
			return err
		}
		return s.emit("conversation.ended", fields{"reason": reason})
	}
	if s.cid == "" {
		return invalid("start_required")
	}

	switch kind {
	case "task.confirm":
		return s.confirmTask(m)
	case "profile_name.confirm":
		return s.confirmName(m)
	case "discussion.set":
		return s.setDiscussion(m)
	case "discussion.withdraw":
		if s.desk != nil && s.desk.timeline {
			return s.withdrawDiscussion()
		}
		return invalid("unsupported")
	case "input_audio.speaker":
		return s.speakerLabel(m)
	case "output_audio.voice":
		v, _ := m["voice"].(string)
		if !slices.Contains(s.voices, v) {
			return invalid("unsupported_voice")
		}
		s.voice = v
	case "input_audio.started":
		epoch, ts := integer(m["epoch"]), integer(m["first_ts"])
		if s.muted || epoch <= s.origin || epoch > math.MaxUint16 || ts < 0 || ts > math.MaxUint32 {
			return invalid("invalid_epoch")
		}
		if err := s.resetPolicyInput(kind); err != nil {
			return err
		}
		if err := s.discardSpeech(); err != nil {
			return err
		}
		s.clearDecisions()
		s.origin = epoch
		s.capture = &capture{retainLead: s.live != nil || s.deviceVAD, deviceVAD: s.deviceVAD, epoch: uint16(epoch), ts: uint32(ts)}
		if s.desk != nil && s.desk.greet {
			s.desk.greet = false
			s.prepareGreeting()
		}
	case "input_audio_mute.commit", "input_audio_unmute.commit":
		s.clearDecisions()
		s.muted = kind == "input_audio_mute.commit"
		s.capture = nil
		if err := s.resetPolicyInput(kind); err != nil {
			return err
		}
		return s.discardSpeech()
	case "input_audio.gap", "input_audio_buffer.clear":
		if m["epoch"] != nil && integer(m["epoch"]) != s.origin {
			return nil
		}
		s.clearDecisions()
		s.capture = nil
		if err := s.resetPolicyInput(kind); err != nil {
			return err
		}
		return s.discardSpeech()
	case "input_audio_buffer.commit":
		if s.capture != nil && !s.closingBlock() {
			if seg := s.capture.take(); seg != nil {
				return s.submit(seg, "manual")
			}
		}
	case "response.cancel":
		if s.reply != nil && s.reply.matches(m) {
			return s.cancel()
		}
	case "playback.stopped":
		return s.playbackProgress(m, true)
	case "playback.started":
		if r := s.reply; r != nil && r.matches(m) && m["item_id"] == r.ids["item_id"] {
			if r.ids["purpose"] == "local_name" && !r.started {
				n := integer(m["local_samples"])
				if n <= 0 || n > 15*24000 {
					return s.cancel()
				}
				// The Mac owns synthesis. Only the count enters the ordinary
				// progress and interruption path, never the name or its PCM.
				r.sentSamples, r.pending = n, &playback{samples: n}
			}
			r.started = true
			r.quality(m)
		}
	case "barge_in.local":
		// A local soft action is not a command to cancel generation.
	default:
		return invalid("unsupported")
	}
	return nil
}

func (s *session) resetPolicyInput(kind string) error {
	s.stopPolicyTurn()
	if r := s.reply; r != nil && r.grant != nil {
		// A Voice86 capture gap and its restart invalidate the input only.
		// Keep an authorized answer already streaming, never a follow-up.
		repair := kind == "input_audio.gap" || (kind == "input_audio.started" && s.capture == nil)
		if repair && s.jointVoice() && !r.follow && r.sentSamples > 0 && r.grant.allowed() {
			return nil
		}
		return s.cancel()
	}
	return nil
}

func (r *reply) matches(m fields) bool {
	return integer(m["epoch"]) == int64(r.epoch) && m["response_id"] == r.ids["response_id"]
}
