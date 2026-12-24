package session

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"vfs.local/server/app/intent"
	"vfs.local/server/app/model"
)

func deskFixture(t *testing.T, keepNotes bool) (*session, chan model.Request, *[]fields) {
	t.Helper()
	s, _, _, events := liveSession(t)
	provider := scripted()
	s.split = provider
	s.provider = provider
	s.speech = nil
	s.desk = &discussion{tags: true, keepNotes: keepNotes}
	return s, provider.replies, events
}
func deskSay(t *testing.T, s *session, tag, text string) {
	t.Helper()
	x := s.candidate()
	ctx, stop := context.WithCancel(s.ctx)
	p := &captionPiece{seg: &segment{last: 63999, voiced: 48000}, end: time.Now(), tag: tag, text: text, final: true}
	x.live = &captionTurn{ctx: ctx, stop: stop, pieces: []*captionPiece{p}, metrics: fields{}}
	if err := s.finishCaption(x, text, "accepted"); err != nil {
		t.Fatal(err)
	}
}
func TestDiscussionInviteReturnsToSilence(t *testing.T) {
	s, requests, events := deskFixture(t, true)
	s.board = true
	s.history = []model.Message{{Role: "user", Content: "旧话题的私人内容"}}
	deskSay(t, s, "A", "你先听我们商量，待会儿再给意见")
	if s.policy != "listen_only" {
		t.Fatal("did not enter listen only")
	}
	deskSay(t, s, "A", "我建议九点出发。")
	deskSay(t, s, "B", "我更想去森林公园。")
	deskSay(t, s, "A", "我改主意了，十点再走。")
	deskSay(t, s, "B", "他问助手，你怎么看？")
	deskSay(t, s, "mixed", "他说助手，综合一下大家的意见")
	deskSay(t, s, "unknown", "小王，你怎么看")
	if s.reply != nil || len(requests) != 0 || len(s.desk.notes) != 3 {
		t.Fatal("premature or misattributed")
	}
	deskSay(t, s, "B", "助手，综合一下大家的意见")
	select {
	case r := <-requests:
		raw, _ := json.Marshal(r.History)
		// Preserve which corrections belong together without leaking the
		// per-call display letters into a spoken answer.
		const grouped = `[[{"Order":1,"Text":"我建议九点出发。"},{"Order":3,"Text":"我改主意了，十点再走。"}],[{"Order":2,"Text":"我更想去森林公园。"}]]`
		if len(r.History) != 2 || !strings.HasSuffix(r.History[1].Content, grouped) {
			t.Fatal("discussion evidence must omit speaker labels and preserve order")
		}
		msg := string(raw)
		if !strings.Contains(msg, "我更想去森林公园") || !strings.Contains(msg, "十点再走") || strings.Contains(msg, "旧话题") || strings.Contains(msg, "他问") || r.Board {
			t.Fatalf("wrong context %s", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("no answer")
	}
	if s.policy != "listen_only" || s.reply == nil {
		t.Fatal("one invitation lost")
	}
	deskSay(t, s, "A", "没错")
	if s.reply == nil {
		t.Fatal("backchannel cut output")
	}
	if err := s.cancel(); err != nil {
		t.Fatal(err)
	}
	deskSay(t, s, "A", "我建议明天再聊。")
	if s.reply != nil || s.policy != "listen_only" {
		t.Fatal("spoke again")
	}
	deskSay(t, s, "B", "恢复正常对话")
	if s.policy != "normal" || len(s.desk.notes) != 0 {
		t.Fatal("no resume")
	}
	created := 0
	for _, ev := range *events {
		if ev["type"] == "response.created" {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("got %d replies", created)
	}
}

func TestDiscussionControlGuards(t *testing.T) {
	for _, share := range []bool{true, false} {
		s, replies, _ := deskFixture(t, share)
		deskSay(t, s, "A", "你先听我们商量")
		deskSay(t, s, "A", "我建议明天十点")
		if !share && len(s.desk.notes) > 0 {
			t.Fatal("consent bypass")
		}
		deskSay(t, s, "A", "严格静默")
		deskSay(t, s, "A", "助手，综合一下大家的意见")
		if len(replies) > 0 || s.reply != nil || !s.desk.strict {
			t.Fatal("strict override")
		}
		deskSay(t, s, "A", "先别记，清掉刚才的讨论")
		if len(s.desk.notes) > 0 || s.desk.keepNotes {
			t.Fatal("notes not dropped")
		}
	}
}
func TestDiscussionStreamingFloor(t *testing.T) {
	for _, c := range []struct {
		text string
		cut  bool
	}{
		{"没错", false}, {"小王，你觉得呢", false}, {"我去开会了", false}, {"他说让你先听", false},
		{"你家小猫多大了", false}, {"换成讲小猫", true}, {"你先听我们商量", true},
		{"请改成", true}, {"请换一个话题", true}, {"我们换个话题", true}, {"你能换个故事吗", true},
		{"你能换成", true}, {"请改为", true}, {"请帮我换成", true}, {"嗯，没错", false},
		{"我们换", false}, {"请改", false}, {"你能换", false}, {"我们换个地方吃", false},
		{"他说请改成", false}, {"如果要换成", false}, {"小王，请换个故事", false},
		{"不要改成", false}, {"“请改成”是什么意思", false},
	} {
		s, x, p, _ := liveSession(t)
		s.desk = &discussion{tags: true}
		r := &reply{ids: fields{"epoch": 1}, started: true, sentSamples: 9600, stop: func() {}}
		s.reply = r
		x.overlap = r
		if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: c.text}); err != nil {
			t.Fatal(err)
		}
		if (s.reply == nil) != c.cut {
			t.Errorf("wrong playback decision %q", c.text)
		}
	}
}

func TestSinglePlaybackHypothesisNeedsEvidenceBeforePublication(t *testing.T) {
	for _, tc := range []struct {
		name, first, more, second, corrected, label string
		playing, tail, accept                       bool
	}{
		{"no words after playback", "他", "", "", "他今天怎么了？", "unknown", true, true, false},
		{"punctuation is not progress", "他", "他。", "", "他今天怎么了？", "unknown", true, true, false},
		{"unrelated replacement", "去", "", "", "明天吃什么？", "unknown", true, false, false},
		{"unrelated rewrite", "在家", "", "", "明天吃什么？", "unknown", true, false, false},
		{"same words independently heard", "天气不错", "", "", "天气不错。", "unknown", true, false, true},
		{"correct a homophone", "今天下鱼了", "", "", "今天下雨了。", "unknown", true, false, true},
		{"one part empty but not during playback", "天气不错", "", "", "天气不错。", "unknown", false, true, true},
		{"plain greeting when idle", "你好", "", "", "你好。", "unknown", false, false, true},
		{"unregistered interruption", "换成讲小猫", "", "", "换成讲小猫。", "unknown", true, false, true},
		{"continuation confirmed", "今天", "", "适合出去吗", "今天适合出去吗？", "unknown", true, true, true},
		{"registered voice", "今天", "", "", "今天下雨吗？", "A", true, false, true},
		{"more than one live hypothesis", "天气", "天气如何", "", "天气怎么样？", "unknown", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, x, p, events := liveSession(t)
			s.desk = &discussion{tags: true, keepNotes: true}
			p.tag = tc.label
			if tc.playing {
				s.reply = &reply{ids: fields{"epoch": 1}, started: true, sentSamples: 96000, stop: func() {}}
				x.overlap = s.reply
			}
			for _, part := range []string{tc.first, tc.more} {
				if part == "" {
					continue
				}
				if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: part}); err != nil {
					t.Fatal(err)
				}
			}
			p.final = true
			s.reply = nil
			if tc.tail {
				x.overlap = nil
				last := &captionPiece{seg: &segment{voiced: 47040}, tag: "unknown"}
				x.live.pieces = append(x.live.pieces, last)
				if err := s.captionResult(&captionResult{turn: x.live, piece: last, text: tc.second}); err != nil {
					t.Fatal(err)
				}
				last.final = true
			}
			now := time.Now()
			job := &checkJob{started: now, deadline: now.Add(time.Second), revision: x.revision}
			x.live.checking = job
			if err := s.captionResult(&captionResult{turn: x.live, check: job, text: tc.corrected}); err != nil {
				t.Fatal(err)
			}
			deltas, finals, commits := 0, 0, 0
			for _, e := range *events {
				if e["type"] == inputDelta {
					deltas++
					if deltas == 1 && e["stable_chars"] != float64(0) {
						t.Error("unpublished prefix marked stable")
					}
				}
				if e["type"] == inputCompleted {
					finals++
					if e["text"] != tc.corrected {
						t.Errorf("wrong final %v", e)
					}
				}
				if e["type"] == "turn.committed" {
					commits++
				}
				if !tc.accept && e["type"] == inputDelta && e["text"] != "" {
					t.Errorf("unverified overlap appeared on screen")
				}
			}
			if tc.accept {
				if (tc.label == "A" || tc.more != "" || tc.second != "") && deltas == 0 {
					t.Error("lost supported live caption")
				}
				if finals != 1 || commits != 1 {
					t.Fatalf("lost valid speech: finals=%d commits=%d", finals, commits)
				}
			} else if deltas != 0 || finals != 0 || commits != 0 || s.reply != nil || s.speech != nil || len(s.desk.notes) != 0 || len(s.history) != 0 {
				t.Fatal("unverified fragment became a turn")
			}
		})
	}
}

func TestDiscussionLateResult(t *testing.T) {
	s, _, _ := deskFixture(t, true)
	s.origin = 2
	old := &statement{turn: &speech{id: "old", epoch: 1}}
	if err := s.handleStatement(old, intent.Answer); err != nil || s.reply != nil {
		t.Fatal("accepted wrong epoch")
	}
}

func TestDiscussionStopTargetsOnlyItsPlayback(t *testing.T) {
	s, _, _ := deskFixture(t, true)
	r := &reply{ids: fields{"epoch": 1}, stop: func() {}}
	s.reply = r
	deskSay(t, s, "A", "助手，停止")
	if s.reply != nil {
		t.Fatal("a current stop did not cancel playback")
	}
	replacement := &reply{ids: fields{"epoch": 2}, stop: func() {}}
	s.reply = replacement
	if err := s.resolveFloor(&statement{overlap: r}, intent.StopSpeaking); err != nil || s.reply != replacement {
		t.Fatal("a late stop cut a different generation")
	}
}
func TestDiscussionBudgetsAndFreshSpeaker(t *testing.T) {
	s, req, _ := deskFixture(t, true)
	s.policy = "listen_only"
	d := s.desk
	now := time.Now()
	d.notes = []contribution{{"Z", "已过期", now.Add(-11 * time.Minute)}}
	if err := s.resolveFloor(&statement{tag: "B", text: strings.Repeat("1", 2100) + "时间改到十点"}, intent.Contribute); err != nil {
		t.Fatal(err)
	}
	if len(d.notes) != 1 || len([]rune(d.notes[0].Text)) > 2000 || !strings.HasSuffix(d.notes[0].Text, "十点") {
		t.Fatal("lost most recent correction")
	}
	if err := s.resolveFloor(&statement{tag: "A", turn: &speech{}}, intent.Resume); err != nil {
		t.Fatal(err)
	}
	s.history = []model.Message{{Role: "user", Content: "不该发给新发言人"}}
	deskSay(t, s, "B", "请讲个故事")
	select {
	case r := <-req:
		if len(r.History) != 0 {
			t.Fatal("other speaker received chat history")
		}
	case <-time.After(time.Second):
		t.Fatal("no answer")
	}
}
func TestDiscussionLateLabelCannotRepeatInvitation(t *testing.T) {
	s, req, _ := deskFixture(t, true)
	s.policy = "listen_only"
	x := s.candidate()
	ctx, stop := context.WithCancel(s.ctx)
	seg := &segment{last: 63999, voiced: 48000}
	p := &captionPiece{seg: seg, end: time.Now().Add(-time.Second * 4), final: true}
	x.live = &captionTurn{ctx: ctx, stop: stop, pieces: []*captionPiece{p}, metrics: fields{}}
	if err := s.finishCaption(x, "助手，你怎么看？", "accepted"); err != nil {
		t.Fatal(err)
	}
	if err := s.speakerLabel(fields{"piece": json.Number("1"), "turn_id": x.id, "input_epoch": json.Number("1"), "first_ts": json.Number("0"), "last_ts": json.Number("63999"), "speaker": "A"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-req:
	case <-time.After(time.Second):
		t.Fatal("missing label blocked invitation")
	}
	if len(req) != 0 || s.reply == nil || s.speech != nil || p.tag != "" || s.policy != "listen_only" {
		t.Fatal("late label changed an already answered turn")
	}
}

func TestDiscussionSpeakerBoundary(t *testing.T) {
	for _, event := range []string{"tag", "timeout", "input_audio_mute.commit", "input_audio.gap", "conversation.end"} {
		t.Run(event, func(t *testing.T) {
			s, x, p, events := liveSession(t)
			s.desk = &discussion{tags: true, keepNotes: true}
			if err := s.finishCaption(x, "你先听我们商量", "accepted"); err != nil {
				t.Fatal(err)
			}
			w := x.live.wait
			if w == nil {
				t.Fatal("missing asynchronous join")
			}
			m := fields{"piece": json.Number("1"), "input_epoch": json.Number("1"), "turn_id": x.id, "first_ts": json.Number("0"), "last_ts": json.Number("3199"), "speaker": "B"}
			switch event {
			case "tag":
				if err := s.speakerLabel(m); err != nil {
					t.Fatal(err)
				}
				if p.tag != "B" || s.policy != "listen_only" {
					t.Fatal("correct tag rejected")
				}
			case "timeout":
				if err := s.finishSpeaker(w); err != nil {
					t.Fatal(err)
				}
				if p.tag != "" || s.policy != "listen_only" {
					t.Fatal("tag invented")
				}
			default:
				if err := s.control(event, fields{}); err != nil {
					t.Fatal(err)
				}
				if s.policy != "normal" {
					t.Fatal("expired turn changed policy")
				}
			}
			if err := s.finishSpeaker(w); err != nil {
				t.Fatal(err)
			}
			if err := s.speakerLabel(m); err != nil {
				t.Fatal(err)
			}
			if s.speech != nil {
				t.Fatal("stuck waiting for tag")
			}
			count := 0
			for _, e := range *events {
				if e["type"] == inputCompleted {
					count++
				}
			}
			if (event == "tag" || event == "timeout") && count != 1 || (event == "input_audio.gap" || event == "input_audio_mute.commit") && count != 0 {
				t.Fatal("wrong final count", count)
			}
		})
	}
}

func TestDiscussionBusyJoinDoesNotLoseContext(t *testing.T) {
	s, req, _ := deskFixture(t, true)
	s.policy = "listen_only"
	d := s.desk
	now := time.Now()
	d.notes = []contribution{{"A", strings.Repeat("旧", 1900), now}, {"B", strings.Repeat("新", 200), now}}
	d.prune(now)
	if len(d.notes) != 1 || d.notes[0].Speaker != "B" {
		t.Fatal("lost correction")
	}
	s.speech = s.candidate()
	if err := s.resolveFloor(&statement{turn: &speech{epoch: 1}, tag: "A"}, intent.Join); err != nil {
		t.Fatal(err)
	}
	if s.policy != "listen_only" || len(d.notes) != 1 || len(req) != 0 || s.reply != nil {
		t.Fatal("an old intent spoke over newer input or dropped notes")
	}
}
func TestDiscussionClearBeforeLateDecision(t *testing.T) {
	s, _, _ := deskFixture(t, true)
	deskSay(t, s, "B", "能给我讲讲吗")
	old := s.reply
	if old == nil {
		t.Fatal("no response")
	}
	if err := s.cancel(); err != nil {
		t.Fatal(err)
	}
	if err := s.control("input_audio.gap", fields{}); err != nil {
		t.Fatal(err)
	}
	if err := s.apply(update{owner: old, kind: "tool.finished", fields: fields{"ok": true}}); err != nil || s.reply != nil || len(s.desk.evidence) != 0 {
		t.Fatal("gap resurrected answer", err)
	}
}
func TestDiscussionInterruptInvitedReply(t *testing.T) {
	s, req, _ := deskFixture(t, true)
	s.policy = "listen_only"
	deskSay(t, s, "A", "助手，你怎么看")
	first := s.reply
	select {
	case <-req:
	case <-time.After(time.Second):
		t.Fatal("first invitation missing")
	}
	x := s.candidate()
	x.overlap = first
	deskSay(t, s, "B", "助手，请总结一下")
	if s.reply == nil || s.reply == first || s.policy != "listen_only" {
		t.Fatal("second invitation not bound")
	}
	select {
	case <-req:
	case <-time.After(time.Second):
		t.Fatal("no replacement")
	}
}

func TestDiscussionAttributionNeedsPositiveEvidence(t *testing.T) {
	for _, tc := range []struct {
		tags []string
		want string
	}{
		{[]string{"A", ""}, "unknown"},
		{[]string{"unknown", "A"}, "unknown"},
		{[]string{"unknown", ""}, "unknown"},
		{[]string{"A", "unknown", "B"}, "mixed"},
		{[]string{"A", "A"}, "A"},
		{[]string{"mixed", "A"}, "mixed"},
	} {
		turn := &captionTurn{}
		for _, tag := range tc.tags {
			turn.pieces = append(turn.pieces, &captionPiece{tag: tag})
		}
		if got := turnTag(turn); got != tc.want {
			t.Errorf("tags %q got %s want %s", tc.tags, got, tc.want)
		}
	}
}

func TestDiscussionParticipationDoesNotRequireLabelsOrNotes(t *testing.T) {
	for _, tag := range []string{"B", "unknown", ""} {
		t.Run("speaker-"+tag, func(t *testing.T) {
			s, requests, events := deskFixture(t, false)
			s.desk.tags = tag != ""
			deskSay(t, s, "A", "你先听我们讨论，等我邀请你再说")
			deskSay(t, s, tag, "我建议明天去森林公园")
			deskSay(t, s, tag, "他说小婷你怎么看")
			if len(s.desk.notes) != 0 || s.reply != nil || s.policy != "listen_only" {
				t.Fatal("unexpected storage or reply")
			}
			deskSay(t, s, tag, "小婷，你怎么看？")
			select {
			case r := <-requests:
				raw, _ := json.Marshal(r.History)
				if strings.Contains(string(raw), "公园") || r.Board {
					t.Fatal("quoted unavailable context or offered a tool")
				}
			case <-time.After(time.Second):
				t.Fatal("guest could not invite")
			}
			created := 0
			for _, e := range *events {
				if e["type"] == "response.created" {
					created++
				}
			}
			if created != 1 || s.policy != "listen_only" {
				t.Fatal("not one-shot")
			}
			if err := s.cancel(); err != nil {
				t.Fatal(err)
			}
			deskSay(t, s, tag, "恢复正常对话")
			if s.policy != "normal" {
				t.Fatal("guest could not resume")
			}
			deskSay(t, s, tag, "请讲一个故事")
			if s.reply == nil {
				t.Fatal("guest could not converse")
			}
		})
	}
}

func TestDiscussionNoControlFromOverlappingOrSplicedSpeech(t *testing.T) {
	for _, tc := range []struct {
		name   string
		strict bool
		tags   []string
		text   string
	}{
		{"overlap", true, []string{"mixed"}, "恢复正常对话"},
		{"address and question", false, []string{"A", "B"}, "小婷，你怎么看"},
		{"both tags late", false, []string{"", ""}, "小婷，你怎么看"},
		{"missing one", true, []string{"A", "unknown"}, "恢复正常对话"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, x, p, events := liveSession(t)
			s.policy = "listen_only"
			s.desk = &discussion{tags: true, keepNotes: true, strict: tc.strict}
			p.tag = tc.tags[0]
			p.end = time.Now().Add(-5 * time.Second)
			for _, tag := range tc.tags[1:] {
				x.live.pieces = append(x.live.pieces, &captionPiece{seg: &segment{voiced: 3200, last: 6399}, tag: tag, end: p.end})
			}
			if err := s.finishCaption(x, tc.text, "accepted"); err != nil {
				t.Fatal(err)
			}
			if s.reply != nil || s.policy != "listen_only" || s.desk.strict != tc.strict || s.speech != nil {
				t.Fatal("overlap or unbound fragments changed the floor")
			}
			for _, e := range *events {
				if e["type"] == inputCompleted && e["text"] == tc.text {
					return
				}
			}
			t.Fatal("the speaker's transcript was lost")
		})
	}
}

func TestDiscussionContextIsIndependentOfParticipation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options fields
		want    bool
	}{
		{"default", fields{}, false},
		{"only attribution", fields{"speaker_tags": true}, false},
		{"only discussion", fields{"in_call_context_v1": true}, true},
		{"legacy explicit no", fields{"speaker_tags": true, "discussion_consent": false, "in_call_context_v1": true}, false},
		{"legacy yes", fields{"speaker_tags": true, "discussion_consent": true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _ := liveSession(t)
			s.cid = ""
			s.voices = []string{"alloy"}
			start := fields{"conversation_id": "talk", "trigger": "call", "input_snapshots_v1": true, "input_vad_v1": true, "speaker_segments_v1": true}
			for k, v := range tc.options {
				start[k] = v
			}
			if err := s.control("conversation.start", start); err != nil {
				t.Fatal(err)
			}
			if s.desk == nil || s.desk.keepNotes != tc.want || s.desk.tags != (tc.options["speaker_tags"] == true) {
				t.Fatal("speech, attribution and quoting notes must be independent")
			}
		})
	}
}

func TestDiscussionAnonymousContributionsRemainSeparate(t *testing.T) {
	s, requests, _ := deskFixture(t, true)
	s.desk.tags = false
	deskSay(t, s, "", "请先听我们讨论")
	deskSay(t, s, "", "我建议九点出发")
	deskSay(t, s, "", "我更想十点出发")
	deskSay(t, s, "", "小婷，你怎么看")
	select {
	case r := <-requests:
		if len(r.History) != 2 || !strings.Contains(r.History[1].Content, "九点出发") ||
			!strings.Contains(r.History[1].Content, "十点出发") || !strings.Contains(r.History[1].Content, "}],[{") {
			t.Fatal("unassigned contributions dropped or attributed to the same person")
		}
	case <-time.After(time.Second):
		t.Fatal("no invitation response")
	}
}

func TestDiscussionClearNotesWhileAtCapacity(t *testing.T) {
	s, _, _ := deskFixture(t, true)
	d := s.desk
	d.notes = []contribution{{"A", "材料", time.Now()}}
	s.slots <- struct{}{}
	s.slots <- struct{}{}
	deskSay(t, s, "A", "先别记，清掉刚才的讨论")
	if d.keepNotes || len(d.notes) != 0 {
		t.Fatal("revocation blocked by capacity")
	}
}

func TestDiscussionPriorityControls(t *testing.T) {
	for _, ctl := range []string{"你先听我们商量", "请停一下", "恢复正常对话", "接下来一起讨论，先说说路线"} {
		t.Run(ctl, func(t *testing.T) {
			s, req, _ := deskFixture(t, true)
			deskSay(t, s, "A", "你先听我们商量")
			for range 8 {
				deskSay(t, s, "B", "我建议去公园")
			}
			if len(s.desk.notes) != 8 {
				t.Fatal("lost contribution")
			}
			deskSay(t, s, "B", ctl)
			switch ctl {
			case "恢复正常对话":
				if s.policy != "normal" || s.reply != nil || len(s.desk.notes) != 0 {
					t.Fatal("exit lost")
				}
			case "接下来一起讨论，先说说路线":
				select {
				case r := <-req:
					raw, _ := json.Marshal(r.History)
					if s.policy != "normal" || strings.Count(string(raw), "我建议去公园") != 8 {
						t.Fatal("not all admitted notes reached answer")
					}
				case <-time.After(time.Second):
					t.Fatal("missing answer after invitation to join")
				}
			default:
				if s.policy != "listen_only" || s.reply != nil || len(s.desk.notes) != 8 {
					t.Fatal("speech control erased discussion")
				}
			}
		})
	}
}

func TestDiscussionStrictNeedsExplicitResumeNotAnOwner(t *testing.T) {
	s, _, _ := deskFixture(t, true)
	deskSay(t, s, "unknown", "我说恢复对话前，任何问题都先别答")
	deskSay(t, s, "B", "先听我说，等我邀请你再说")
	deskSay(t, s, "B", "小婷，你怎么看")
	if !s.desk.strict || s.reply != nil || s.policy != "listen_only" {
		t.Fatal("strict restriction replaced")
	}
	deskSay(t, s, "B", "恢复对话")
	if s.desk.strict || s.policy != "normal" {
		t.Fatal("explicit resume blocked by attribution")
	}
}

func TestDiscussionForgetOnlyClearsNotes(t *testing.T) {
	s, req, _ := deskFixture(t, true)
	deskSay(t, s, "A", "你先听，等我邀请你再说")
	deskSay(t, s, "B", "我建议去博物馆")
	deskSay(t, s, "B", "我想去公园")
	deskSay(t, s, "A", "先别记，清掉刚才的讨论")
	deskSay(t, s, "B", "我建议去海边")
	if len(s.desk.notes) != 0 || s.desk.keepNotes || s.reply != nil || s.policy != "listen_only" {
		t.Fatal("revoked notes returned")
	}
	deskSay(t, s, "unknown", "小婷，你有什么建议")
	select {
	case r := <-req:
		raw, _ := json.Marshal(r.History)
		if strings.Contains(string(raw), "博物馆") || strings.Contains(string(raw), "公园") || strings.Contains(string(raw), "海边") {
			t.Fatal("shared withdrawn material")
		}
	case <-time.After(time.Second):
		t.Fatal("forgetting notes disabled discussion")
	}
}

type welcomeFixture struct {
	liveFixture
	asked   chan string
	release chan struct{}
}

func (welcomeFixture) DesktopVoices() []string { return []string{"alloy", "Tingting"} }

func (p welcomeFixture) Speak(ctx context.Context, in model.Request, t model.Transcript, text string, _ model.Publish) (model.Result, error) {
	if in.Voice != "Tingting" || len(in.PCM)+len(in.History) != 0 || t.Text != "" || in.Board {
		return model.Result{}, context.Canceled
	}
	p.asked <- text
	select {
	case <-p.release:
		return model.Result{Answer: text, Audio: make([]byte, 960)}, nil
	case <-ctx.Done():
		return model.Result{}, ctx.Err()
	}
}

func TestDiscussionGreeting(t *testing.T) {
	for _, name := range []string{"ordinary", "gap", "mute", "hangup", "not_requested"} {
		t.Run(name, func(t *testing.T) {
			p := welcomeFixture{liveFixture{scripted(), model.LiveASR{}}, make(chan string, 2), make(chan struct{})}
			h := openCall(t, p, "")
			caps := h.hello["capabilities"].(fields)["supports"].(fields)
			if caps["greeting_v1"] != true {
				t.Fatal("no greeting negotiation")
			}
			h.command("conversation.start", fields{"trigger": "call", "input_snapshots_v1": true, "input_vad_v1": true,
				"speaker_segments_v1": true, "speaker_tags": false, "greeting_v1": name != "not_requested", "voice": "Tingting"})
			h.next("conversation.started")
			h.ack()
			h.begin(1)
			if name != "not_requested" {
				select {
				case text := <-p.asked:
					if !strings.Contains(text, "小婷") {
						t.Fatal(text)
					}
				case <-time.After(time.Second):
					t.Fatal("missing greeting")
				}
			}
			switch name {
			case "hangup":
				h.end()
				return
			case "gap":
				h.command("input_audio.gap", fields{"epoch": 1})
				h.ack()
			case "mute":
				h.command("input_audio_mute.commit", nil)
				h.ack()
				h.command("input_audio_unmute.commit", nil)
				h.ack()
			}
			close(p.release)
			if name == "ordinary" {
				r := h.output()
				if r["purpose"] != "greeting" {
					t.Fatal(r)
				}
				h.stopPlayback(r, "done", 1, 20, 20)
			}
			h.begin(2)
			h.end()
			if len(p.asked) > 0 || len(p.replies) > 0 {
				t.Fatal("repeated greeting or LLM request")
			}
		})
	}
}

func TestDiscussionGreetingCannotFollowFirstTurn(t *testing.T) {
	s, x, _, events := liveSession(t)
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	q := &followCandidate{question: "你好，我是小婷。", stop: cancel}
	s.desk = &discussion{greeting: q}
	// Even a turn that earned no answer must not get a late hello.
	if err := s.finishCaption(x, "他问小婷，你怎么看？", "accepted"); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil || s.speech != nil {
		t.Fatal("greeting outlived the first turn")
	}
	n := len(*events)
	if err := s.apply(update{question: q, prepared: &model.Result{Audio: make([]byte, 960)}}); err != nil || len(*events) != n {
		t.Fatal("late greeting reached playback", err)
	}
}

func TestDiscussionLongSpeakerBudget(t *testing.T) {
	for _, test := range []struct {
		seconds int
		age     time.Duration
		wait    bool
	}{
		{5, 1400 * time.Millisecond, false},
		{42, 1400 * time.Millisecond, true},
		{59, 4 * time.Second, false},
	} {
		s, x, p, _ := liveSession(t)
		s.desk = &discussion{tags: true}
		p.seg.pcm = make([]byte, test.seconds*32000)
		p.end = time.Now().Add(-test.age)
		if err := s.finishCaption(x, "你先听我们讨论", "accepted"); err != nil {
			t.Fatal(err)
		}
		if (x.live.wait != nil) != test.wait {
			t.Errorf("wait for %ds at %v: %v", test.seconds, test.age, x.live.wait != nil)
		}
	}
}

func TestDiscussionSpeakerBudgetAcrossPieces(t *testing.T) {
	s, x, tail, _ := liveSession(t)
	s.desk = &discussion{tags: true}
	// Each pause has its own speaker request. The earlier long piece may
	// legitimately have more time left than the short final piece.
	head := &captionPiece{seg: &segment{pcm: make([]byte, 54*32000)}, end: time.Now().Add(-1800 * time.Millisecond)}
	tail.end = time.Now().Add(-1300 * time.Millisecond)
	tail.seg.pcm = make([]byte, 8000)
	tail.tag = "A"
	x.live.pieces = []*captionPiece{head, tail}
	if err := s.finishCaption(x, "你先听我们讨论", "accepted"); err != nil || x.live.wait == nil {
		t.Fatal("lost a pending speaker request", err)
	}
}

func TestDiscussionGreetingEligibility(t *testing.T) {
	s, _, _, _ := liveSession(t)
	s.desk = &discussion{}
	s.policy = "listen_only"
	s.prepareGreeting()
	if s.desk.greeting != nil {
		t.Fatal("greeted despite listen-only policy")
	}
	s.policy = "normal"
	for len(s.slots) < cap(s.slots) {
		s.slots <- struct{}{}
	}
	s.prepareGreeting()
	if s.desk.greeting != nil {
		t.Fatal("greeting queued despite full worker slots")
	}
	<-s.slots
	s.speech = nil
	s.provider = welcomeFixture{liveFixture: liveFixture{scripted(), model.LiveASR{}}}
	s.voice = "alloy" // this fixture only synthesizes Tingting
	s.prepareGreeting()
	select {
	case u := <-s.updates:
		if err := s.apply(u); err != nil || s.reply != nil || s.desk.greeting != nil {
			t.Fatal("failed greeting opened an output", err)
		}
	case <-time.After(time.Second):
		t.Fatal("missing synthesis failure")
	}
	select {
	case s.slots <- struct{}{}:
	case <-time.After(time.Second):
		t.Fatal("greeting retained its slot")
	}
	if err := s.control("conversation.start", fields{"trigger": "call", "conversation_id": "again"}); err == nil {
		t.Fatal("rearmed a greeting by starting an active call")
	}
}

func TestDeskSingleMixedQuestion(t *testing.T) {
	s, requests, _ := deskFixture(t, true)
	s.history = []model.Message{{Role: "user", Content: "private history"}}
	s.board = true
	s.desk.lastTag = "A"
	s.desk.notes = []contribution{{Speaker: "B", Text: "unrelated", at: time.Now()}}
	deskSay(t, s, "mixed", "请问，你能为我做些什么？")
	if s.policy != "normal" || !s.desk.keepNotes || len(s.desk.notes) != 1 || len(s.history) != 1 || s.desk.lastTag != "A" || s.reply == nil {
		t.Fatal("ordinary public question suppressed or access changed")
	}
	select {
	case req := <-requests:
		if req.Board || len(req.History) != 1 || req.History[0].Role != "system" || !s.reply.invited {
			t.Fatal("not an isolated reply")
		}
	case <-time.After(time.Second):
		t.Fatal("no response requested")
	}
}

func TestDeskPausedQuestionDoesNotNeedAName(t *testing.T) {
	for _, tc := range []struct {
		name, first, last, status string
		answer                    bool
	}{
		{"short tail", "A", "unknown", "accepted", true},
		{"short onset", "unknown", "A", "accepted", true},
		{"both uncertain", "unknown", "unknown", "accepted", true},
		{"two speakers", "A", "B", "accepted", false},
		{"overlapping", "mixed", "unknown", "accepted", false},
		{"speaker timeout", "A", "", "accepted", false},
		{"number changed", "A", "unknown", "conflict", false},
		{"unchecked", "A", "unknown", "timeout", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, x, p, events := liveSession(t)
			provider := scripted()
			s.split, s.provider = provider, provider
			s.desk = &discussion{tags: true, keepNotes: true, lastTag: "A"}
			s.board = true
			s.history = []model.Message{{Role: "user", Content: "private"}}
			p.end = time.Now().Add(-5 * time.Second)
			p.tag, p.text = tc.first, "小婷，能推荐两种周末适合全家一起做的活动"
			tail := &captionPiece{seg: &segment{voiced: 3200, last: 6399}, end: p.end, tag: tc.last, text: "并说说理由吗？"}
			x.live.pieces = append(x.live.pieces, tail)
			if err := s.finishCaption(x, p.text+tail.text, tc.status); err != nil {
				t.Fatal(err)
			}
			if !tc.answer {
				if s.reply != nil || s.speech != nil {
					t.Fatal("unverified request was not closed safely")
				}
				return
			}
			seen := 0
			for _, e := range *events {
				if e["type"] == inputCompleted {
					if e["speaker"] != "unknown" {
						t.Fatal("attributed the whole question")
					}
					seen++
				}
			}
			if seen != 1 || s.reply == nil || !s.reply.invited || len(s.desk.notes) != 0 || len(s.history) != 1 {
				t.Fatal("expected one isolated answer")
			}
			select {
			case req := <-provider.replies:
				if req.Board || len(req.History) != 1 || req.History[0].Role != "system" {
					t.Fatal("private context or actions available")
				}
			case <-time.After(time.Second):
				t.Fatal("no answer request")
			}
		})
	}
}

func TestDeskPausedQuestionLostStreamEnd(t *testing.T) {
	for _, status := range []string{"accepted", "conflict", "timeout", "busy", "error", "empty", "too_long"} {
		t.Run(status, func(t *testing.T) {
			s, x, p, events := liveSession(t)
			s.desk = &discussion{tags: true}
			s.live = &model.LiveASR{CorrectURL: "http://127.0.0.1/v1/audio/transcriptions"}
			s.provider = s.split
			p.tag, p.text = "A", "小婷，能推荐两种周末活动"
			tail := &captionPiece{seg: &segment{voiced: 3200, last: 6399}, end: time.Now(), tag: "A", text: "并说说理由吗"}
			x.live.pieces = append(x.live.pieces, tail)
			full := p.text + tail.text
			if err := s.snapshot(x, full); err != nil {
				t.Fatal(err)
			}
			if err := s.captionResult(&captionResult{turn: x.live, piece: p, final: true, err: context.Canceled}); err != nil {
				t.Fatal(err)
			}
			if s.speech != x || x.draft != full || !p.final || s.reply != nil {
				t.Fatal("lost second part or committed a draft")
			}
			if err := s.finishCaption(x, full, status); err != nil {
				t.Fatal(err)
			}
			if status == "accepted" {
				if s.reply == nil || !s.reply.invited {
					t.Fatal("requires isolated answer after correction")
				}
				return
			}
			if s.reply != nil || s.speech != nil {
				t.Fatal("advanced unverified stream")
			}
			for _, e := range *events {
				if e["type"] == inputCompleted || e["type"] == "turn.committed" {
					t.Fatal("committed a draft")
				}
			}
		})
	}
}

func TestDeskMixedCannotSpliceOrChangePolicy(t *testing.T) {
	for _, tc := range []struct {
		name, text, status string
		listening, split   bool
	}{
		{"spliced", "请问，你能为我做些什么？", "accepted", false, true},
		{"quoted", "他说你能为我做些什么？", "accepted", false, false},
		{"conflict", "请问，你能为我做些什么？", "conflict", false, false},
		{"stop", "停止", "accepted", false, false},
		{"listen", "小婷你先听我们讨论", "accepted", false, false},
		{"suspend", "小婷，你能为我做些什么？", "accepted", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, x, p, _ := liveSession(t)
			s.desk = &discussion{tags: true}
			s.provider = s.split
			if tc.listening {
				s.policy = "listen_only"
			}
			original := s.policy
			p.tag = "mixed"
			if tc.split {
				p.tag = "A"
				x.live.pieces = append(x.live.pieces, &captionPiece{seg: &segment{voiced: 3200, last: 6399}, tag: "B", end: p.end})
			}
			if err := s.finishCaption(x, tc.text, tc.status); err != nil {
				t.Fatal(err)
			}
			if s.policy != original || s.reply != nil || s.speech != nil {
				t.Fatal("mixed control, background, or distinct pieces escalated")
			}
		})
	}
}

func TestOwnNameStaysLocal(t *testing.T) {
	for _, tag := range []string{"A", "unknown"} {
		s, requests, events := deskFixture(t, true)
		s.desk.localName = true
		s.board = true
		deskSay(t, s, tag, "小婷，你知道我叫什么吗？")
		r := s.reply
		if r == nil || r.ids["purpose"] != "local_name" || r.ids["speaker"] != tag || len(requests) != 0 || len(s.history) != 0 || len(s.desk.notes) != 0 {
			t.Fatal("expected anonymous local response only")
		}
		n := func(i int) json.Number { return json.Number(fmt.Sprint(i)) }
		start := fields{"response_id": r.ids["response_id"], "epoch": n(int(r.epoch)), "item_id": r.ids["item_id"], "local_samples": n(48000)}
		if err := s.control("playback.started", start); err != nil || r.sentSamples != 48000 || r.pending == nil {
			t.Fatal("local playback", err)
		}
		start["local_samples"] = n(240)
		if err := s.control("playback.started", start); err != nil || r.sentSamples != 48000 {
			t.Fatal("duplicate changed playout length")
		}
		start["ack_seq"], start["played_ms"], start["position_ms"], start["reason"] = n(1), n(2000), n(2000), "done"
		if err := s.playbackProgress(start, true); err != nil || s.reply != nil || len(s.history) != 0 {
			t.Fatal("bad local completion", err)
		}
		for _, e := range *events {
			if e["type"] == "response.output_audio_transcript.delta" || e["type"] == "response.board.display" {
				t.Fatal("unexpected remote output")
			}
		}
	}
}
func TestOwnNameDoesNotGrantFloor(t *testing.T) {
	for _, tc := range []struct {
		policy string
		strict bool
		text   string
	}{
		{"listen_only", false, "小婷，你知道我叫什么吗？"},
		{"listen_only", true, "小婷，我叫什么？"},
		{"normal", false, "她问小婷我叫什么"},
		{"normal", false, "“小婷你知道我叫什么吗”"},
	} {
		s, _, _ := deskFixture(t, true)
		s.desk.localName, s.desk.strict, s.policy = true, tc.strict, tc.policy
		deskSay(t, s, "A", tc.text)
		if s.reply != nil || s.policy != tc.policy {
			t.Fatal("uninvited name playback")
		}
	}
}

func TestDesktopWelcomeDuringOpeningSound(t *testing.T) {
	for _, tc := range []struct {
		name, first, last, checked, tag string
		welcome                         bool
	}{
		{"untranscribed tap", "", "", "", "unknown", true},
		{"greeting after empty piece", "", "你好", "你好。", "unknown", true},
		{"quote", "", "你好", "“你好”", "unknown", false},
		{"other conversation", "他跟我说", "你好", "他跟我说你好。", "unknown", false},
		{"spliced", "你", "好", "你好。", "unknown", false},
		{"mixed", "", "你好", "你好。", "mixed", false},
		{"correction only", "", "天气", "你好。", "unknown", false},
		{"listen", "", "小婷你先听", "小婷，你先听。", "unknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, x, p, events := liveSession(t)
			q := &followCandidate{question: "你好，我是小婷。", stop: func() {}}
			s.desk = &discussion{tags: true, greeting: q}
			p.tag = "unknown"
			p.seg.voiced = 4 * 320
			u := update{question: q, prepared: &model.Result{Audio: make([]byte, 960)}}
			if err := s.apply(u); err != nil || s.reply != nil {
				t.Fatal("greeted over an open microphone turn", err)
			}
			if tc.last == "" {
				if err := s.captionResult(&captionResult{turn: x.live, piece: p, final: true}); err != nil {
					t.Fatal(err)
				}
			} else {
				p.final, p.text = true, tc.first
				tail := &captionPiece{seg: &segment{voiced: 9920}, tag: tc.tag, text: tc.last, final: true}
				x.live.pieces = append(x.live.pieces, tail)
				x.draft = p.text + tail.text
				if err := s.finishCaption(x, tc.checked, "accepted"); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.apply(u); err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, m := range *events {
				if m["type"] == "response.created" {
					if m["purpose"] != "greeting" {
						t.Fatal("business action from ambiguous speech")
					}
					count++
				}
			}
			if (count == 1) != tc.welcome || count > 1 || s.desk.greeting != nil || len(s.history) != 0 {
				t.Fatal("unexpected greeting or retained identity", count)
			}
		})
	}
}

func TestDeskUnreadyWelcomeCannotSwallowGreeting(t *testing.T) {
	s, _, _ := deskFixture(t, false)
	q := &followCandidate{question: "你好，我是小婷。", stop: func() {}}
	s.desk.greeting = q
	s.provider = s.split
	x := s.candidate()
	x.draft = "你好"
	p := &captionPiece{seg: &segment{voiced: 9920}, tag: "unknown", text: x.draft, final: true}
	x.live = &captionTurn{stop: func() {}, pieces: []*captionPiece{p}, metrics: fields{}}
	if err := s.finishCaption(x, "你好。", "accepted"); err != nil {
		t.Fatal(err)
	}
	if s.desk.greeting != nil || s.reply == nil {
		t.Fatal("pending welcome swallowed a greeting")
	}
	if err := s.apply(update{question: q, fields: failure("tts", "unavailable")}); err != nil {
		t.Fatal(err)
	}
	select {
	case u := <-s.updates:
		if err := s.apply(u); err != nil || s.reply == nil || s.reply.ids["purpose"] == "greeting" {
			t.Fatal("lost ordinary answer after stale welcome failure", err)
		}
	case <-time.After(time.Second):
		t.Fatal("missing floor decision")
	}
}

func TestInterruptedTranscriptFollowsCheckedSpeech(t *testing.T) {
	for _, tc := range []struct{ prev, stream, checked, want string }{
		{"请给我讲个人物故事。", "换成讲先生的故事", "换成蒋先生的故事。", "换成蒋先生的故事。"},
		{"请讲一家人的故事。", "请改成讲阿姨的故事", "请改成蒋阿姨的故事。", "请改成蒋阿姨的故事。"},
		{"请介绍一下同事。", "换成讲经理", "换成蒋经理。", "换成蒋经理。"},
		{"请讲人生故事。", "请介绍讲老师", "请介绍蒋老师。", "请介绍蒋老师。"},
		{"请讲人生故事。", "改成讲秋天", "改成讲冬天。", "改成讲冬天。"},
		{"请讲人生故事。", "换成讲旅行", "换成蒋旅程。", "换成蒋旅程。"},
	} {
		t.Run(tc.stream, func(t *testing.T) {
			s, x, p, events := liveSession(t)
			s.desk = &discussion{}
			s.workspace = true
			s.split = captureScope{}
			s.history = []model.Message{{Role: "user", Content: tc.prev, TurnID: "prior"}}
			s.reply = &reply{ids: fields{"epoch": 1, "turn_id": "prior"}, started: true, sentSamples: 96000, userFinal: true, stop: func() {}}
			x.overlap = s.reply
			for _, text := range []string{string([]rune(tc.stream)[:len([]rune(tc.stream))-2]), tc.stream} {
				if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: text}); err != nil {
					t.Fatal(err)
				}
			}
			p.final = true
			s.reply = nil
			now := time.Now()
			job := &checkJob{started: now, deadline: now.Add(time.Second), revision: x.revision}
			x.live.checking = job
			if err := s.captionResult(&captionResult{turn: x.live, check: job, text: tc.checked}); err != nil {
				t.Fatal(err)
			}
			var final string
			for _, e := range *events {
				if e["type"] == inputCompleted {
					final = e["text"].(string)
				}
			}
			if strings.Contains(tc.stream, "成讲") && strings.Contains(tc.checked, "成蒋") {
				if s.reply == nil || s.reply.scope == nil || !s.reply.scope.RepairOnly || s.reply.scope.Allow || s.reply.scope.Tasks || s.reply.scope.Read != nil {
					t.Error("two complete competing transcriptions should permit speech only")
				}
			}
			if final != tc.want {
				t.Errorf("wrong final %q, want %q", final, tc.want)
			}
		})
	}
}

func TestSpeechRepairStaysWithNormalReply(t *testing.T) {
	s, _, _ := deskFixture(t, false)
	s.workspace = true
	s.split = captureScope{}
	transcript := &model.Transcript{Text: "换成蒋小猫。", Alternative: "换成讲小猫", Metrics: fields{"asr_correction": "accepted"}}
	for _, r := range []*reply{{}, {invited: true}} {
		scope := s.scopeFor(r, transcript)
		if scope.RepairOnly == r.invited || scope.Allow || scope.Tasks || scope.Read != nil {
			t.Fatalf("invited=%v scope=%+v", r.invited, scope)
		}
	}
	s.desk.strict = true
	if s.scopeFor(&reply{}, transcript).RepairOnly {
		t.Fatal("strict session allowed a second model completion")
	}
}
