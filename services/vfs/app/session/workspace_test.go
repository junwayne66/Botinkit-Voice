package session

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"vfs.local/server/app/harness/tasks"
	"vfs.local/server/app/model"
)

func TestTaskConfirmationWhileAssistantSpeaks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(*session)
		accepted bool
	}{
		{"assistant speaking", func(s *session) {}, true},
		{"new user speech", func(s *session) { s.candidate() }, false},
		{"expired", func(s *session) { s.offer.deadline = time.Now().Add(-time.Minute) }, false},
		{"mute", func(s *session) { s.muted = true }, false},
		{"now listening", func(s *session) { s.policy = "listen_only" }, false},
		{"new epoch", func(s *session) { s.origin++ }, false},
		{"withdrawn", func(s *session) { s.clearDecisions() }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, ev := deskFixture(t, false)
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			q, err := tasks.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			s.sid, s.workspace, s.jobs = "test", true, q
			_, r, err := s.startReply(&speech{id: "test-turn", epoch: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			r.scope = &model.Scope{Allow: true, Tasks: true}
			d := tasks.Draft{Kind: "set_timer", Seconds: 30}
			if err := s.apply(update{draft: &d, owner: r}); err != nil {
				t.Fatal(err)
			}
			prompt := (*ev)[len(*ev)-1]
			if prompt["type"] != "task.proposed" || len(q.List()) != 0 {
				t.Fatal("missing preview or premature write")
			}
			m := fields{"turn_id": prompt["turn_id"], "proposal_id": prompt["proposal_id"], "accept": true}
			// Playback is a reply. An overlapping microphone turn is a separate speech.
			r.started, r.sentSamples = true, 24000
			tc.change(s)
			for range 2 {
				if err := s.control("task.confirm", m); err != nil {
					t.Fatal(err)
				}
			}
			records := q.List()
			if tc.accepted {
				if len(records) != 1 || records[0].State != "scheduled" || s.reply != r {
					t.Fatal("no exactly-once acceptance during playback")
				}
			} else if len(records) > 0 {
				t.Fatal("accepted changed offer")
			}
		})
	}
}

func TestSentenceBreakKeepsDecimalFiguresAndLaterSpeech(t *testing.T) {
	p := spokenParts("车票是12.50元。等你确认再买。")
	if len(p) != 2 || p[0] != "车票是12.50元。" || p[1] != "等你确认再买。" {
		t.Fatal(p)
	}
}

// The HTTP boundary is deliberately held back. The actual session loop,
// cancellation and evidence handling run unchanged.
type delayedLookup struct {
	liveFixture
	release chan struct{}
}

func (delayedLookup) Plan(context.Context, model.Request, model.Transcript, model.Scope, model.Publish) (model.Plan, error) {
	panic("not generating speech")
}
func (p delayedLookup) Read(ctx context.Context, name, args string) (string, error) {
	select {
	case <-p.release:
		return "展馆测试结果", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
func TestReadSurvivesSupersessionButCannotSpeakOrOutliveConsent(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		s, _, events := deskFixture(t, false)
		s.workspace = true
		provider := delayedLookup{release: make(chan struct{})}
		s.split = provider
		_, old, err := s.startReply(&speech{id: "old", epoch: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		old.scope = &model.Scope{Allow: true}
		op := &lookup{id: "c", name: "browser_navigate", done: make(chan readResult, 1)}
		if err := s.apply(update{owner: old, lookup: op}); err != nil {
			t.Fatal(err)
		}
		if err := s.yieldPlayback(old); err != nil {
			t.Fatal(err)
		}
		if withdraw {
			if err := s.withdrawDiscussion(); err != nil {
				t.Fatal(err)
			}
		}
		_, next, err := s.startReply(&speech{id: "new", epoch: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		close(provider.release)
		n := len(*events)
		select {
		case u := <-s.updates:
			if err := s.apply(u); err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("no completion")
		}
		if s.reply != next {
			t.Fatal("a lookup replaced new speech")
		}
		if withdraw {
			if len(s.desk.evidence) != 0 || len(*events) != n {
				t.Fatal("revoked result retained")
			}
		} else {
			if len(s.desk.evidence) != 1 || !strings.Contains(s.desk.evidence[0], "测试结果") {
				t.Fatal("missing result")
			}
			if len(*events) != n+1 || (*events)[n]["type"] != "tool.finished" || (*events)[n]["background"] != true || (*events)[n]["response_id"] != nil {
				t.Fatal("completion seized floor")
			}
		}
	}
}
func TestNoTasksOrToolsOnDisputeOrInvitation(t *testing.T) {
	s, _, _ := deskFixture(t, false)
	s.workspace = true
	s.split = delayedLookup{}
	for _, c := range []struct {
		status  string
		invited bool
		policy  string
	}{
		{"conflict", false, "normal"}, {"accepted", true, "normal"}, {"accepted", false, "listen_only"}, {"unverified", false, "normal"},
	} {
		s.policy = c.policy
		q := s.scopeFor(&reply{invited: c.invited}, &model.Transcript{Metrics: fields{"asr_correction": c.status}})
		if q == nil || q.Allow || q.Tasks || q.Read != nil {
			t.Fatal(c)
		}
	}
}

func TestOrdinaryOverlapAtSealTakesOnlyTheCurrentReply(t *testing.T) {
	s, _, events := deskFixture(t, false)
	s.desk.tags = false
	s.live = &model.LiveASR{}
	_, old, err := s.startReply(&speech{id: "original", epoch: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	old.started = true
	old.sentSamples = 48000
	x := s.candidate()
	if err = s.captionFrame(x, &segment{voiced: 32000, last: 31999}); err != nil {
		t.Fatal(err)
	}
	if x.overlap != old {
		t.Fatal("lost playback binding at the microphone onset")
	}
	const question = "明天天气怎么样"
	x.live.metrics = fields{}
	p := x.live.pieces[0]
	if err = s.captionResult(&captionResult{turn: x.live, piece: p, text: question}); err != nil {
		t.Fatal(err)
	}
	if s.reply != old {
		t.Fatal("test did not reach the seal with the old reply")
	}
	if err = s.finishCaption(x, question, "accepted"); err != nil {
		t.Fatal(err)
	}
	if s.reply == nil || s.reply == old {
		t.Fatal("no answer to new question", *events)
	}
	for _, event := range *events {
		if event["type"] == "barge_in.decision" && event["action"] == "stop" && event["response_id"] == old.ids["response_id"] {
			return
		}
	}
	t.Fatal("missing stop for previous reply")
}

func TestTwoSentenceHistoryRequiresFinalRender(t *testing.T) {
	for _, ending := range []string{"done", "interrupt"} {
		s, _, _ := deskFixture(t, false)
		_, r, err := s.startReply(&speech{id: "turn", epoch: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.started, r.userFinal = true, true
		r.firstPart, r.firstEnd, r.sentSamples = "第一句。", 12000, 24000
		complete := r.firstPart + "第二句。"
		r.pending = &playback{answer: complete, samples: 24000}
		ack := fields{"response_id": r.ids["response_id"], "item_id": r.ids["item_id"], "epoch": json.Number(fmt.Sprint(r.epoch)), "ack_seq": json.Number("0"), "position_ms": json.Number("500"), "played_ms": json.Number("500"), "rendered_samples": json.Number("12000"), "method": "native_render"}
		if err = s.playbackProgress(ack, false); err != nil || len(s.history) != 0 {
			t.Fatal("nonfinal cursor wrote history", err, s.history)
		}
		ack["reason"], ack["ack_seq"] = ending, json.Number("1")
		want := r.firstPart
		if ending == "done" {
			ack["position_ms"], ack["played_ms"], ack["rendered_samples"] = json.Number("1000"), json.Number("1000"), json.Number("24000")
			want = complete
		}
		if err = s.playbackProgress(ack, true); err != nil {
			t.Fatal(err)
		}
		if len(s.history) != 1 || s.history[0].Content != want {
			t.Fatal("wrong history", ending, s.history)
		}
	}
}

func TestOverlapWithTwoSpeechPiecesAcrossPlaybackEnd(t *testing.T) {
	s, _, events := deskFixture(t, false)
	s.desk.tags = false
	s.live = &model.LiveASR{}
	_, old, err := s.startReply(&speech{id: "old", epoch: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	old.started, old.sentSamples = true, 48000
	x := s.candidate()
	for i, part := range []string{"明天", "天气怎么样"} {
		if i == 1 {
			if err = s.cancel(); err != nil {
				t.Fatal(err)
			}
		}
		if err = s.captionFrame(x, &segment{voiced: 16000, last: uint32(16000*(i+1) - 1)}); err != nil {
			t.Fatal(err)
		}
		if err = s.captionResult(&captionResult{turn: x.live, piece: x.live.pieces[i], text: part}); err != nil {
			t.Fatal(err)
		}
		if i == 0 && (s.reply != old || !x.live.privateDraft) {
			t.Fatal("first part should wait")
		}
	}
	x.live.metrics = fields{}
	if err = s.finishCaption(x, "明天天气怎么样？", "accepted"); err != nil {
		t.Fatal(err)
	}
	if s.reply == nil || s.reply == old {
		t.Fatal("lost continued turn", *events)
	}
}

func TestFinalAfterYieldBelongsToItsOriginalTurn(t *testing.T) {
	for _, end := range []string{"done", "interrupt", "withdrawn", "midword", "failed"} {
		s, _, _ := deskFixture(t, false)
		x := s.candidate()
		if err := s.launch(x, &segment{}, &model.Transcript{Text: "说两句"}); err != nil {
			t.Fatal(err)
		}
		r := s.reply
		r.started = true
		r.firstPart, r.firstEnd, r.sentSamples = "第一句。", 12000, 24000
		full := r.firstPart + "第二句。"
		r.pending = &playback{answer: full, samples: 24000}
		if end == "failed" {
			if err := s.fail(failure("tts", "unavailable")); err != nil {
				t.Fatal(err)
			}
		} else if err := s.yieldPlayback(r); err != nil {
			t.Fatal(err)
		}
		if end == "withdrawn" {
			if err := s.withdrawDiscussion(); err != nil {
				t.Fatal(err)
			}
		}
		s.remember("user", "新的话")
		want := r.firstPart
		ack := fields{"response_id": r.ids["response_id"], "item_id": r.ids["item_id"], "epoch": json.Number(fmt.Sprint(r.epoch)), "ack_seq": json.Number("1"), "reason": "interrupt", "position_ms": json.Number("500"), "played_ms": json.Number("500"), "rendered_samples": json.Number("12000"), "method": "native_render"}
		if end == "done" {
			ack["reason"] = "done"
			ack["position_ms"], ack["played_ms"], ack["rendered_samples"] = json.Number("1000"), json.Number("1000"), json.Number("24000")
			want = full
		}
		if end == "midword" {
			ack["position_ms"], ack["played_ms"], ack["rendered_samples"] = json.Number("499"), json.Number("499"), json.Number("11999")
		}
		for range 2 {
			if err := s.playbackProgress(ack, true); err != nil {
				t.Fatal(err)
			}
		}
		if end == "withdrawn" || end == "midword" {
			for _, m := range s.history {
				if m.Role == "assistant" {
					t.Fatal(end, s.history)
				}
			}
			continue
		}
		if len(s.history) != 3 || s.history[1].Content != want || s.history[2].Content != "新的话" || s.reply != nil {
			t.Fatal("late playback proof", end, s.history)
		}
	}
}

func TestFirstSentenceBoundBeforeTailDelivery(t *testing.T) {
	s, _, _ := deskFixture(t, false)
	ctx, r, err := s.startReply(&speech{id: "split", epoch: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	const first = "我已经查到资料了。"
	go func() {
		_ = s.speakPlan(ctx, liveFixture{}, r, model.Request{}, model.Transcript{Metrics: fields{}}, first+"第二句。")
	}()
	select {
	case u := <-s.updates:
		if err := s.apply(u); err != nil {
			t.Fatal(err)
		}
		if r.firstEnd != 480 || r.firstPart != first || r.spoken != first {
			t.Fatal("sentence unknown when first audio sent", r.firstEnd, r.firstPart)
		}
	case <-time.After(time.Second):
		t.Fatal("no transcript")
	}
}

func TestMacAlignedButUnrenderedAnswerIsNotHistory(t *testing.T) {
	s, _, _ := deskFixture(t, false)
	_, r, err := s.startReply(&speech{id: "proof", epoch: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.started, r.userFinal, r.sentSamples = true, true, 24000
	r.pending = &playback{answer: "今天聊什么？", samples: 24000}
	ack := fields{"response_id": r.ids["response_id"], "item_id": r.ids["item_id"], "epoch": json.Number(fmt.Sprint(r.epoch)), "ack_seq": json.Number("1"), "position_ms": json.Number("1000"), "played_ms": json.Number("1000"), "rendered_samples": json.Number("0"), "alignment": "sentence", "method": "native_render", "reason": "done"}
	if err = s.playbackProgress(ack, true); err != nil || len(s.history) > 0 {
		t.Fatal("unrendered", err, s.history)
	}
}

type captureScope struct{ delayedLookup }

func (captureScope) Plan(context.Context, model.Request, model.Transcript, model.Scope, model.Publish) (model.Plan, error) {
	return model.Plan{Quiet: true}, nil
}

func TestDesktopCorrectedReadScope(t *testing.T) {
	for _, tc := range []struct {
		name, stream, checked string
		read, tasks           bool
	}{
		{"spoken check", "用浏览器打开上海博物馆的百路尊展览页面帮我核十到底在哪个馆", "用浏览器打开上海博物馆的百路尊展览页面，帮我核实到底在哪个馆。", true, false},
		{"different word", "帮我查一下这个故事的历十背景", "帮我查一下这个故事的历史背景。", true, false},
		{"normal", "查一下周五的安排", "查一下周五的安排。", true, true},
		{"changed amount", "提醒我等十分钟", "提醒我等三分钟", false, false},
		{"new number", "提醒我等时分钟", "提醒我等十分钟", false, false},
		{"missing digit", "提醒我等二十分钟", "提醒我等二分钟", false, false},
		{"multi digit", "提醒我等二十分钟", "提醒我等二时分钟", false, false},
		{"changed unit only in stream", "去第3站", "去第几站", false, false},
		{"negation", "请帮我十要查询一下", "请帮我不要查询一下", false, false},
		{"other edit", "查查历十天气", "请查查历史天气", false, false},
		{"do not write", "帮我记下开会的历十背景", "帮我记下开会的历史背景", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, x, p, _ := liveSession(t)
			s.desk = &discussion{}
			s.split = captureScope{}
			s.workspace = true
			x.draft, x.revision = tc.stream, 1
			p.text, p.final = tc.stream, true
			now := time.Now()
			j := &checkJob{revision: 1, started: now, deadline: now.Add(time.Second)}
			x.live.checking = j
			if err := s.checked(x, &captionResult{turn: x.live, check: j, text: tc.checked}); err != nil {
				t.Fatal(err)
			}
			if s.reply == nil || s.reply.scope == nil {
				t.Fatal("no reply scope")
			}
			scope := s.reply.scope
			if scope.Allow != tc.read || (scope.Read != nil) != tc.read || scope.Tasks != tc.tasks || scope.Disputed == tc.read {
				t.Errorf("read, tasks, dispute: %t, %t, %t", scope.Allow, scope.Tasks, scope.Disputed)
			}
			if tc.read && (x.live.metrics["asr_correction"] != "accepted" || s.history[len(s.history)-1].Content != tc.checked) {
				t.Errorf("lost full-turn text: %v, %v", s.history, x.live.metrics)
			}
		})
	}
}

func TestIsolatedCorrectedTurnHasNoWorkspace(t *testing.T) {
	s, x, p, _ := liveSession(t)
	s.desk = &discussion{tags: true}
	s.workspace = true
	s.split = captureScope{}
	p.text, p.tag, p.final = "请问可以帮我核十", "unknown", true
	last := &captionPiece{seg: &segment{voiced: 16000, last: 19199}, end: time.Now(), text: "明天的出行安排吗", tag: "unknown", final: true}
	x.live.pieces = append(x.live.pieces, last)
	x.draft, x.revision = p.text+last.text, 1
	now := time.Now()
	j := &checkJob{revision: 1, started: now, deadline: now.Add(time.Second)}
	x.live.checking = j
	if err := s.checked(x, &captionResult{turn: x.live, check: j, text: "请问可以帮我核实明天的出行安排吗？"}); err != nil {
		t.Fatal(err)
	}
	if x.live.metrics["asr_read_only"] != true || s.reply == nil || !s.reply.invited || s.reply.scope == nil {
		t.Fatalf("expected an isolated public answer: %v", x.live.metrics)
	}
	if scope := s.reply.scope; scope.Tasks || scope.Allow || scope.Read != nil {
		t.Fatal("isolated caption gained tool access")
	}
}

func TestLongReplyPartsPreserveText(t *testing.T) {
	for _, text := range []string{
		"出门前，我再说一下。" + strings.Repeat("今天我们会去东馆。下一站是静安寺，再回家。", 18),
		strings.Repeat("小刺猬背着苹果往前跑", 38) + "。",
		strings.Repeat("车票12.50元，下午四点出发；", 24),
		"“好的，那我接着讲。”" + strings.Repeat("今天会下雨，", 26) + "出门记得带伞。",
	} {
		parts := spokenParts(text)
		if strings.Join(parts, "") != text {
			t.Fatal("speech changed")
		}
		for _, part := range parts {
			if len([]rune(part)) > 96 || strings.TrimSpace(part) == "" || strings.HasPrefix(part, "”") || strings.HasSuffix(part, "12.") {
				t.Fatalf("unusable TTS chunk: %q", part)
			}
		}
	}
}

type storySpeech struct{ parts []string }

func (v *storySpeech) Speak(ctx context.Context, req model.Request, _ model.Transcript, text string, _ model.Publish) (model.Result, error) {
	v.parts = append(v.parts, text)
	if len([]rune(text)) > 96 {
		return model.Result{}, fmt.Errorf("segment too long")
	}
	return model.Result{Audio: bytes.Repeat([]byte{byte(len(v.parts))}, 1100), Metrics: map[string]any{"tts_ms": float64(3)}}, nil
}

func TestLongReplyKeepsMediaAndTranscriptAligned(t *testing.T) {
	s, _, _ := deskFixture(t, false)
	ctx, r, err := s.startReply(&speech{id: "story", epoch: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.stop()
	voice := &storySpeech{}
	answer := "先听第一段故事。" + strings.Repeat("一只小刺猬走过树林，抬头看见星星。", 16)
	done := make(chan error, 1)
	go func() {
		done <- s.speakPlan(ctx, voice, r, model.Request{}, model.Transcript{Metrics: fields{}}, answer)
		close(s.updates)
	}()
	var speech []string
	var raw []byte
	var samples int64
	var completed int
	for u := range s.updates {
		if u.kind == "response.output_audio_transcript.delta" {
			if u.fields["audio_offset_ms"] != int64(len(speech)*550/24) {
				t.Fatal("wrong subtitle position", u.fields)
			}
			speech = append(speech, u.fields["delta"].(string))
		}
		if u.audio != nil {
			if len(raw)%downlinkBytes != 0 || int(binary.LittleEndian.Uint16(u.audio[6:])) != len(raw)/downlinkBytes || int(binary.LittleEndian.Uint32(u.audio[8:])) != len(raw)/2 {
				t.Fatal("discontinuous frame")
			}
			if (u.audio[2]&2 != 0) != (len(u.audio) < headerLen+downlinkBytes) {
				t.Fatal("bad final frame flag")
			}
			raw = append(raw, u.audio[headerLen:]...)
		}
		if u.pending != nil {
			samples = u.pending.samples
			if u.pending.answer != answer {
				t.Fatal("incomplete history")
			}
		}
		if u.kind == "response.done" {
			completed++
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(speech) < 3 || strings.Join(speech, "") != answer || !slices.Equal(voice.parts, speech) || completed != 1 || int(samples) != 550*len(speech) || len(raw) != int(samples)*2 {
		t.Fatalf("incomplete speech: parts=%d samples=%d", len(speech), samples)
	}
	for i := range speech {
		if !bytes.Equal(raw[1100*i:1100*(i+1)], bytes.Repeat([]byte{byte(i + 1)}, 1100)) {
			t.Fatal("dropped or repeated PCM")
		}
	}
}

type stalledStory struct{ started, stopped chan struct{} }

func (v stalledStory) Speak(ctx context.Context, _ model.Request, _ model.Transcript, text string, _ model.Publish) (model.Result, error) {
	if strings.HasPrefix(text, "长途旅行") {
		return model.Result{Audio: make([]byte, downlinkBytes*4)}, nil
	}
	close(v.started)
	<-ctx.Done()
	close(v.stopped)
	return model.Result{}, ctx.Err()
}

func TestLongReplyCancellationStopsPrefetch(t *testing.T) {
	s, _, _ := deskFixture(t, false)
	ctx, r, err := s.startReply(&speech{id: "long", epoch: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.stop()
	v := stalledStory{make(chan struct{}), make(chan struct{})}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_ = s.speakPlan(ctx, v, r, model.Request{}, model.Transcript{Metrics: fields{}}, strings.Repeat("长途旅行", 23)+"，"+strings.Repeat("途中路过森林。", 35))
	}()
	select {
	case u := <-s.updates:
		if u.kind != "response.output_audio_transcript.delta" || u.boundary != 0 {
			t.Fatal("incomplete phrase cannot enter history")
		}
	case <-time.After(time.Second):
		t.Fatal("first transcript missing")
	}
	select {
	case <-v.started:
	case <-time.After(time.Second):
		t.Fatal("no prefetch")
	}
	r.stop()
	for _, c := range []chan struct{}{v.stopped, ended} {
		select {
		case <-c:
		case <-time.After(time.Second):
			t.Fatal("stuck after interrupt")
		}
	}
}

type repeatNote struct{ delayedLookup }

func (repeatNote) Plan(context.Context, model.Request, model.Transcript, model.Scope, model.Publish) (model.Plan, error) {
	return model.Plan{Draft: &tasks.Draft{Kind: "save_note", Text: "带伞", AfterHangup: true}}, nil
}

func TestRepeatedProposalUsesThePendingReceiptOnlyForThisCall(t *testing.T) {
	for _, tc := range []struct {
		state  string
		repeat bool
	}{
		{"waiting", true}, {"cancelled", false}, {"another call", false}, {"changed content", false},
	} {
		t.Run(tc.state, func(t *testing.T) {
			s, _, _ := deskFixture(t, false)
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			q, err := tasks.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			s.sid, s.workspace, s.jobs, s.split = "call", true, q, repeatNote{}
			call, text := "call", "带伞"
			if tc.state == "another call" {
				call = "old"
			}
			if tc.state == "changed content" {
				text = "带鞋"
			}
			job, err := q.Accept(call, "approved", tasks.Draft{Kind: "save_note", Text: text, AfterHangup: true})
			if err != nil {
				t.Fatal(err)
			}
			if tc.state == "cancelled" && !q.Cancel(job.ID) {
				t.Fatal("cancel")
			}
			ctx, r, err := s.startReply(&speech{id: "next", epoch: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer r.stop()
			r.scope = &model.Scope{Allow: true, Tasks: true}
			go s.converse(ctx, r, model.Request{}, model.Transcript{Text: "保存一条笔记，带伞。"})
			select {
			case u := <-s.updates:
				if tc.repeat {
					if u.draft != nil || u.kind != "response.output_audio_transcript.delta" || !strings.Contains(fmt.Sprint(u.fields["delta"]), "挂断后") {
						t.Fatalf("unnecessary second confirmation: %+v", u)
					}
				} else if u.draft == nil || u.noteResult == nil {
					t.Fatal("an unrelated receipt hid a new proposal")
				}
			case <-time.After(time.Second):
				t.Fatal("no update")
			}
		})
	}
}

func TestSessionCloseIsNotManualHangup(t *testing.T) {
	for _, tc := range []struct {
		kind, reason string
		manual       bool
	}{
		{"session.close", "", false}, {"conversation.end", "disconnect", false},
		{"conversation.end", "local_timeout", false}, {"conversation.end", "hangup", true},
	} {
		s, _, events := deskFixture(t, false)
		var end Event
		s.observer = func(e Event) {
			if e.Kind == "CallEnded" {
				end = e
			}
		}
		if err := s.control(tc.kind, fields{"reason": tc.reason}); err != nil {
			t.Fatal(err)
		}
		if end.Kind == "" || end.EndConfirmed != tc.manual || (end.Reason == "hangup") != tc.manual {
			t.Fatal(tc.kind, tc.reason, end)
		}
		last := (*events)[len(*events)-1]
		if last["type"] != "conversation.ended" || last["reason"] != end.Reason {
			t.Fatalf("client and ledger disagree: %v %v", last, end)
		}
	}
}

func TestHangupKeepsIndependentApprovalsOnOneReceiptFailure(t *testing.T) {
	dir := t.TempDir() + "/ledger"
	q, err := tasks.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var broken string
	for _, text := range []string{"带伞", "买菜"} {
		st, err := q.Accept("call", text, tasks.Draft{Kind: "save_note", Text: text, AfterHangup: true})
		if err != nil {
			t.Fatal(err)
		}
		if text == "带伞" {
			broken = st.ID
		}
	}
	path := dir + "/" + broken + ".json"
	if err := os.Rename(path, dir+"/unavailable"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := q.End("call", true); err == nil {
		t.Fatal("failed write must be reported")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+"/unavailable", path); err != nil {
		t.Fatal(err)
	}
	q, err = tasks.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range q.List() {
		want := "scheduled"
		if st.ID == broken {
			want = "interrupted"
		}
		if st.State != want {
			t.Fatalf("unrelated receipt affected: got %s want %s", st.State, want)
		}
	}
}

func TestHangupStorageFailureStopsSessionWithoutSuccessReceipt(t *testing.T) {
	s, _, events := deskFixture(t, false)
	root := t.TempDir()
	dir := root + "/ledger"
	q, err := tasks.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.workspace, s.jobs = true, q
	if _, err = q.Accept(s.sid, "confirmed", tasks.Draft{Kind: "save_note", Text: "带伞", AfterHangup: true}); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(dir, root+"/offline"); err != nil {
		t.Fatal(err)
	}
	in := make(chan packet, 1)
	b, _ := json.Marshal(fields{"type": "conversation.end", "reason": "hangup", "session_id": s.sid, "conversation_id": s.cid, "event_id": "c-1"})
	in <- packet{1, b}
	close(in)
	if err = s.serve(in); err != invalid("task_storage_unavailable") || s.ctx.Err() == nil {
		t.Fatal(err, s.ctx.Err())
	}
	last := (*events)[len(*events)-1]
	if last["type"] != "error" || last["fatal"] != true {
		t.Fatalf("missing fatal receipt %v", last)
	}
	if err = os.Rename(root+"/offline", dir); err != nil {
		t.Fatal(err)
	}
	q, err = tasks.Open(dir)
	if err != nil || q.List()[0].State != "interrupted" {
		t.Fatalf("interrupted note not recovered: %v", err)
	}
}

func TestSpokenRedirectScopedToActiveOverlap(t *testing.T) {
	for _, tc := range []struct {
		name, stream, checked string
		correct               bool
	}{
		{"same topic", "换场讲小猫", "换成讲小猫。", true},
		{"other topic", "换场聊运动", "换成聊运动。", true},
		{"stopped by this piece", "换场讲小猫", "换成讲小猫。", true},
		{"retired", "换场讲小猫", "换成讲小猫。", false},
		{"drained", "换场讲小猫", "换成讲小猫。", false},
		{"no overlap", "换场讲小猫", "换成讲小猫。", false},
		{"conflicting target", "换场讲小猫", "换成讲小狗。", false},
		{"numbers", "换场讲三分钟", "换成讲十分钟。", false},
		{"negated", "换场讲今天", "不要换成讲今天。", false},
		{"unrelated", "换场提醒", "换成提醒。", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, x, p, _ := liveSession(t)
			s.desk = &discussion{}
			s.split = captureScope{}
			s.workspace, s.deviceVAD = true, true
			if tc.name != "no overlap" {
				x.overlap = &reply{ids: fields{"epoch": 0}, started: true, sentSamples: 48000, userFinal: true, stop: func() {}}
				switch tc.name {
				case "stopped by this piece":
					p.stoppedPlayback = true
				case "retired":
					s.reply = nil
				case "drained":
					s.reply = x.overlap
					s.reply.position = s.reply.sentSamples / 24
				default:
					s.reply = x.overlap
				}
			}
			x.draft, x.revision = tc.stream, 1
			p.text, p.final = tc.stream, true
			now := time.Now()
			j := &checkJob{revision: 1, started: now, deadline: now.Add(time.Second)}
			x.live.checking = j
			if err := s.checked(x, &captionResult{turn: x.live, check: j, text: tc.checked}); err != nil {
				t.Fatal(err)
			}
			if s.reply == nil || s.reply.scope == nil {
				t.Fatal("no reply scope")
			}
			scope := s.reply.scope
			if scope.Allow || scope.Tasks || scope.Read != nil || scope.RepairOnly != tc.correct || scope.Disputed == tc.correct {
				t.Fatalf("incorrect capability: allow=%v tasks=%v repair=%v disputed=%v", scope.Allow, scope.Tasks, scope.RepairOnly, scope.Disputed)
			}
			if tc.correct && (x.live.metrics["asr_correction"] != "accepted" || s.history[len(s.history)-1].Content != tc.checked) {
				t.Errorf("lost corrected speech: %v", x.live.metrics)
			}
		})
	}
}
