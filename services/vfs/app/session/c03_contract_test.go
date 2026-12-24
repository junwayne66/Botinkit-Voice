package session

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func c03SessionCases(t *testing.T, dst any) {
	t.Helper()
	b, err := os.ReadFile("../../../../contracts/v1/cases/C03.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		t.Fatal(err)
	}
}

func TestC03CapabilityAdmissionReplay(t *testing.T) {
	var suite struct {
		Valid   []json.RawMessage
		Replays []struct {
			Name, Capability, Expect string
			Record                   int
			StageCalls               int `json:"stage_calls"`
		} `json:"capability_replays"`
	}
	c03SessionCases(t, &suite)
	for _, tc := range suite.Replays {
		t.Run(tc.Name, func(t *testing.T) {
			var record struct {
				Kind          string
				Capabilities  map[string]string
				ProbeEvidence string `json:"probe_evidence"`
			}
			if err := json.Unmarshal(suite.Valid[tc.Record], &record); err != nil {
				t.Fatal(err)
			}
			if record.Kind != "Capabilities" || record.Capabilities[tc.Capability] != "supported" {
				t.Fatal("replay requires a static support declaration", record)
			}
			outcome, stageCalls := "denied", 0
			if record.ProbeEvidence == "verified" {
				outcome = "admitted"
				stageCalls++
			}
			if outcome != tc.Expect || stageCalls != tc.StageCalls {
				t.Fatalf("admission %q, stage calls %d; want %q, %d", outcome, stageCalls, tc.Expect, tc.StageCalls)
			}
		})
	}
}

func TestC03SessionConsumerReplay(t *testing.T) {
	var suite struct {
		Replays []struct {
			Name, Draft, Late string
			Epoch             uint16
		} `json:"session_replays"`
	}
	c03SessionCases(t, &suite)
	for _, tc := range suite.Replays {
		t.Run(tc.Name, func(t *testing.T) {
			s, speech, piece, messages := liveSession(t)
			provider := s.provider.(liveFixture)
			var facts []Event
			s.observer = func(e Event) { facts = append(facts, e) }
			switch tc.Name {
			case "late_correction":
				s.capture.epoch, speech.epoch, s.origin = tc.Epoch, tc.Epoch, int64(tc.Epoch)
				speech.draft, piece.text, piece.final = tc.Draft, tc.Draft, true
				ctx, cancel := context.WithCancel(speech.live.ctx)
				defer cancel()
				job := &checkJob{stop: cancel, started: time.Now(), deadline: time.Now().Add(time.Second), revision: speech.revision}
				speech.live.checking = job
				if err := s.control("input_audio.started", fields{"epoch": json.Number(strconv.Itoa(int(tc.Epoch) + 1)), "first_ts": json.Number("0")}); err != nil {
					t.Fatal(err)
				}
				if ctx.Err() != context.Canceled || s.capture.epoch != tc.Epoch+1 {
					t.Fatal("capture replacement did not cancel the old correction")
				}
				before := len(*messages)
				if err := s.apply(update{caption: &captionResult{turn: speech.live, check: job, text: tc.Late}}); err != nil {
					t.Fatal(err)
				}
				if len(*messages) != before || len(facts) != 0 || len(provider.replies) != 0 {
					t.Fatal("late correction reached the wire, observer or Respond")
				}
			case "cancel_tail":
				var binaryWrites int
				write := s.write
				s.write = func(kind int, data []byte) error {
					if kind == websocket.BinaryMessage {
						binaryWrites++
					}
					return write(kind, data)
				}
				ctx, old, err := s.startReply(speech, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.control("response.cancel", fields{"epoch": json.Number(strconv.Itoa(int(old.epoch))), "response_id": old.ids["response_id"]}); err != nil {
					t.Fatal(err)
				}
				if ctx.Err() != context.Canceled || s.reply != nil || len(*messages) != 3 ||
					(*messages)[1]["type"] != "output_audio_buffer.clear" || (*messages)[2]["status"] != "cancelled" {
					t.Fatal("cancel did not release the old reply", *messages)
				}
				_, current, err := s.startReply(speech, nil)
				if err != nil {
					t.Fatal(err)
				}
				before := len(*messages)
				for _, u := range []update{
					{owner: old, kind: "response.output_audio_transcript.delta", fields: fields{"delta": tc.Late}},
					{owner: old, audio: make([]byte, headerLen+960)},
					{owner: old, kind: "response.done", fields: fields{"status": "completed"}},
				} {
					if err := s.apply(u); err != nil {
						t.Fatal(err)
					}
				}
				if len(*messages) != before || binaryWrites != 0 || len(facts) != 0 || s.reply != current {
					t.Fatal("tail leaked to the wire or affected the replacement reply")
				}
			default:
				t.Fatal("unknown replay", tc.Name)
			}
		})
	}
}
