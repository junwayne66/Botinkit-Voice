package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/access"
	"vfs.local/server/app/model"
)

type policyFixture struct {
	liveFixture
	parse         chan IntentInput
	answer        chan AnswerRequest
	spoken        chan string
	inspect       func(IntentInput) IntentRestrictions
	respond       func(context.Context, AnswerRequest) (AnswerCandidate, error)
	generateCalls int
	audioBytes    int
}

func (f *policyFixture) Inspect(in IntentInput) IntentRestrictions {
	if f.inspect != nil {
		return f.inspect(in)
	}
	return IntentRestrictions{}
}

func (f *policyFixture) Parse(_ context.Context, in IntentInput, _ IntentRestrictions) (IntentCandidate, error) {
	f.parse <- in
	c := IntentCandidate{IntentID: "a1", Input: in.Text, AddressedToAssistant: true}
	switch in.Text {
	case "你怎么看？":
		c.Speech = IntentInvite
	case "合成问题？":
		c.Speech = IntentAnswer
	case "我讲完了。":
		c.Speech = IntentFinished
	case "坏结构":
		return IntentCandidate{}, errors.New("invalid_output")
	}
	return c, nil
}

func (f *policyFixture) Answer(ctx context.Context, req AnswerRequest) (AnswerCandidate, error) {
	f.answer <- req
	if f.respond != nil {
		return f.respond(ctx, req)
	}
	return AnswerCandidate{Key: req.Key, DecisionID: req.DecisionID, Text: "合成答复。"}, nil
}

func (f *policyFixture) Speak(_ context.Context, req model.Request, transcript model.Transcript, text string, publish model.Publish) (model.Result, error) {
	if req.Board || len(req.History) != 0 || len(req.PCM) != 0 || transcript.Text != "" {
		return model.Result{}, errors.New("unexpected synthesis input")
	}
	_ = publish("response.board.display", fields{"markdown": "不可见"})
	f.spoken <- text
	return model.Result{Audio: make([]byte, max(960, f.audioBytes))}, nil
}

func (f *policyFixture) Generate(context.Context, model.Request, model.Publish) (model.Result, error) {
	f.generateCalls++
	return model.Result{}, errors.New("unexpected fused generation")
}

func policyTestSession(t *testing.T, lines ...string) (*session, *policyFixture, *access.Registry, *[]string) {
	t.Helper()
	f := &policyFixture{liveFixture: liveFixture{scripted(lines...), model.LiveASR{}},
		parse: make(chan IntentInput, 16), answer: make(chan AnswerRequest, 16), spoken: make(chan string, 16)}
	var events []string
	s := newSession(context.Background(), f, func(kind int, b []byte) error {
		if kind == websocket.BinaryMessage {
			events = append(events, "pcm")
			return nil
		}
		var m struct{ Type string }
		if err := json.Unmarshal(b, &m); err != nil {
			return err
		}
		events = append(events, m.Type)
		return nil
	})
	t.Cleanup(s.stop)
	reg := access.NewRegistry()
	if err := reg.Bind("test-call", access.Scope{
		Subject: "synthetic", Workspace: "test", Device: "test", Purpose: "conversation", Version: 3,
		ExpiresAt: time.Now().Add(time.Hour), Actions: []string{"intent_parse", "model.answer", "model.summarize"},
		Destinations: []string{"fixture"}, Private: true, Verified: true,
	}); err != nil {
		t.Fatal(err)
	}
	s.intent = &turnPolicy{version: 1, options: PolicyOptions{
		Intent: f, Answer: f, Access: reg, OriginalCallKey: "test-call", ConnectionGeneration: 2,
		ParseDestination: "fixture", AnswerDestination: "fixture",
		Attribute: func(TurnKey) Attribution { return Attribution{Speaker: true, AddressedToAssistant: true} },
	}}
	return s, f, reg, &events
}

func policyControl(t *testing.T, s *session, kind string, m fields) {
	t.Helper()
	if err := s.control(kind, m); err != nil {
		t.Fatal(err)
	}
}

func policyUpdate(t *testing.T, s *session) {
	t.Helper()
	select {
	case u := <-s.updates:
		if err := s.apply(u); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("missing session update")
	}
}

func policyBegin(t *testing.T, s *session, snapshots bool) {
	t.Helper()
	policyControl(t, s, "conversation.start", fields{"trigger": "call", "conversation_id": "c1", "input_snapshots_v1": snapshots})
	policyControl(t, s, "input_audio.started", fields{"epoch": json.Number("1"), "first_ts": json.Number("0")})
}

func policySplitTurn(t *testing.T, s *session) {
	t.Helper()
	for i := 0; i < 8; i++ {
		if err := s.receive(packet{websocket.BinaryMessage, uplink(s.capture.epoch, s.capture.seq, s.capture.ts, 900)}); err != nil {
			t.Fatal(err)
		}
	}
	policyControl(t, s, "input_audio_buffer.commit", nil)
	policyUpdate(t, s)
}

func policyCaption(t *testing.T, s *session, text string) (*speech, *captionPiece) {
	t.Helper()
	x := s.candidate()
	ctx, stop := context.WithCancel(s.ctx)
	p := &captionPiece{seg: &segment{voiced: 3200, last: s.capture.ts - 1}, end: time.Now()}
	x.overlap = s.reply
	x.live = &captionTurn{ctx: ctx, stop: stop, pieces: []*captionPiece{p}}
	if err := s.apply(update{caption: &captionResult{turn: x.live, piece: p, text: text, final: true}}); err != nil {
		t.Fatal(err)
	}
	return x, p
}

func countPolicyEvent(events []string, kind string) int {
	n := 0
	for _, event := range events {
		if event == kind {
			n++
		}
	}
	return n
}

func TestR3SplitFinalsWithoutSnapshots(t *testing.T) {
	s, f, _, events := policyTestSession(t, "你先听。", "她说‘可以回答了’", "你怎么看？", "坏结构", "恢复正常对话", "合成问题？")
	s.live = nil
	policyBegin(t, s, false)
	policySplitTurn(t, s)
	if s.policy != "listen_only" || len(f.parse) != 0 || s.reply != nil {
		t.Fatal(s.policy, *events)
	}
	policySplitTurn(t, s)
	policyUpdate(t, s)
	if s.policy != "listen_only" || len(f.answer) != 0 {
		t.Fatal("quotation changed the response policy")
	}
	policySplitTurn(t, s)
	for range 3 {
		policyUpdate(t, s)
	}
	req := <-f.answer
	if req.Key.OriginalCallKey != "test-call" || req.Key.ConversationID != "c1" || req.Key.ConnectionGeneration != 2 ||
		req.Key.Revision != 1 || req.Key.InputEpoch != 1 || req.Key.ScopeVersion != 3 || req.DecisionID == "" ||
		countPolicyEvent(*events, "pcm") != 1 || s.policy != "listen_only" {
		t.Fatal(req, *events)
	}
	for s.reply != nil && !s.reply.terminal {
		policyUpdate(t, s)
	}
	policySplitTurn(t, s)
	policyUpdate(t, s)
	policySplitTurn(t, s)
	if s.policy != "normal" || len(f.answer) != 0 {
		t.Fatal("restore replayed an old invite")
	}
	policySplitTurn(t, s)
	for range 3 {
		policyUpdate(t, s)
	}
	if (<-f.answer).Input != "合成问题？" || countPolicyEvent(*events, "pcm") != 2 ||
		countPolicyEvent(*events, inputCompleted) != 6 || countPolicyEvent(*events, inputDelta) != 0 ||
		countPolicyEvent(*events, "response.board.display") != 0 || f.generateCalls != 0 || len(f.replies) != 0 {
		t.Fatal(*events, f.generateCalls, len(f.replies))
	}
}

func TestR3CaptionListenConstraints(t *testing.T) {
	s, f, _, events := policyTestSession(t)
	f.inspect = func(in IntentInput) IntentRestrictions {
		switch in.Text {
		case "任何问题都先别答，等我说开始对话":
			return IntentRestrictions{Control: ControlListen, ListenCondition: ListenUntilResumed, ResumeText: "开始对话"}
		case "你先听，我讲完以后总结":
			return IntentRestrictions{Control: ControlListen, ListenCondition: ListenUntilFinished}
		case "先别回答，也别记":
			return IntentRestrictions{Control: ControlWait, SuppressReply: true, SuppressRetain: true}
		}
		return IntentRestrictions{}
	}
	policyBegin(t, s, true)
	policyCaption(t, s, "任何问题都先别答，等我说开始对话")
	policyCaption(t, s, "你怎么看？")
	policyCaption(t, s, "恢复正常对话")
	if s.policy != "listen_only" || len(f.parse) != 0 || s.reply != nil {
		t.Fatal("strict listen lost its release condition", *events)
	}
	policyCaption(t, s, "开始对话")
	policyCaption(t, s, "先别回答，也别记")
	x, _ := policyCaption(t, s, "我想去")
	if x.follow != nil || s.reply != nil || !s.intent.waiting || !s.intent.retainDenied || len(f.parse) != 0 ||
		countPolicyEvent(*events, inputCompleted) != 5 {
		t.Fatal("waiting admitted an unfinished turn", *events)
	}
}

func TestR3CaptionSummaryUsesOnlyListenMaterial(t *testing.T) {
	s, f, _, events := policyTestSession(t)
	f.inspect = func(in IntentInput) IntentRestrictions {
		if in.Text == "你先听，我讲完以后总结" {
			return IntentRestrictions{Control: ControlListen, ListenCondition: ListenUntilFinished}
		}
		return IntentRestrictions{}
	}
	policyBegin(t, s, true)
	policyCaption(t, s, "进入只听之前")
	policyUpdate(t, s)
	policyCaption(t, s, "你先听，我讲完以后总结")
	policyCaption(t, s, "本轮合成材料")
	policyUpdate(t, s)
	policyCaption(t, s, "你怎么看？")
	policyUpdate(t, s)
	if len(f.answer) != 0 || countPolicyEvent(*events, "pcm") != 0 {
		t.Fatal("spoke before the agreed invitation")
	}
	policyCaption(t, s, "我讲完了。")
	for range 3 {
		policyUpdate(t, s)
	}
	req := <-f.answer
	if !strings.Contains(req.ListenContext, "本轮合成材料") || strings.Contains(req.ListenContext, "进入只听之前") ||
		strings.Contains(req.ListenContext, "我讲完了") || countPolicyEvent(*events, "pcm") != 1 ||
		s.policy != "listen_only" || len(s.history) != 0 {
		t.Fatal(req, *events)
	}
	for !s.reply.terminal {
		policyUpdate(t, s)
	}
	policyCaption(t, s, "我讲完了。")
	policyUpdate(t, s)
	if s.intent.active != nil {
		t.Fatal("restating the completion condition replayed the agreed summary")
	}
}

func TestR3LateCandidateSuppressed(t *testing.T) {
	for _, cause := range []string{"revision", "input-generation", "revocation", "wrong-key", "deadline", "hangup"} {
		t.Run(cause, func(t *testing.T) {
			s, f, reg, events := policyTestSession(t)
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			started := make(chan context.Context, 1)
			f.respond = func(ctx context.Context, req AnswerRequest) (AnswerCandidate, error) {
				started <- ctx
				<-release
				if cause == "wrong-key" {
					req.Key.Revision--
				}
				return AnswerCandidate{Key: req.Key, DecisionID: req.DecisionID, Text: "迟到的合成答复"}, nil
			}
			if cause == "deadline" {
				s.intent.options.TurnTimeout = 100 * time.Millisecond
			}
			policyBegin(t, s, true)
			old, _ := policyCaption(t, s, "合成问题？")
			policyUpdate(t, s)
			var ctx context.Context
			select {
			case ctx = <-started:
			case <-time.After(time.Second):
				t.Fatal("no answer request")
			}
			switch cause {
			case "revision":
				policyCaption(t, s, "等一下")
				if err := s.seal(old, &segment{}, model.Transcript{Text: "合成问题？"}); err != nil {
					t.Fatal(err)
				}
			case "input-generation":
				policyControl(t, s, "input_audio.started", fields{"epoch": json.Number("2"), "first_ts": json.Number("0")})
			case "revocation":
				if !reg.Revoke("test-call", 4) {
					t.Fatal("cannot revoke fixture")
				}
				if err := s.accessChanged(access.AccessChanged{Subject: "synthetic", Workspace: "test", Purpose: "conversation", ScopeVersion: 4}); err != nil {
					t.Fatal(err)
				}
			case "deadline":
				<-ctx.Done()
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Fatal(ctx.Err())
				}
			case "hangup":
				policyControl(t, s, "conversation.end", nil)
			}
			if cause != "wrong-key" && ctx.Err() == nil {
				t.Fatal("work survived", cause)
			}
			// Receive even a peer that ignored its canceled context.
			release <- struct{}{}
			policyUpdate(t, s)
			if countPolicyEvent(*events, "response.created") != 0 || countPolicyEvent(*events, "pcm") != 0 || len(f.spoken) != 0 || len(f.answer) != 1 {
				t.Fatal(*events)
			}
		})
	}
}

func TestR3CaptionFollowsOnceAfterHealthySilence(t *testing.T) {
	s, f, _, events := policyTestSession(t)
	policyBegin(t, s, true)
	// Reserve accepted speech time before replaying the ASR result.
	s.capture.ts = 3200
	x, _ := policyCaption(t, s, "我想去")
	if x.follow == nil {
		t.Fatal("unfinished draft did not arm a follow-up")
	}
	for i := 0; i < 250; i++ {
		if err := s.receive(packet{websocket.BinaryMessage, uplink(1, uint16(i), uint32(3200+320*i), 0)}); err != nil {
			t.Fatal(err)
		}
		if i < 249 && x.asked {
			t.Fatal("question armed before 5 seconds", i)
		}
	}
	policyUpdate(t, s)
	if err := s.receive(packet{websocket.BinaryMessage, uplink(1, 250, s.capture.ts, 0)}); err != nil {
		t.Fatal(err)
	}
	if s.reply == nil || !s.reply.follow || !x.asked || len(f.parse) != 0 || len(f.answer) != 0 || countPolicyEvent(*events, inputCompleted) != 0 {
		t.Fatal(*events)
	}
}

func TestR3LiveRetainsLead(t *testing.T) {
	s, _, _, _ := policyTestSession(t)
	policyBegin(t, s, true)
	for i := 0; i < 16; i++ {
		if err := s.receive(packet{websocket.BinaryMessage, uplink(1, s.capture.seq, s.capture.ts, 0)}); err != nil {
			t.Fatal(err)
		}
	}
	c := s.capture
	if len(c.lead) != 12*uplinkBytes || s.speech != nil {
		t.Fatal("lead changed the capture or started a turn", len(c.lead))
	}
	// Check the exact ASR buffer before handing voiced input to the live adapter.
	if _, err := c.feed(uplink(1, c.seq, c.ts, 900)); err != nil || len(c.buf) != 13*uplinkBytes || c.voiced != 320 {
		t.Fatal("lead was not preserved independently of voiced time", err, len(c.buf), c.voiced)
	}
}

func TestR3DisputedControlSuppressesClarification(t *testing.T) {
	s, f, _, events := policyTestSession(t)
	policyBegin(t, s, true)
	x := s.candidate()
	x.draft, x.revision = "我想去", 1
	ctx, stop := context.WithCancel(s.ctx)
	check := &checkJob{stop: stop, started: time.Now(), deadline: time.Now().Add(time.Second), revision: x.revision}
	p := &captionPiece{seg: &segment{voiced: 3200}, text: x.draft, final: true}
	x.live = &captionTurn{ctx: ctx, stop: stop, pieces: []*captionPiece{p}, checking: check, metrics: fields{}}
	if err := s.apply(update{caption: &captionResult{turn: x.live, check: check, text: "先听"}}); err != nil {
		t.Fatal(err)
	}
	if x.follow != nil || !x.live.repeat || s.policy != "normal" || len(f.parse) != 0 || len(*events) != 1 {
		t.Fatal("disputed silence control allowed follow-up or changed policy", *events)
	}
}

func TestR3ParsePermissionDoesNotGrantAnswer(t *testing.T) {
	s, f, reg, events := policyTestSession(t)
	granted, err := reg.Resolve("test-call", IntentParseAction)
	if err != nil {
		t.Fatal(err)
	}
	granted.Version++
	granted.Actions = []string{IntentParseAction, "task.read"}
	if err := reg.Bind("test-call", granted); err != nil {
		t.Fatal(err)
	}
	policyBegin(t, s, true)
	policyCaption(t, s, "合成问题？")
	policyUpdate(t, s)
	if len(f.parse) != 1 || len(f.answer) != 0 || len(f.spoken) != 0 || countPolicyEvent(*events, "response.created") != 0 {
		t.Fatal(*events)
	}
}

func TestR3CaptionFreezesPendingAnswerThenBarges(t *testing.T) {
	s, f, _, events := policyTestSession(t)
	f.audioBytes = 3 * downlinkBytes
	policyBegin(t, s, true)
	policyCaption(t, s, "合成问题？")
	policyUpdate(t, s)
	s.candidate() // A new piece starts before the answer candidate can be admitted.
	policyUpdate(t, s)
	if s.reply != nil || len(f.spoken) != 0 || s.intent.active == nil {
		t.Fatal("new onset failed to freeze the answer", *events)
	}
	policyCaption(t, s, "嗯")
	policyUpdate(t, s)
	r := s.reply
	if r == nil || countPolicyEvent(*events, "pcm") != 1 || countPolicyEvent(*events, "barge_in.decision") != 0 {
		t.Fatal("backchannel failed to release the answer without ducking", *events)
	}
	r.started = true
	x := s.candidate()
	ctx, stop := context.WithCancel(s.ctx)
	p := &captionPiece{seg: &segment{voiced: 3200}, end: time.Now()}
	x.overlap = r
	x.live = &captionTurn{ctx: ctx, stop: stop, pieces: []*captionPiece{p}}
	for _, text := range []string{"嗯", "嗯，不过我要改成蓝色"} {
		if err := s.apply(update{caption: &captionResult{turn: x.live, piece: p, text: text}}); err != nil {
			t.Fatal(err)
		}
		if text == "嗯" && s.reply != r {
			t.Fatal("acknowledgement stopped audible playback")
		}
	}
	if s.reply != nil || countPolicyEvent(*events, "barge_in.decision") != 1 || countPolicyEvent(*events, "output_audio_buffer.clear") != 1 || len(f.answer) != 1 {
		t.Fatal("effective interruption failed to stop the old track", *events)
	}
	if err := s.apply(update{owner: r, audio: make([]byte, headerLen+downlinkBytes)}); err != nil || countPolicyEvent(*events, "pcm") != 1 {
		t.Fatal("late old audio reached playback", err, *events)
	}
}

func TestR3PendingAnswerAfterEmptyCaption(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		hot                     int
		correction              string
		partial, revoke, resume bool
		wantError               bool
	}{
		{name: "one-click", hot: 1, resume: true},
		{name: "unresolved-voice", hot: 2, wantError: true},
		{name: "withdrawn-text", hot: 1, partial: true},
		{name: "revoked", hot: 1, revoke: true},
		{name: "two-empty", hot: 13, correction: `{"text":""}`, resume: true},
		{name: "punctuation", hot: 13, correction: `{"text":"。"}`, resume: true},
		{name: "backchannel", hot: 13, correction: `{"text":"嗯。"}`, resume: true},
		{name: "correction-only-control", hot: 13, correction: `{"text":"先别说"}`, wantError: true},
		{name: "correction-only-words", hot: 13, correction: `{"text":"换成小猫"}`, wantError: true},
		{name: "invalid-response", hot: 13, correction: `{}`, wantError: true},
		{name: "timeout", hot: 13, correction: "timeout", wantError: true},
		{name: "busy", hot: 13, correction: "busy", wantError: true},
		{name: "revoked-during-check", hot: 13, correction: `{"text":"嗯。"}`, revoke: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					if tc.correction == "timeout" {
						time.Sleep(80 * time.Millisecond)
					}
					w.Write([]byte(tc.correction))
					return
				}
				up := websocket.Upgrader{}
				ws, err := up.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.Close()
				for {
					kind, b, err := ws.ReadMessage()
					if err != nil {
						return
					}
					if kind == websocket.TextMessage && string(b) == "Done" {
						if tc.partial {
							ws.WriteJSON(fields{"text": "等", "final": false})
						}
						ws.WriteJSON(fields{"text": "", "final": true})
						return
					}
				}
			}))
			defer server.Close()
			s, f, reg, events := policyTestSession(t)
			s.live.ZipURL = "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/audio/stream"
			policyBegin(t, s, true)
			policyCaption(t, s, "合成问题？")
			if tc.correction != "" {
				s.live.CorrectURL = server.URL + "/v1/audio/transcriptions"
				if tc.correction == "busy" {
					s.asrSlots = make(chan struct{})
				}
				if tc.correction == "timeout" {
					s.live.CorrectTimeout = 25 * time.Millisecond
				}
			} else {
				policyUpdate(t, s) // exercise the later answer stage too
			}
			for i := 0; i < tc.hot+24; i++ {
				level := uint16(0)
				if i < tc.hot {
					level = 623
				}
				if err := s.receive(packet{websocket.BinaryMessage, uplink(1, s.capture.seq, s.capture.ts, level)}); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					policyUpdate(t, s) // result arrives during a possible onset
					if s.intent.active == nil || len(f.spoken) != 0 {
						t.Fatal("onset did not hold the answer")
					}
				}
			}
			if tc.revoke && !reg.Revoke("test-call", 4) {
				t.Fatal("revoke failed")
			}
			if tc.partial {
				policyUpdate(t, s)
			}
			policyUpdate(t, s) // empty ASR final
			wantAnswers := 1
			if tc.correction == "busy" {
				wantAnswers = 0
			} else if tc.correction != "" {
				if s.speech == nil || s.speech.live.checking == nil {
					t.Fatal("unresolved new sound was not checked")
				}
				policyUpdate(t, s)
				if tc.resume {
					policyUpdate(t, s)
				} else {
					wantAnswers = 0
				}
			}
			wantAudio := 0
			if tc.resume {
				if s.intent.active == nil || s.intent.active.phase != policySynthesis {
					t.Fatal("pending answer lost")
				}
				policyUpdate(t, s)
				wantAudio = 1
			}
			if (countPolicyEvent(*events, "error") != 0) != tc.wantError || s.closed || s.capture == nil ||
				len(f.spoken) != wantAudio || countPolicyEvent(*events, "pcm") != wantAudio ||
				len(f.answer) != wantAnswers || len(f.parse) != 1 || countPolicyEvent(*events, inputCompleted) != 1 {
				t.Fatal("wrong disposition of pending answer", *events)
			}
			if tc.wantError {
				if err := s.receive(packet{websocket.BinaryMessage, uplink(1, s.capture.seq, s.capture.ts, 900)}); err != nil {
					t.Fatal(err)
				}
				if s.intent.active != nil || s.speech == nil || s.capture.discardSegment || len(f.parse) != 1 {
					t.Fatal("next onset blocked or prior request replayed")
				}
			}
		})
	}
}

func TestR3RevokedScopeBlocksPlayingTail(t *testing.T) {
	s, f, reg, events := policyTestSession(t)
	f.audioBytes = 3 * downlinkBytes
	policyBegin(t, s, true)
	policyCaption(t, s, "合成问题？")
	for range 3 {
		policyUpdate(t, s)
	}
	if s.reply == nil || countPolicyEvent(*events, "pcm") != 1 || !reg.Revoke("test-call", 4) {
		t.Fatal(*events)
	}
	policyUpdate(t, s) // The registry invalidates the grant even before the feed arrives.
	if s.reply != nil || countPolicyEvent(*events, "output_audio_buffer.clear") != 1 || countPolicyEvent(*events, "pcm") != 1 {
		t.Fatal(*events)
	}
	policyCaption(t, s, "合成问题？")
	if s.intent.active != nil || len(f.parse) != 1 || len(f.answer) != 1 {
		t.Fatal("revoked scope admitted a new call")
	}
}

func TestR3RequiresSplitProvider(t *testing.T) {
	s := newSession(context.Background(), fake{}, func(int, []byte) error { return nil })
	t.Cleanup(s.stop)
	s.intent = &turnPolicy{}
	if err := s.control("conversation.start", fields{"trigger": "call", "conversation_id": "c1"}); err != invalid("split_required") {
		t.Fatal(err)
	}
}

func TestR3RevocationPreservesUnrelatedStopReceipt(t *testing.T) {
	s, f, reg, _ := policyTestSession(t)
	f.audioBytes = 3 * downlinkBytes
	policyBegin(t, s, true)
	policyCaption(t, s, "合成问题？")
	for range 3 {
		policyUpdate(t, s)
	}
	if s.reply == nil {
		t.Fatal("missing active playback")
	}
	prev := &reply{ids: fields{"response_id": "before", "item_id": "before"}, epoch: s.reply.epoch - 1}
	s.retired = prev
	if !reg.Revoke("test-call", 4) {
		t.Fatal("missing grant")
	}
	if err := s.accessChanged(access.AccessChanged{Subject: "synthetic", Workspace: "test", Purpose: "conversation", ScopeVersion: 4}); err != nil {
		t.Fatal(err)
	}
	if s.reply != nil || s.retired != prev {
		t.Fatal("unrelated final receipt lost")
	}
}
