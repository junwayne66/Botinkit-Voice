package session

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/access"
	"vfs.local/server/app/model"
)

type t012AnswerPeer struct{ *policyFixture }

func (p t012AnswerPeer) Parse(_ context.Context, in IntentInput, _ IntentRestrictions) (IntentCandidate, error) {
	p.parse <- in
	// Return an ordinary answer candidate even during listen-only. Admission
	// must come from the session's policy.
	return IntentCandidate{IntentID: "t012", Input: in.Text, Speech: IntentAnswer, AddressedToAssistant: true}, nil
}

func TestT012CascadePolicyReplay(t *testing.T) {
	const (
		listen = "你先听。"
		first  = "我想"
		second = "问一下潮汐。"
		full   = first + second
		resume = "恢复正常对话。"
	)
	for _, mode := range []string{"final_only", "streaming"} {
		t.Run(mode, func(t *testing.T) {
			streaming := mode == "streaming"
			lines := []string{listen, first, second, resume, full}
			asr := scripted(lines...)
			asrPCM := make(chan []byte, len(lines))
			transcribe := asr.asr
			asr.asr = func(ctx context.Context, req model.Request) (model.Transcript, error) {
				asrPCM <- req.PCM
				return transcribe(ctx, req)
			}
			// Both URLs fail local validation before dialing. The test supplies
			// Zip snapshots and delayed correction at the worker-result boundary.
			peer := t012AnswerPeer{&policyFixture{
				liveFixture: liveFixture{asr, model.LiveASR{CorrectURL: "invalid-test-endpoint", CorrectTimeout: 5 * time.Second}},
				parse:       make(chan IntentInput, 8), answer: make(chan AnswerRequest, 8), spoken: make(chan string, 8),
			}}
			var provider model.Provider = struct {
				splitFixture
				speaker
			}{asr, peer}
			if streaming {
				provider = peer
			}

			events := map[string][]fields{}
			pcmWrites := 0
			s := newSession(context.Background(), provider, func(kind int, data []byte) error {
				if kind == websocket.BinaryMessage {
					pcmWrites++
					return nil
				}
				var event fields
				if err := json.Unmarshal(data, &event); err != nil {
					return err
				}
				typ := event["type"].(string)
				events[typ] = append(events[typ], event)
				return nil
			})
			t.Cleanup(s.stop)
			reg := access.NewRegistry()
			if err := reg.Bind("t012-call", access.Scope{
				Subject: "synthetic", Workspace: "test", Device: "test", Purpose: "conversation", Version: 3,
				ExpiresAt: time.Now().Add(time.Hour), Actions: []string{IntentParseAction, ModelAnswerAction},
				Destinations: []string{"synthetic"}, Private: true, Verified: true,
			}); err != nil {
				t.Fatal(err)
			}
			s.setPolicy(PolicyOptions{
				Intent: peer, Answer: peer, Access: reg, OriginalCallKey: "t012-call", ConnectionGeneration: 2,
				ParseDestination: "synthetic", AnswerDestination: "synthetic",
				Attribute: func(TurnKey) Attribution { return Attribution{Speaker: true, AddressedToAssistant: true} },
			})
			if err := s.hello(); err != nil {
				t.Fatal(err)
			}
			audio := events["session.created"][0]["capabilities"].(fields)["input_audio"].(fields)
			if audio["transcription"] != mode {
				t.Fatal(audio)
			}
			policyBegin(t, s, true)

			readUpdate := func() update {
				t.Helper()
				select {
				case u := <-s.updates:
					return u
				case <-time.After(time.Second):
					t.Fatal("missing recognition update")
					return update{}
				}
			}
			apply := func(u update) {
				t.Helper()
				if err := s.apply(u); err != nil {
					t.Fatal(err)
				}
			}
			push := func(level uint16, count int) []byte {
				t.Helper()
				pcm := make([]byte, 0, count*uplinkBytes)
				for range count {
					data := uplink(s.capture.epoch, s.capture.seq, s.capture.ts, level)
					pcm = append(pcm, data[headerLen:]...)
					if err := s.receive(packet{websocket.BinaryMessage, data}); err != nil {
						t.Fatal(err)
					}
				}
				return pcm
			}
			zipPiece := func(level uint16, caption string) *captionResult {
				t.Helper()
				pcm := push(level, 8)
				if !streaming {
					pcm = append(pcm, push(0, 24)...)
					policyUpdate(t, s)
					if len(asrPCM) != 1 || !bytes.Equal(<-asrPCM, pcm) {
						t.Fatal("A0 received different PCM")
					}
					return nil
				}

				u := readUpdate()
				if u.caption == nil || u.caption.piece == nil {
					t.Fatalf("expected Zip update, got %+v", u)
				}
				_, code := model.Failure(u.caption.err)
				if code != "configuration_missing" {
					t.Fatalf("unexpected Zip result: %v", u.caption.err)
				}
				before := len(events[inputDelta])
				apply(update{caption: &captionResult{turn: u.caption.turn, piece: u.caption.piece, text: caption}})
				deltas := events[inputDelta]
				if len(deltas) != before+1 || deltas[before]["text"] != s.speech.draft ||
					deltas[before]["turn_id"] != s.speech.id {
					t.Fatal("missing live snapshot before the VAD boundary", deltas)
				}
				pcm = append(pcm, push(0, 24)...)
				piece := u.caption.piece
				if piece.seg == nil {
					t.Fatal("VAD did not close the caption piece")
				}
				var forwarded []byte
				for range len(piece.frames) {
					forwarded = append(forwarded, <-piece.frames...)
				}
				select {
				case _, open := <-piece.frames:
					if open {
						t.Fatal("unexpected buffered caption frame")
					}
				default:
					t.Fatal("VAD did not close the caption frame queue")
				}
				if !bytes.Equal(forwarded, pcm) {
					t.Fatal("A1 received different PCM")
				}
				u.caption.text, u.caption.err = caption, nil
				apply(u)
				result := readUpdate().caption
				if result == nil || result.check == nil {
					t.Fatalf("expected correction update, got %+v", result)
				}
				return result
			}
			accept := func(result *captionResult, caption string) {
				t.Helper()
				if result != nil {
					result.text, result.err = caption, nil
					apply(update{caption: result})
				}
			}
			checkFinals := func(want ...string) {
				t.Helper()
				if len(events[inputCompleted]) != len(want) || len(events["turn.committed"]) != len(want) || len(events["error"]) != 0 {
					t.Fatalf("finals=%v commits=%v errors=%v, want %v", events[inputCompleted], events["turn.committed"], events["error"], want)
				}
				for i, text := range want {
					final, commit := events[inputCompleted][i], events["turn.committed"][i]
					if final["text"] != text || final["turn_id"] != commit["turn_id"] || final["revision"] != commit["revision"] {
						t.Fatalf("final=%v commit=%v, want %q", final, commit, text)
					}
				}
			}

			accept(zipPiece(800, listen), listen)
			if s.policy != "listen_only" || len(peer.parse) != 0 {
				t.Fatal("listen control did not take effect locally")
			}
			old := zipPiece(900, first)
			checkFinals(listen)
			if s.speech == nil || s.intent.active != nil || s.speech.follow != nil {
				t.Fatal("unfinished input admitted work while listening")
			}
			turnID := s.speech.id
			current := zipPiece(1000, second)
			if streaming {
				checkFinals(listen)
				accept(old, resume)
				checkFinals(listen)
				if s.policy != "listen_only" || s.speech == nil || s.speech.id != turnID ||
					s.speech.live.checking != current.check || s.intent.active != nil {
					t.Fatal("late correction changed the active turn or policy")
				}
				_, code := model.Failure(current.err)
				if code != "configuration_missing" {
					t.Fatalf("expected correction failure, got %v", current.err)
				}
				apply(update{caption: current})
				if len(events["turn.committed"]) != 2 || events["turn.committed"][1]["asr_correction"] != "error" {
					t.Fatal("missing fallback diagnostics", events["turn.committed"])
				}
			}
			checkFinals(listen, full)
			if events[inputCompleted][1]["turn_id"] != turnID {
				t.Fatal("continuation started a different turn")
			}
			policyUpdate(t, s)
			if len(peer.parse) != 1 || len(peer.answer) != 0 || len(peer.spoken) != 0 ||
				len(events["response.created"]) != 0 || pcmWrites != 0 || s.policy != "listen_only" {
				t.Fatal("listen-only produced an unsolicited answer")
			}
			parsed := <-peer.parse
			final := events[inputCompleted][1]
			if parsed.Text != full || parsed.Policy != "listen_only" || parsed.Key.TurnID != turnID ||
				parsed.Key.Revision != int(final["revision"].(float64)) || parsed.Key.ScopeVersion != 3 {
				t.Fatal("parser did not receive the bound final", parsed)
			}

			accept(zipPiece(1100, resume), resume)
			accept(zipPiece(1200, full), full)
			checkFinals(listen, full, resume, full)
			for range 3 {
				policyUpdate(t, s)
			}
			if s.policy != "normal" || len(peer.parse) != 1 || len(peer.answer) != 1 || len(peer.spoken) != 1 ||
				len(events["response.created"]) != 1 || pcmWrites != 1 || len(asr.replies) != 0 || peer.generateCalls != 0 {
				t.Fatal("resumed turn did not use the policy answer and synthesis path exactly once")
			}
			if answer := <-peer.answer; answer.Input != full || answer.Key.TurnID != events[inputCompleted][3]["turn_id"] {
				t.Fatal("answer was bound to the wrong turn", answer)
			}
		})
	}
}
