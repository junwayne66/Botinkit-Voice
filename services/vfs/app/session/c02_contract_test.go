package session

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

type c02Fact struct {
	Kind            string
	EventID         string `json:"event_id"`
	OriginalCallKey string `json:"original_call_key"`
	ConnectionID    string `json:"connection_id"`
	Text            string
	Policy          string
	Final           bool
	EndConfirmed    bool   `json:"end_confirmed"`
	EndBasis        string `json:"end_basis"`
	EndVersion      int64  `json:"end_version"`
	Reason          string
	Revision        int
	InputEpoch      uint16 `json:"input_epoch"`
	Epoch           uint16
	AckSeq          int64 `json:"ack_seq"`
	PositionMS      int64 `json:"position_ms"`
	PlayedMS        int64 `json:"played_ms"`
	Alignment       string
	Method          string
	ClockSegment    string `json:"clock_segment"`
	ErrorBoundMS    *int64 `json:"error_bound_ms"`
}

func c02Cases(t *testing.T) (map[string]c02Fact, c02Replays) {
	t.Helper()
	data, err := os.ReadFile("../../../../contracts/v1/cases/C02.json")
	if err != nil {
		t.Fatal(err)
	}
	var suite c02Replays
	if err := json.Unmarshal(data, &suite); err != nil {
		t.Fatal(err)
	}
	events := make(map[string]c02Fact)
	for _, event := range suite.Valid {
		events[event.EventID] = event
	}
	return events, suite
}

type c02Replays struct {
	Valid    []c02Fact
	Invalid  []json.RawMessage
	Producer []struct {
		Name         string
		Events       []string
		RespondCalls int `json:"respond_calls"`
	} `json:"producer_replays"`
	Consumer []struct {
		Name                      string
		Unvalidated               bool
		Deliver, Accept, Rejected []string
		ConfirmedEnds             int      `json:"confirmed_ends"`
		PlayedTexts               []string `json:"played_texts"`
	} `json:"consumer_replays"`
}

func TestC02ProducerObserverReplay(t *testing.T) {
	events, suite := c02Cases(t)
	for _, tc := range suite.Producer {
		t.Run(tc.Name, func(t *testing.T) {
			wantFinal := events[tc.Events[0]]
			provider := scripted(wantFinal.Text)
			h := openCall(t, provider, "")
			h.snapshots("final_only")
			var turn, reply fields
			if wantFinal.Kind == "CallEnded" {
				h.begin(0)
				h.samples(0, 0, 12)
				close(h.in)
				h.wait()
			} else {
				h.submit(wantFinal.InputEpoch)
				turn = h.final(wantFinal.InputEpoch, wantFinal.Text, wantFinal.Revision)
				switch wantFinal.Policy {
				case "listen_only":
					h.next("conversation.response_policy")
				case "normal":
					reply = h.output()
					played := events[tc.Events[1]]
					for range 2 {
						h.command("playback.stopped", fields{"epoch": reply["epoch"], "response_id": reply["response_id"], "item_id": reply["item_id"],
							"reason": played.Reason, "ack_seq": played.AckSeq, "position_ms": played.PositionMS, "played_ms": played.PlayedMS,
							"alignment": played.Alignment, "method": played.Method, "clock_segment": played.ClockSegment, "error_bound_ms": played.ErrorBoundMS})
						h.ack()
					}
				}
				h.end()
			}
			if len(h.evidence) != len(tc.Events) || len(provider.replies) != tc.RespondCalls {
				t.Fatalf("observed %d facts and %d response calls", len(h.evidence), len(provider.replies))
			}
			var prev Event
			for i, id := range tc.Events {
				got, want := <-h.evidence, events[id]
				if got.EventID == "" || got.EventID == prev.EventID || got.OccurredAt.IsZero() || got.OccurredAt.Before(prev.OccurredAt) ||
					got.ConnectionID == "" || i > 0 && got.ConnectionID != prev.ConnectionID ||
					got.SessionID != "s-gold" || got.ConversationID != "gold" || got.OriginalCallKey != "s-gold/gold" {
					t.Fatalf("observer binding/order: %+v after %+v", got, prev)
				}
				if got.Kind != want.Kind || got.Text != want.Text || got.Policy != want.Policy || got.Revision != want.Revision || got.InputEpoch != want.InputEpoch ||
					got.Final != want.Final || got.EndConfirmed != want.EndConfirmed || got.Reason != want.Reason || got.Epoch != want.Epoch ||
					got.AckSeq != want.AckSeq || got.PositionMS != want.PositionMS || got.PlayedMS != want.PlayedMS ||
					got.Alignment != want.Alignment || got.Method != want.Method || got.ClockSegment != want.ClockSegment ||
					(got.ErrorBoundMS == nil) != (want.ErrorBoundMS == nil) || got.ErrorBoundMS != nil && *got.ErrorBoundMS != *want.ErrorBoundMS {
					t.Fatalf("%s: got %+v, want %+v", id, got, want)
				}
				if got.Kind != "CallEnded" && (got.TurnID != turn["turn_id"] || got.SegmentID != turn["segment_id"]) {
					t.Fatalf("fact lost final turn identity: %+v", got)
				}
				if got.Kind == "PlaybackPrefix" && (got.ResponseID != reply["response_id"] || got.ItemID != reply["item_id"]) {
					t.Fatalf("playback fact lost reply identity: %+v", got)
				}
				prev = got
			}
		})
	}
}

// This sink models delivery of immutable facts only. Use a real consumer's own
// port for authorization, persistence, and downstream effects.
func TestC02ConsumerFixtureReplay(t *testing.T) {
	events, suite := c02Cases(t)
	// Replay unsafe legacy payloads even when the current schema rejects them.
	unvalidated := make(map[string]json.RawMessage)
	for _, raw := range suite.Invalid {
		var ref struct {
			EventID string `json:"event_id"`
		}
		if err := json.Unmarshal(raw, &ref); err != nil {
			t.Fatal(err)
		}
		unvalidated[ref.EventID] = raw
	}
	for _, tc := range suite.Consumer {
		t.Run(tc.Name, func(t *testing.T) {
			seen := make(map[string]bool)
			ended := make(map[string]bool)
			var accepted, rejected, played []string
			for _, id := range tc.Deliver {
				var e c02Fact
				var ok bool
				if tc.Unvalidated {
					raw, exists := unvalidated[id]
					ok = exists
					if ok {
						if err := json.Unmarshal(raw, &e); err != nil {
							t.Fatal(err)
						}
					}
				} else {
					e, ok = events[id]
				}
				if !ok {
					t.Fatal("unknown event", id)
				}
				if seen[e.EventID] {
					continue
				}
				seen[e.EventID] = true
				if ended[e.OriginalCallKey] {
					rejected = append(rejected, e.EventID)
					continue
				}
				accepted = append(accepted, e.EventID)
				switch e.Kind {
				case "CallEnded":
					if e.EndConfirmed && e.EndVersion > 0 && (e.EndBasis == "explicit_hangup" || e.EndBasis == "resume_expired") {
						ended[e.OriginalCallKey] = true
					}
				case "PlaybackPrefix":
					if e.Text != "" && (e.Alignment == "word" || e.Alignment == "sentence") &&
						(e.Method == "render_cursor" || e.Method == "output_timestamp" || e.Method == "loopback") &&
						e.ClockSegment != "" && e.ErrorBoundMS != nil && *e.ErrorBoundMS >= 0 {
						played = append(played, e.Text)
					}
				}
			}
			if !slices.Equal(accepted, tc.Accept) || !slices.Equal(rejected, tc.Rejected) || !slices.Equal(played, tc.PlayedTexts) || len(ended) != tc.ConfirmedEnds {
				t.Fatalf("accepted %v, rejected %v, played %v, ended %v", accepted, rejected, played, ended)
			}
		})
	}
}
