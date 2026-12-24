package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vfs.local/server/app/model"
	"vfs.local/server/app/voiceprint"
)

const enrolledID = "12345678-0000-4000-8000-000000000001"
const desktopID = "12345678-0000-4000-8000-000000000002"

func voiceRoom(t *testing.T) (*voiceprint.Registry, *voiceprint.Room, string) {
	t.Helper()
	profiles, err := voiceprint.Open(filepath.Join(t.TempDir(), "profiles.box"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	v := make([]float32, 192)
	v[0] = 1
	b, _ := json.Marshal(voiceprint.Request{Op: "create", ID: enrolledID, Name: "测试甲", Intro: "仅作测试", Feature: v, Consent: true, Model: voiceprint.Model})
	if _, err := profiles.Manage(b); err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(voiceprint.Request{Op: "bind", ID: desktopID})
	if _, err := profiles.Manage(b); err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 768)
	raw[2] = 128
	raw[3] = 63
	return profiles, profiles.Claim(desktopID), base64.StdEncoding.EncodeToString(raw)
}

type readbackFixture struct {
	liveFixture
	want  chan string
	voice string
}

func (p readbackFixture) Speak(_ context.Context, in model.Request, t model.Transcript, text string, _ model.Publish) (model.Result, error) {
	if in.Voice != p.voice || len(in.PCM) > 0 || len(in.History) > 0 || t.Text != "" || in.Board || strings.Contains(text, "仅作测试") {
		p.want <- "unexpected fields"
		return model.Result{}, context.Canceled
	}
	p.want <- text
	return model.Result{Answer: text, Audio: make([]byte, 960)}, nil
}
func TestServerVoiceprintsMatchOnlyCurrentSegment(t *testing.T) {
	s, x, p, _ := liveSession(t)
	_, room, feature := voiceRoom(t)
	s.desk = &discussion{tags: true, members: room, vfsProfiles: true}
	p.seg.voiced = 24320
	p.seg.last = 28159
	n := func(i int) json.Number { return json.Number(fmt.Sprint(i)) }
	m := fields{"type": "input_audio.speaker", "turn_id": x.id, "input_epoch": n(int(x.epoch)), "piece": n(1), "first_ts": n(0), "last_ts": n(28159), "voice_ms": n(1520), "feature": feature, "speaker": "unknown", "session_id": s.sid, "conversation_id": s.cid}
	for _, key := range []string{"turn_id", "input_epoch", "piece", "first_ts", "last_ts"} {
		old := m[key]
		m[key] = n(999)
		if err := s.speakerLabel(m); err != nil || p.tag != "" {
			t.Fatal("accepted stale result", key)
		}
		m[key] = old
	}
	m["event_id"] = "c-1"
	if err := s.acceptControl(m); err != nil || room.Name(p.tag) != "测试甲" {
		t.Fatal("missed current", err)
	}
	if s.recent["c-1"]["feature"] != nil {
		t.Fatal("retained probe")
	}
	if err := s.acceptControl(m); err != nil {
		t.Fatal(err)
	}
	p.tag = ""
	delete(m, "feature")
	m["speaker"] = "A"
	m["event_id"] = "c-2"
	if err := s.acceptControl(m); err != nil || p.tag != "unknown" {
		t.Fatal("trusted a client label")
	}
}
func TestServerVoiceprintsReadback(t *testing.T) {
	for _, tc := range []string{"whole", "anonymous", "mixed", "deleted", "listen", "mute", "gap", "newSpeech", "explicitLocal"} {
		t.Run(tc, func(t *testing.T) {
			s, requests, events := deskFixture(t, true)
			reg, room, feature := voiceRoom(t)
			tag := room.Match(feature, "", 1520, false, "unknown", "turn").Tag
			s.desk.members = room
			s.desk.vfsProfiles = true
			s.voice = "alloy"
			if tc == "explicitLocal" {
				s.voice = "Tingting"
			}
			asked := make(chan string, 2)
			s.provider = readbackFixture{liveFixture{scripted(), model.LiveASR{}}, asked, s.voice}
			if tc == "listen" {
				s.policy = "listen_only"
			}
			if tc == "anonymous" {
				tag = "unknown"
			}
			if tc == "mixed" {
				tag = "mixed"
			}
			deskSay(t, s, tag, "小婷，你还记得我叫什么名字吗？")
			if tc == "listen" {
				if s.desk.naming != nil || len(asked) != 0 || s.reply != nil {
					t.Fatal("broke listening")
				}
				return
			}
			want := "你的登记称呼是，测试甲。"
			if tc == "anonymous" || tc == "mixed" {
				want = "这句话我没能确认你的称呼。"
			}
			select {
			case got := <-asked:
				if got != want {
					t.Fatal("name or route wrong", got)
				}
			case <-time.After(time.Second):
				t.Fatal("missing speech")
			}
			var result update
			select {
			case result = <-s.updates:
			case <-time.After(time.Second):
				t.Fatal("no result")
			}
			switch tc {
			case "mute", "gap":
				op := "input_audio_mute.commit"
				if tc == "gap" {
					op = "input_audio.gap"
				}
				if err := s.control(op, fields{}); err != nil {
					t.Fatal(err)
				}
			case "newSpeech":
				s.candidate()
			case "deleted":
				b, _ := json.Marshal(voiceprint.Request{Op: "remove", ID: enrolledID})
				if _, e := reg.Manage(b); e != nil {
					t.Fatal(e)
				}
			}
			if e := s.apply(result); e != nil {
				t.Fatal(e)
			}
			if len(requests) != 0 || len(s.history) != 0 || len(s.desk.notes) != 0 {
				t.Fatal("went through model context")
			}
			if tc == "mute" || tc == "gap" || tc == "newSpeech" || tc == "deleted" {
				if s.reply != nil {
					t.Fatal("late readback")
				}
				return
			}
			if s.reply == nil || !s.reply.invited || s.reply.ids["purpose"] != "profile_name" {
				t.Fatal("missing protected reply")
			}
			found := false
			for _, m := range *events {
				if m["type"] == inputCompleted && m["speaker_name"] == "测试甲" {
					found = true
				}
				if m["type"] == "response.output_audio_transcript.delta" && m["delta"] != want {
					t.Fatal("caption")
				}
			}
			if found != (tc == "whole" || tc == "explicitLocal") {
				t.Fatal("incorrect badge")
			}
		})
	}
}

func TestDesktopPublicNameRequiresCurrentConfirmation(t *testing.T) {
	for _, mode := range []string{"accept", "expired", "withdraw", "superseded", "wrong_turn", "declined"} {
		t.Run(mode, func(t *testing.T) {
			s, _, wire := deskFixture(t, true)
			_, room, probe := voiceRoom(t)
			tag := room.Match(probe, "", 1520, false, "unknown", "turn").Tag
			s.desk.members, s.desk.timeline, s.desk.vfsProfiles = room, true, true
			s.voice = "alloy"
			asked := make(chan string, 2)
			s.provider = readbackFixture{liveFixture{scripted(), model.LiveASR{}}, asked, s.voice}
			turn := &speech{id: "turn", epoch: uint16(s.origin), revision: 1}
			q := &statement{turn: turn, tag: tag, maySpeakName: true, text: "小婷，你还记得我叫什么名字吗？", status: "accepted"}
			if err := s.handleStatement(q, "answer"); err != nil {
				t.Fatal(err)
			}
			if len(*wire) == 0 || (*wire)[len(*wire)-1]["type"] != "profile_name.offer" || s.desk.naming == nil || s.desk.naming.prompt != nil {
				t.Fatal("spoken without local confirmation")
			}
			confirm := fields{"turn_id": "turn", "accept": true}
			switch mode {
			case "expired":
				s.desk.naming.until = time.Now().Add(-time.Millisecond)
			case "withdraw":
				if err := s.withdrawDiscussion(); err != nil {
					t.Fatal(err)
				}
			case "superseded":
				s.desk.cancelName()
			case "wrong_turn":
				confirm["turn_id"] = "other"
			case "declined":
				confirm["accept"] = false
			}
			if err := s.control("profile_name.confirm", confirm); err != nil {
				t.Fatal(err)
			}
			if mode == "accept" {
				select {
				case v := <-asked:
					if v != "你的登记称呼是，测试甲。" {
						t.Fatal("wrong name")
					}
				case <-time.After(time.Second):
					t.Fatal("unanswered")
				}
				if err := s.control("profile_name.confirm", confirm); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-asked:
				t.Fatal("unconfirmed or duplicate TTS")
			case <-time.After(10 * time.Millisecond):
			}
		})
	}
}

func TestNameQuestionAfterWithdrawalIsAnonymous(t *testing.T) {
	s, requests, wire := deskFixture(t, true)
	defer s.finish(nil)
	reg, room, probe := voiceRoom(t)
	tag := room.Match(probe, "", 1520, false, "unknown", "turn").Tag
	s.profiles, s.desk.members = reg, room
	s.desk.timeline, s.desk.vfsProfiles = true, true
	s.desk.withinDiscussion = true
	s.voice = "alloy"
	asked := make(chan string, 2)
	s.provider = readbackFixture{liveFixture{scripted(), model.LiveASR{}}, asked, s.voice}
	if err := s.withdrawDiscussion(); err != nil {
		t.Fatal(err)
	}
	if s.desk.members != nil || s.desk.tags || s.desk.withinDiscussion {
		t.Error("retained prior attribution context")
	}
	// Even if an old caption label is presented, never send it or the name
	// question through text completion after opting out.
	turn := &speech{id: "after", epoch: uint16(s.origin), revision: 1}
	q := &statement{turn: turn, tag: tag, maySpeakName: true, text: "小婷，你还记得我叫什么名字吗？", status: "accepted"}
	if err := s.handleStatement(q, "answer"); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-asked:
		if v != "这句话我没能确认你的称呼。" {
			t.Fatal("disclosed an identity")
		}
	case <-requests:
		t.Fatal("routed private question to completion")
	case <-time.After(time.Second):
		t.Fatal("no anonymous reply")
	}
	for _, m := range *wire {
		if m["type"] == "profile_name.offer" {
			t.Fatal("offered old name")
		}
	}
}
