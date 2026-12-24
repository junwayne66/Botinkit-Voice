package session

import (
	"strings"
	"testing"
	"time"
)

func TestSpokenListenRound(t *testing.T) {
	for _, ask := range []string{"小婷，你怎么看？", "小婷，你怎么想？", "小婷，帮我们总结一下。"} {
		t.Run(ask, func(t *testing.T) {
			s, requests, events := deskFixture(t, false)
			prepareArchive(t, s)
			s.desk.saveHistory, s.desk.spokenListen = false, true
			s.board = true
			deskSay(t, s, "unknown", "小婷，开始旁听。")
			if s.policy != "listen_only" || s.reply != nil || !s.desk.temporary || s.desk.record != nil || s.desk.saveHistory {
				t.Fatal("missing silent transient start")
			}
			deskSay(t, s, "A", "我想周六去森林公园。")
			deskSay(t, s, "B", "我建议带上雨伞。")
			for _, text := range []string{"你怎么看？", "请你总结一下。", "他问小婷，你怎么想？", "小婷。", "《小婷你怎么看》", "小婷，你怎么看，先别回答。", "别记错了，咱们周六出发。", "谷歌搜索明天的天气。", "小王也加入讨论。"} {
				deskSay(t, s, "B", text)
				if s.policy != "listen_only" || s.reply != nil || len(requests) > 0 {
					t.Fatal("unexpected speech or release", text)
				}
			}
			deskSay(t, s, "B", ask)
			select {
			case r := <-requests:
				if r.Board || len(r.History) != 2 || !strings.Contains(r.History[1].Content, "森林公园") || !strings.Contains(r.History[1].Content, "雨伞") {
					t.Fatalf("wrong discussion %v", r.History)
				}
			case <-time.After(time.Second):
				t.Fatal("no opinion")
			}
			if s.reply == nil || !s.reply.invited || s.policy != "listen_only" {
				t.Fatal("not one shot")
			}
			if err := s.cancel(); err != nil {
				t.Fatal(err)
			}
			deskSay(t, s, "B", "我赞成。")
			deskSay(t, s, "A", "小婷，结束旁听。")
			if s.policy != "normal" || s.reply != nil || len(s.desk.notes) > 0 || s.desk.temporary || s.desk.keepNotes {
				t.Fatal("did not release transient notes")
			}
			n := 0
			for _, e := range *events {
				if e["type"] == "response.created" {
					n++
				}
			}
			if s.desk.record != nil || len(readHistory(t, s)) != 0 {
				t.Fatal("automatic meeting history")
			}
			if n != 1 {
				t.Fatalf("expected one reply, got %d", n)
			}
			deskSay(t, s, "A", "只听不说。")
			deskSay(t, s, "B", "我想周日去爬山。")
			if len(s.desk.notes) > 0 {
				t.Fatal("reused prior voice grant")
			}
		})
	}
}

func TestSpokenListenGrantBoundaries(t *testing.T) {
	for _, text := range []string{"先听一会。", "小停，开始旁听。", "小婷，你先别说话。", "他说小婷开始旁听。", "《小婷，开始旁听》", "如果我说小婷开始旁听呢？", "小婷，不要开始旁听。", "小婷，开始旁听，别记。"} {
		s, _, _ := deskFixture(t, false)
		s.desk.timeline, s.desk.spokenListen = true, true
		deskSay(t, s, "A", text)
		if s.desk.temporary {
			t.Error("granted on", text)
		}
	}
	for _, end := range []string{"withdraw", "forget", "disconnect"} {
		s, _, _ := deskFixture(t, false)
		s.desk.timeline, s.desk.spokenListen = true, true
		deskSay(t, s, "A", "小婷，开始旁听")
		deskSay(t, s, "A", "我想去海边")
		if len(s.desk.notes) != 1 {
			t.Fatal("no context")
		}
		switch end {
		case "withdraw":
			if err := s.withdrawDiscussion(); err != nil {
				t.Fatal(err)
			}
		case "forget":
			deskSay(t, s, "A", "别记了")
		case "disconnect":
			s.finish(nil)
		}
		if end != "disconnect" {
			deskSay(t, s, "", "小婷，开始旁听")
		}
		if s.desk.temporary || len(s.desk.notes) != 0 {
			t.Fatal("grant survived", end)
		}
	}
}

func TestClosingVoiceDiscussionStopsAnInvitation(t *testing.T) {
	s, requests, _ := deskFixture(t, false)
	s.desk.timeline, s.desk.spokenListen = true, true
	deskSay(t, s, "A", "小婷，开始旁听。")
	deskSay(t, s, "B", "我建议去森林公园。")
	deskSay(t, s, "A", "小婷，你怎么看？")
	select {
	case <-requests:
	case <-time.After(time.Second):
		t.Fatal("no invitation")
	}
	deskSay(t, s, "A", "小婷，结束旁听。")
	if s.reply != nil || s.policy != "normal" || s.desk.temporary || len(s.desk.notes)+len(s.history) != 0 {
		t.Fatal("old discussion still active")
	}
	deskSay(t, s, "A", "小婷，开始旁听。")
	if err := s.withdrawDiscussion(); err != nil {
		t.Fatal(err)
	}
	deskSay(t, s, "", "请你总结一下。")
	if s.reply != nil || s.policy != "listen_only" || s.desk.temporary {
		t.Fatal("withdrawal relaxed the invitation rule")
	}
}

func TestMixedStartCanSilenceButCannotGrant(t *testing.T) {
	s, _, _ := deskFixture(t, false)
	s.desk.timeline, s.desk.spokenListen = true, true
	deskSay(t, s, "mixed", "小婷，开始旁听。")
	deskSay(t, s, "A", "我想去森林公园。")
	if s.reply != nil || s.policy != "listen_only" || s.desk.temporary || s.desk.record != nil || len(s.desk.notes) > 0 {
		t.Fatal("unresolved speech should only request silence")
	}
	deskSay(t, s, "A", "小婷，开始旁听。")
	deskSay(t, s, "B", "我提议去博物馆。")
	deskSay(t, s, "mixed", "小婷，你怎么想？")
	if s.reply != nil || !s.desk.temporary || len(s.desk.notes) != 1 || strings.Contains(s.desk.notes[0].Text, "公园") {
		t.Fatal("joined speakers or retroactively included a previous statement")
	}
}

func TestExitSpokenDiscussion(t *testing.T) {
	for _, release := range []string{"小婷，退出旁听。", "小婷，你不用旁听了。", "小婷，别只听了。", "小婷，解除静默。", "小婷，加入我们的讨论。", "小婷，接下来咱们一起讨论吧。", "恢复正常对话。", "小婷，结束旁听，说说你的看法。"} {
		t.Run(release, func(t *testing.T) {
			s, _, _ := deskFixture(t, false)
			s.desk.timeline, s.desk.spokenListen = true, true
			deskSay(t, s, "A", "小婷，开始旁听。")
			deskSay(t, s, "A", "我想去博物馆。")
			for _, line := range []string{"小王也加入讨论。", "他说小婷结束旁听。", "小婷，先别结束旁听。", "你们接下来一起讨论吧。", "小婷，不要加入我们的讨论。", "等我说恢复正常对话再说。"} {
				deskSay(t, s, "A", line)
				if s.policy != "listen_only" || s.reply != nil {
					t.Fatalf("accidental release on %q", line)
				}
			}
			deskSay(t, s, "A", release)
			if s.policy != "normal" || len(s.desk.notes) > 0 || s.desk.temporary {
				t.Fatal("stuck in listening or retained notes")
			}
		})
	}
}

func TestVoiceNegotiationIsNotConsent(t *testing.T) {
	for _, opt := range []any{"absent", false, nil} {
		legacy := opt != "absent"
		s, _, events := deskFixture(t, false)
		prepareArchive(t, s)
		s.cid, s.desk, s.speech = "", nil, nil
		s.voices = []string{"alloy"}
		start := fields{"trigger": "call", "conversation_id": desktopID, "input_snapshots_v1": true, "input_vad_v1": true, "speaker_segments_v1": true, "speaker_timeline_v1": true, "spoken_listen_v1": true}
		if legacy {
			start["discussion_consent"] = opt
		}
		if err := s.control("conversation.start", start); err != nil {
			t.Fatal(err)
		}
		if s.desk.spokenListen == legacy || s.desk.temporary || s.desk.keepNotes || s.desk.tags || s.desk.saveHistory {
			t.Fatal("implicit consent or incompatible negotiation")
		}
		for _, event := range *events {
			if event["type"] == "conversation.started" && event["spoken_listen_v1"] != !legacy {
				t.Fatal("bad negotiated capability")
			}
		}
		deskSay(t, s, "", "小婷，开始旁听。")
		deskSay(t, s, "", "我提议周末去公园。")
		if s.desk.temporary == legacy || (len(s.desk.notes) == 0) != legacy {
			t.Fatal("unexpected request scope")
		}
		s.finish(nil)
		if len(readHistory(t, s)) != 0 || len(s.desk.notes) != 0 || s.desk.temporary {
			t.Fatal("automatic retention")
		}
	}
}

func TestSpokenExitDuringInvitation(t *testing.T) {
	s, requests, _ := deskFixture(t, false)
	s.desk.timeline, s.desk.spokenListen = true, true
	deskSay(t, s, "A", "小婷，开始旁听。")
	deskSay(t, s, "B", "我建议去公园。")
	deskSay(t, s, "A", "小婷，你怎么看？")
	select {
	case <-requests:
	case <-time.After(time.Second):
		t.Fatal("no invitation")
	}
	deskSay(t, s, "A", "小婷，结束旁听，说说你的看法。")
	if s.policy != "normal" || s.desk.temporary || len(s.desk.notes) != 0 || s.reply != nil {
		t.Fatal("late invitation kept playing or held the room")
	}
}

func TestSpokenExitTwoPassName(t *testing.T) {
	for _, tc := range []struct {
		first, last string
		exit        bool
	}{
		{"小婷结束旁听", "小停，结束旁听。", true},
		{"小婷结束旁听", "小停，别结束旁听。", false},
		{"小婷结束旁听", "他说小停结束旁听。", false},
		{"小婷结束旁听", "“小停，结束旁听。”", false},
		{"小王结束旁听", "小停，结束旁听。", false},
		{"小婷你怎么看", "小停，你怎么看？", false},
	} {
		s, _, _ := deskFixture(t, false)
		s.desk.timeline, s.desk.spokenListen = true, true
		deskSay(t, s, "A", "小婷，开始旁听。")
		deskSay(t, s, "B", "我建议去森林公园。")
		x := s.candidate()
		x.draft = tc.first
		p := &captionPiece{seg: &segment{last: 63999, voiced: 48000}, end: time.Now(), tag: "unknown", text: tc.first, final: true}
		x.live = &captionTurn{ctx: s.ctx, stop: func() {}, pieces: []*captionPiece{p}, metrics: fields{}}
		if err := s.finishCaption(x, tc.last, "accepted"); err != nil {
			t.Fatal(err)
		}
		if s.reply != nil || (s.policy == "normal") != tc.exit || (len(s.desk.notes) == 0) != tc.exit || s.desk.temporary == tc.exit {
			t.Errorf("unintended effect %q -> %q: %s", tc.first, tc.last, s.policy)
		}
	}
}

func TestDiscussionGroupingFollowsConsent(t *testing.T) {
	for _, entry := range []string{"voice", "button"} {
		t.Run(entry, func(t *testing.T) {
			s, req, events := deskFixture(t, false)
			d := s.desk
			d.tags, d.timeline, d.spokenListen, d.control, d.groups = false, true, true, true, true
			deskSay(t, s, "", "小田开始旁听。")
			if s.policy != "listen_only" || d.grouping() || d.temporary || s.reply != nil {
				t.Fatal("uncertain name escalated")
			}
			deskSay(t, s, "", "开场先去银行。")
			if len(d.notes) > 0 {
				t.Fatal("retroactive consent")
			}
			scope := d.scope
			if entry == "voice" {
				deskSay(t, s, "", "请小婷开始旁听。")
			} else {
				s.capture.lead = make([]byte, 640)
				if err := s.control("discussion.set", fields{"action": "start", "consent": true}); err != nil {
					t.Fatal(err)
				}
				if s.capture.lead != nil {
					t.Fatal("crossed boundary")
				}
			}
			if !d.grouping() || !d.temporary || d.scope != scope+1 || d.members != nil || d.record != nil {
				t.Fatalf("room never opened: %+v", d)
			}
			e := (*events)[len(*events)-1]
			if e["type"] != "conversation.response_policy" || e["room_groups_active"] != true || e["in_call_context_v1"] != true {
				t.Fatal(e)
			}
			deskSay(t, s, "A", "我们去公园。")
			deskSay(t, s, "B", "我想在家看书。")
			if len(d.notes) != 2 || d.notes[0].Speaker != "A" || d.notes[1].Speaker != "B" || len(req) != 0 {
				t.Fatal("no independent contributions")
			}
			if err := s.control("discussion.set", fields{"action": "end"}); err != nil {
				t.Fatal(err)
			}
			if d.grouping() || s.policy != "normal" || d.temporary || len(d.notes) > 0 || d.scope != scope+2 {
				t.Fatal("room outlived exit")
			}
			if err := s.control("discussion.set", fields{"action": "start"}); err == nil || d.temporary {
				t.Fatal("missing consent")
			}
			if err := s.withdrawDiscussion(); err != nil {
				t.Fatal(err)
			}
			if err := s.control("discussion.set", fields{"action": "start", "consent": true}); err != nil || d.temporary || d.grouping() {
				t.Fatal("withdrawn room reopened", err)
			}
		})
	}
}

func TestAddressNeedsCorroboration(t *testing.T) {
	for _, tc := range []struct {
		first, final, tag, status string
		want                      bool
	}{
		{"小婷开始旁听", "小亭，开始旁听。", "unknown", "accepted", true},
		{"小婷开始旁听", "孝亭开始旁听。", "unknown", "accepted", true},
		{"小婷开始旁听", "校庭开始旁听。", "unknown", "accepted", true},
		{"小田开始旁听", "校庭开始旁听。", "unknown", "accepted", false},
		{"小婷开始旁听", "小田开始旁听。", "unknown", "accepted", false},
		{"小婷进入旁听", "小停，进入旁听。", "A", "accepted", true},
		{"小天进入旁听", "小亭，进入旁听。", "A", "accepted", false},
		{"小婷进入旁听", "小田，进入旁听。", "A", "accepted", false},
		{"小婷进入旁听", "小亭，进入旁听。", "mixed", "accepted", false},
		{"小婷开始旁听", "小亭，开始旁听。", "A", "conflict", false},
		{"小婷开始旁听", "“小亭，开始旁听。”", "A", "accepted", false},
		{"小婷不要开始旁听", "小亭，开始旁听。", "A", "accepted", false},
	} {
		s, _, _ := deskFixture(t, false)
		s.desk.tags, s.desk.timeline, s.desk.spokenListen, s.desk.control, s.desk.groups = false, true, true, true, true
		x := s.candidate()
		x.draft = tc.first
		p := &captionPiece{seg: &segment{last: 63999, voiced: 48000}, end: time.Now(), tag: tc.tag, text: tc.first, final: true}
		x.live = &captionTurn{ctx: s.ctx, stop: func() {}, pieces: []*captionPiece{p}, metrics: fields{}}
		if err := s.finishCaption(x, tc.final, tc.status); err != nil {
			t.Fatal(err)
		}
		if s.desk.temporary != tc.want || s.desk.grouping() != tc.want {
			t.Errorf("wrong approval on %q -> %q", tc.first, tc.final)
		}
	}
}

func TestDiscussionRosterWithdrawal(t *testing.T) {
	s, _, events := deskFixture(t, true)
	d := s.desk
	d.timeline, d.spokenListen, d.groups, d.control = true, true, true, true
	deskSay(t, s, "A", "小婷，开始旁听")
	deskSay(t, s, "A", "先别记，清掉刚才的讨论")
	last := (*events)[len(*events)-1]
	if !d.tags || d.temporary || last["context_withdrawn"] != true || last["withdrawn"] == true {
		t.Fatalf("forgetting notes must not revoke a separate roster: %v", last)
	}
	if err := s.control("discussion.withdraw", fields{}); err != nil {
		t.Fatal(err)
	}
	last = (*events)[len(*events)-1]
	if d.grouping() || d.members != nil || last["withdrawn"] != true || last["room_groups_active"] != false {
		t.Fatalf("full withdrawal left a speaker scope: %v", last)
	}
}
