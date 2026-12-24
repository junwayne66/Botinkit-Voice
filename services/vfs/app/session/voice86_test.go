package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/intent"
)

// Use the real two-pass completion handler, including the job's revision guard.
func checkedVoice(t *testing.T, s *session, zip, corrected string) *speech {
	t.Helper()
	x := s.candidate()
	x.overlap = s.reply
	x.draft = zip
	x.revision++
	ctx, stop := context.WithCancel(s.ctx)
	chk := &checkJob{stop: func() {}, started: time.Now(), deadline: time.Now().Add(time.Second), revision: x.revision}
	piece := &captionPiece{seg: &segment{voiced: 3200, last: 3199}, text: zip, final: true}
	x.live = &captionTurn{ctx: ctx, stop: stop, pieces: []*captionPiece{piece}, checking: chk, metrics: fields{}}
	if err := s.apply(update{caption: &captionResult{turn: x.live, check: chk, text: corrected}}); err != nil {
		t.Fatal(err)
	}
	return x
}

func TestVoice86StableStory(t *testing.T) {
	s, f, _, ev := policyTestSession(t)
	policyBegin(t, s, true)
	parsed := make(chan IntentInput, 2)
	s.intent.options.Joint = func(ctx context.Context, in IntentInput) (intent.VoiceDecision, error) {
		parsed <- in
		return intent.VoiceTalk, nil
	}
	x := checkedVoice(t, s, "请讲个小刺猬的故事", "请讲一个小刺猬的故事。")
	if x.follow != nil || countPolicyEvent(*ev, inputCompleted) != 0 {
		t.Fatal("premature commit")
	}
	policyUpdate(t, s)
	policyUpdate(t, s)
	if len(parsed) != 1 || len(f.parse) != 0 || len(f.answer) != 1 || countPolicyEvent(*ev, "turn.committed") != 1 ||
		countPolicyEvent(*ev, inputCompleted) != 1 {
		t.Fatal("joint parse/answer count", *ev)
	}
	if got := (<-f.answer).Input; got != "请讲一个小刺猬的故事。" {
		t.Fatal(got)
	}
}

func TestVoice86DisputesStayUncommitted(t *testing.T) {
	for _, pair := range [][2]string{{"三点", "四点"}, {"请讲一个故事", "请讲两个故事"}, {"讲个故事", "不要讲一个故事"}, {"可以说了", "先听"}, {"一加一", "一加二"}, {"别发", "发"}, {"我要去", "我要去"}} {
		s, f, _, events := policyTestSession(t)
		policyBegin(t, s, true)
		s.intent.options.Joint = func(ctx context.Context, in IntentInput) (intent.VoiceDecision, error) { return intent.VoiceTalk, nil }
		x := checkedVoice(t, s, pair[0], pair[1])
		for i := 0; i < 265; i++ {
			if err := s.receive(packet{websocket.BinaryMessage, uplink(1, s.capture.seq, s.capture.ts, 0)}); err != nil {
				t.Fatal(err)
			}
		}
		if x.live.routing != nil || x.follow != nil || len(f.answer) != 0 || countPolicyEvent(*events, inputCompleted) > 0 {
			t.Fatal(pair, *events)
		}
	}
}

func TestVoice86NoPromotion(t *testing.T) {
	for _, reason := range []string{"ignore", "record", "unavailable", "wait", "error", "revoked", "superseded", "epoch", "duplicate"} {
		t.Run(reason, func(t *testing.T) {
			s, f, reg, events := policyTestSession(t)
			policyBegin(t, s, true)
			end := make(chan struct{})
			s.intent.options.Joint = func(ctx context.Context, in IntentInput) (intent.VoiceDecision, error) {
				defer close(end)
				switch reason {
				case "ignore":
					return intent.VoiceIgnore, nil
				case "record":
					return intent.VoicePrivate, nil
				case "unavailable":
					return intent.VoiceUnsupported, nil
				case "wait":
					return intent.VoiceWait, nil
				case "error":
					return intent.VoiceTalk, context.DeadlineExceeded
				default:
					return intent.VoiceTalk, nil
				}
			}
			x := checkedVoice(t, s, "合成请求", "合成请求")
			<-end
			pending := <-s.updates
			switch reason {
			case "revoked":
				if !reg.Revoke("test-call", 4) {
					t.Fatal("revoke")
				}
			case "superseded":
				// The same turn started speaking again. Its old candidate has no claim.
				if err := s.receive(packet{websocket.BinaryMessage, uplink(1, s.capture.seq, s.capture.ts, 900)}); err != nil {
					t.Fatal(err)
				}
			case "epoch":
				policyControl(t, s, "input_audio.started", fields{"epoch": json.Number("2"), "first_ts": json.Number("0")})
			}
			for i := 0; i < 2; i++ {
				if err := s.apply(pending); err != nil {
					t.Fatal(err)
				}
			}
			expected := 0
			if reason == "duplicate" {
				expected = 1
				policyUpdate(t, s)
			}
			if reason == "wait" && (s.speech != x || x.follow != nil || x.draft != "合成请求") {
				t.Fatal("lost draft or unsolicited prompt")
			}
			if len(f.parse) != 0 || len(f.answer) != expected || countPolicyEvent(*events, inputCompleted) != expected || countPolicyEvent(*events, "turn.committed") != expected {
				t.Fatal(reason, *events)
			}
		})
	}
}
func TestVoice86NoGateOnOversizeOrListen(t *testing.T) {
	s, f, _, events := policyTestSession(t)
	policyBegin(t, s, true)
	calls := make(chan bool, 3)
	s.intent.options.Joint = func(ctx context.Context, in IntentInput) (intent.VoiceDecision, error) {
		calls <- true
		return intent.VoiceTalk, nil
	}
	// JSON escaping can exceed 4096 even with a transcript below the byte limit.
	checkedVoice(t, s, "测试", strings.Repeat("<", 900))
	if countPolicyEvent(*events, "error") != 1 || s.speech != nil {
		t.Fatal("oversized candidate admitted", *events)
	}
	checkedVoice(t, s, "测试", strings.Repeat("提示<", 380))
	if countPolicyEvent(*events, "error") != 2 || s.speech != nil {
		t.Fatal("oversized UTF-8 candidate admitted")
	}
	checkedVoice(t, s, "你先听", "你先听")
	checkedVoice(t, s, "请讲个故事", "请讲一个故事")
	policyUpdate(t, s)
	if s.policy != "listen_only" || len(calls) > 0 || len(f.answer) > 0 || countPolicyEvent(*events, "response.created") > 0 {
		t.Fatal("listen leak", *events)
	}
}

func TestVoice86StoryClassifier(t *testing.T) {
	// Real synthetic speech produced a truncated Zipformer prefix and
	// homophones. A classifier is optional here, a quantity is not.
	for _, tc := range []struct {
		draft, check string
		allow        bool
	}{
		{"我这故事", "讲一个小刺猬的故事。", false},
		{"故事", "讲一个小猫的故事。", false},
		{"这个故事", "讲一个关于火箭的故事。", false},
		{"请讲个小字维的故事", "请讲一个小刺猬的故事。", true},
		{"请讲一个小自维的故事", "请讲个小刺猬的故事。", true},
		{"请讲一个故事", "请讲两个故事", false},
		{"故事", "到四位的故事。", false},
		{"不要讲故事", "讲一个故事。", false},
		{"只听我讲故事", "讲一个故事。", false},
		{"请讲一个故事", "取消故事", false},
		{"先别发", "讲一个故事。", false},
		{"我来讲个故事", "讲一个故事。", false},
		{"他说讲个故事", "请讲一个故事。", false},
		{"别人要我讲故事", "请讲一个故事。", false},
		{"先听我讲个故事", "请讲一个故事。", false},
		{"等等再讲个故事", "讲一个故事。", false},
		{"帮我发送故事", "讲一个故事。", false},
		{"我正讲故事", "讲一个故事。", false},
		{"三点提醒我讲故事", "讲一个故事。", false},
		{"讲故事", "请讲一个三点出发的故事", false},
		{"请讲一个故事", "另发给他个故事", false},
		{"请讲个故事", "她说“请讲一个故事”", false},
		{"讲一个故事", "改成两个故事", false},
		{"一个苹果", "苹果", false},
	} {
		s, f, _, ev := policyTestSession(t)
		policyBegin(t, s, true)
		s.intent.options.Joint = func(context.Context, IntentInput) (intent.VoiceDecision, error) { return intent.VoiceTalk, nil }
		x := checkedVoice(t, s, tc.draft, tc.check)
		if (x.live.routing != nil) != tc.allow {
			t.Errorf("%s -> %s: admitted=%v", tc.draft, tc.check, x.live.routing != nil)
			continue
		}
		if tc.allow {
			policyUpdate(t, s)
			policyUpdate(t, s)
			if len(f.answer) != 1 || (<-f.answer).Input != tc.check || countPolicyEvent(*ev, "turn.committed") != 1 {
				t.Error("wrong answer source or commit count")
			}
		} else if len(f.answer) > 0 || countPolicyEvent(*ev, inputCompleted) != 0 {
			t.Error("promoted dispute")
		}
	}
}

func TestVoice86OversizeCheckKeepsOnlyZip(t *testing.T) {
	s, f, _, _ := policyTestSession(t)
	policyBegin(t, s, true)
	s.intent.options.Joint = func(context.Context, IntentInput) (intent.VoiceDecision, error) { return intent.VoiceTalk, nil }
	checkedVoice(t, s, "请介绍潮汐。", strings.Repeat("提", 1370))
	policyUpdate(t, s)
	policyUpdate(t, s)
	if len(f.answer) != 1 || (<-f.answer).Input != "请介绍潮汐。" {
		t.Fatal("invalid correction displaced stream")
	}
}

func TestVoice86PlayingThroughCaptureGap(t *testing.T) {
	for _, stop := range []string{"hangup", "cancel", "revoked", "clear", "mute", "unrelated_epoch"} {
		t.Run(stop, func(t *testing.T) {
			s, f, reg, ev := policyTestSession(t)
			f.audioBytes = 5 * downlinkBytes
			policyBegin(t, s, true)
			s.intent.options.Joint = func(context.Context, IntentInput) (intent.VoiceDecision, error) { return intent.VoiceTalk, nil }
			checkedVoice(t, s, "请讲个小刺猬的故事", "请讲一个小刺猬的故事。")
			for range 3 {
				policyUpdate(t, s)
			}
			r := s.reply
			if r == nil || r.sentSamples == 0 || countPolicyEvent(*ev, "pcm") != 1 {
				t.Fatal(*ev)
			}
			// The device declares the discontinuity, then opens a fresh input epoch.
			policyControl(t, s, "input_audio.gap", fields{"epoch": json.Number("1"), "reason": "congestion", "missing_samples": "unknown"})
			if s.capture != nil || s.speech != nil || r != s.reply {
				t.Fatal("gap affected approved playback", *ev)
			}
			policyControl(t, s, "input_audio.started", fields{"epoch": json.Number("2"), "first_ts": json.Number("0"), "reason": "restart"})
			if s.capture == nil || s.capture.epoch != 2 || s.capture.ts != 0 || len(s.capture.buf) != 0 || r != s.reply {
				t.Fatal("restart affected approved playback", *ev)
			}
			policyUpdate(t, s)
			if countPolicyEvent(*ev, "pcm") != 2 || len(f.answer) != 1 || countPolicyEvent(*ev, "response.created") != 1 {
				t.Fatal(*ev)
			}
			switch stop {
			case "revoked":
				if !reg.Revoke("test-call", 4) {
					t.Fatal("revoke")
				}
				policyUpdate(t, s)
			case "cancel":
				policyControl(t, s, "response.cancel", fields{"response_id": r.ids["response_id"], "epoch": json.Number("1")})
			case "clear":
				policyControl(t, s, "input_audio_buffer.clear", fields{"epoch": json.Number("2")})
			case "mute":
				policyControl(t, s, "input_audio_mute.commit", nil)
			case "unrelated_epoch":
				policyControl(t, s, "input_audio.started", fields{"epoch": json.Number("3"), "first_ts": json.Number("0")})
			case "hangup":
				policyControl(t, s, "conversation.end", nil)
			}
			if s.reply != nil || countPolicyEvent(*ev, "output_audio_buffer.clear") != 1 || countPolicyEvent(*ev, "response.done") != 1 || countPolicyEvent(*ev, "pcm") != 2 {
				t.Fatal("must stop exactly once", *ev)
			}
		})
	}
}

func TestVoice86GapDiscardsPendingDecision(t *testing.T) {
	s, f, _, ev := policyTestSession(t)
	policyBegin(t, s, true)
	s.intent.options.Joint = func(context.Context, IntentInput) (intent.VoiceDecision, error) { return intent.VoiceTalk, nil }
	checkedVoice(t, s, "请讲个故事", "请讲一个故事")
	var result update
	select {
	case result = <-s.updates:
	case <-time.After(time.Second):
		t.Fatal("missing route result")
	}
	policyControl(t, s, "input_audio.gap", fields{"epoch": json.Number("1"), "reason": "dma_overflow", "missing_samples": "unknown"})
	policyControl(t, s, "input_audio.started", fields{"epoch": json.Number("2"), "first_ts": json.Number("0"), "reason": "restart"})
	if err := s.apply(result); err != nil {
		t.Fatal(err)
	}
	if s.speech != nil || s.intent.active != nil || s.reply != nil || len(f.answer) != 0 || countPolicyEvent(*ev, inputCompleted) != 0 || countPolicyEvent(*ev, "pcm") != 0 {
		t.Fatal("late decision survived gap", *ev)
	}
}
