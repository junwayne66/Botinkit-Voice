package session

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"vfs.local/server/app/meeting"
)

func prepareArchive(t *testing.T, s *session) {
	t.Helper()
	book, e := meeting.Open(t.TempDir(), make([]byte, 32))
	if e != nil {
		t.Fatal(e)
	}
	s.records = book
	s.desk.saveHistory = true
	s.desk.timeline = true
}
func readHistory(t *testing.T, s *session) []meeting.Entry {
	t.Helper()
	list, err := s.records.Manage([]byte(`{"op":"list"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Meetings) == 0 {
		return nil
	}
	if len(list.Meetings) != 1 {
		t.Fatal("unexpected discussion count")
	}
	m := list.Meetings[0]
	page, err := s.records.Manage([]byte(fmt.Sprintf(`{"op":"read","id":"%s","grant":"%s"}`, m.ID, m.Read)))
	if err != nil {
		t.Fatal(err)
	}
	return page.Entries
}

func TestArchiveOnlyDiscussionAndRenderedInvitation(t *testing.T) {
	for _, ending := range []string{"hangup", "disconnect", "resume", "withdraw", "forget", "unplayed", "unconfirmed"} {
		t.Run(ending, func(t *testing.T) {
			s, _, _ := deskFixture(t, true)
			prepareArchive(t, s)
			reg, room, _ := voiceRoom(t)
			s.profiles = reg
			s.desk.members = room
			s.desk.vfsProfiles = true
			s.desk.saveHistory = ending != "unconfirmed"
			deskSay(t, s, "A", "小婷，先听我们讨论，等我邀请你再说。")
			if s.policy != "listen_only" {
				t.Fatal("not listening")
			}
			deskSay(t, s, "D", "我建议测试甲周五出发。")
			deskSay(t, s, "A", "我更想去海边。")
			deskSay(t, s, "D", "更正一下，改成周一。")
			deskSay(t, s, "C", "小婷，我叫什么名字？")
			deskSay(t, s, "unknown", "他说小婷你怎么看？")
			deskSay(t, s, "unknown", "小婷，综合一下刚才大家的意见。")
			if s.reply == nil || s.policy != "listen_only" {
				t.Fatal("did not answer once")
			}
			r := s.reply
			r.started = true
			r.sentSamples = 24000
			r.pending = &playback{answer: "测试甲主张周一。", samples: 24000}
			reason := "done"
			if ending == "unplayed" {
				reason = "cancel"
			}
			ack := fields{"response_id": r.ids["response_id"], "item_id": r.ids["item_id"], "epoch": json.Number(fmt.Sprint(r.epoch)), "ack_seq": json.Number("0"), "position_ms": json.Number("1000"), "played_ms": json.Number("1000"), "rendered_samples": json.Number("24000"), "reason": reason, "method": "native_render"}
			if e := s.playbackProgress(ack, true); e != nil {
				t.Fatal(e)
			}
			if e := s.playbackProgress(ack, true); e != nil {
				t.Fatal(e)
			}
			if len(readHistory(t, s)) != 0 {
				t.Fatal("published before close")
			}
			switch ending {
			case "resume":
				deskSay(t, s, "A", "恢复正常对话")
			case "withdraw":
				if e := s.control("discussion.withdraw", fields{}); e != nil {
					t.Fatal(e)
				}
				if s.desk.keepNotes || s.desk.tags || s.desk.members != nil || s.desk.saveHistory || s.desk.record != nil {
					t.Fatal("withdrawal left active scope")
				}
			case "forget":
				deskSay(t, s, "A", "先别记，清掉刚才的讨论")
			case "disconnect":
				s.finish(nil)
			}
			if ending != "disconnect" {
				if e := s.control("conversation.end", fields{}); e != nil {
					t.Fatal(e)
				}
			}
			got := readHistory(t, s)
			if ending == "forget" || ending == "unconfirmed" || ending == "withdraw" {
				if len(got) != 0 {
					t.Fatal("saved without grant")
				}
				return
			}
			n := 5
			if ending == "unplayed" {
				n = 4
			}
			if len(got) != n || got[2].Revises != 1 || got[2].Speaker != "A" || n == 5 && got[4].Speaker != "assistant" {
				t.Fatalf("unexpected archive: %+v", got)
			}
			for _, v := range got {
				if strings.Contains(v.Text, "测试甲") || strings.Contains(v.Text, "名字") || strings.Contains(v.Text, "他说") {
					t.Fatal("private or excluded text")
				}
			}
		})
	}
}

func TestMeetingGrantNotFromSpeechOrHello(t *testing.T) {
	s, _, _ := deskFixture(t, true)
	prepareArchive(t, s)
	s.desk = nil
	s.cid = ""
	start := fields{"trigger": "call", "conversation_id": desktopID, "speaker_segments_v1": true, "speaker_timeline_v1": true, "input_snapshots_v1": true, "input_vad_v1": true, "in_call_context_v1": true, "discussion_history_v1": true}
	s.voices = []string{"alloy"}
	if err := s.control("conversation.start", start); err != nil {
		t.Fatal(err)
	}
	if s.desk.saveHistory {
		t.Fatal("granted history from untrusted flag")
	}
	s.finish(nil)
}
func TestMeetingHoldIsNotArchivalConsent(t *testing.T) {
	s, _, _ := deskFixture(t, true)
	prepareArchive(t, s)
	deskSay(t, s, "B", "先不要说话")
	deskSay(t, s, "A", "我建议先去散步")
	s.finish(nil)
	if len(readHistory(t, s)) != 0 {
		t.Fatal("transient hold recorded")
	}
}
func TestMeetingCannotInviteByReportedOrAmbiguousSpeech(t *testing.T) {
	s, _, _ := deskFixture(t, true)
	prepareArchive(t, s)
	deskSay(t, s, "A", "小婷，你先听我们讨论")
	for _, text := range []string{"你怎么看？", "小李你怎么看？", "他说小婷你怎么看", "小婷，你怎么看？算了，别回答。", "小婷，你待会儿再总结。"} {
		deskSay(t, s, "B", text)
		if s.reply != nil || s.policy != "listen_only" {
			t.Fatal("wrong release", text)
		}
	}
	s.finish(nil)
}

func TestHistoryPendingGrantExpires(t *testing.T) {
	s, _, _ := deskFixture(t, true)
	prepareArchive(t, s)
	s.desk.historyStart(time.Now())
	if s.desk.record == nil {
		t.Fatal("explicit discussion missing")
	}
	s.finish(nil)
	if len(readHistory(t, s)) != 0 {
		t.Fatal("empty history")
	}
}

func TestInvitedOpinionHasLimitedScopeAfterPruning(t *testing.T) {
	s, req, _ := deskFixture(t, true)
	deskSay(t, s, "A", "你先听我们商量，待会儿再给意见")
	s.desk.notes = []contribution{{"A", "不再提供的方案", time.Now().Add(-11 * time.Minute)}}
	deskSay(t, s, "B", "我更想去森林公园。")
	deskSay(t, s, "B", "小婷，综合一下大家的意见。")
	select {
	case r := <-req:
		if len(r.History) != 2 || !strings.Contains(r.History[0].Content, "只保留了部分讨论") ||
			strings.Contains(r.History[1].Content, "不再提供的方案") {
			t.Error("pruned discussion treated as complete")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing invited opinion")
	}
	s.finish(nil)
}
