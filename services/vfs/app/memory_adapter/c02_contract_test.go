//go:build cgo

package memoryadapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/session"
)

type c02ObserverSample struct {
	session.Event
	EventID         string `json:"event_id"`
	SessionID       string `json:"session_id"`
	ConversationID  string `json:"conversation_id"`
	ConnectionID    string `json:"connection_id"`
	OriginalCallKey string `json:"original_call_key"`
	TurnID          string `json:"turn_id"`
	SegmentID       string `json:"segment_id"`
	PlayedMS        int64  `json:"played_ms"`
	ClockSegment    string `json:"clock_segment"`
	ErrorBoundMS    *int64 `json:"error_bound_ms"`
	EndConfirmed    bool   `json:"end_confirmed"`
}

func (s c02ObserverSample) observerEvent() session.Event {
	e := s.Event
	e.EventID, e.SessionID, e.ConversationID, e.ConnectionID = s.EventID, s.SessionID, s.ConversationID, s.ConnectionID
	e.OriginalCallKey, e.TurnID, e.SegmentID = s.OriginalCallKey, s.TurnID, s.SegmentID
	e.PlayedMS, e.ClockSegment, e.ErrorBoundMS, e.EndConfirmed = s.PlayedMS, s.ClockSegment, s.ErrorBoundMS, s.EndConfirmed
	return e
}

func TestC02AdapterReplay(t *testing.T) {
	raw, err := os.ReadFile("../../../../contracts/v1/cases/C02.json")
	if err != nil {
		t.Fatal(err)
	}
	var samples struct {
		Valid   []c02ObserverSample
		Invalid []json.RawMessage
	}
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	events := make(map[string]session.Event)
	for _, s := range samples.Valid {
		events[s.EventID] = s.observerEvent()
	}
	var incomplete []session.Event
	for _, raw := range samples.Invalid {
		var id struct {
			EventID string `json:"event_id"`
		}
		if err := json.Unmarshal(raw, &id); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(id.EventID, "s/bad-") && !strings.HasPrefix(id.EventID, "s/bad-end-") {
			var sample c02ObserverSample
			if err := json.Unmarshal(raw, &sample); err != nil {
				t.Fatal(err)
			}
			incomplete = append(incomplete, sample.observerEvent())
		}
	}
	first, prefix := events["s/e-10"], events["s/e-11"]
	resumed, disconnected := events["s/e-13"], events["s/e-14"]
	terminal := events["s/e-15"]
	for _, tc := range []struct {
		name      string
		before    []session.Event
		want      session.Event
		wantTurns int
		played    bool
		end       session.Event
	}{
		{"sentence_render_cursor", []session.Event{first, prefix, prefix}, first, 1, true, terminal},
		{"estimated_or_incomplete", append([]session.Event{first, events["s/e-2"], events["s/e-16"], events["s/e-19"]}, incomplete...), first, 1, false, terminal},
		{"disconnect_then_resume", []session.Event{first, disconnected, disconnected, resumed, prefix}, resumed, 2, false, terminal},
		{"resume_expiry", []session.Event{disconnected, first}, first, 1, false, events["s/e-20"]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.binding.OriginalCallKey = first.OriginalCallKey
			if err := f.reg.Bind(f.binding.OriginalCallKey, f.scope); err != nil {
				t.Fatal(err)
			}
			a := f.attach(t)
			forged := first
			forged.OriginalCallKey, forged.EventID = "foreign-call", "foreign-final"
			a.Observe(forged)
			if view, err := a.Recent(""); err != nil || len(view.Recent) != 0 {
				t.Fatal("foreign original call reached the window", view, err)
			}
			for _, e := range tc.before {
				if e.ConnectionID == resumed.ConnectionID {
					e.SessionID, e.ConversationID = "resumed-session", "resumed-conversation"
				}
				a.Observe(e)
			}
			wantPlayed := ""
			if tc.played {
				wantPlayed = prefix.Text
			}
			view, err := a.Recent(tc.want.Text)
			if err != nil || len(view.Recent) != tc.wantTurns || view.Recent[tc.wantTurns-1].ID != tc.want.TurnID {
				t.Fatal("incorrect recent turns", view, err)
			}
			for _, turn := range view.Recent {
				if turn.Played != wantPlayed {
					t.Fatal("incorrect played prefix", view)
				}
			}
			a.Observe(tc.end)
			a.Observe(tc.end)
			late := resumed
			late.EventID, late.TurnID = "late-final", "late-turn"
			a.Observe(late)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			out, err := a.Wait(ctx)
			if err != nil || out != (Outcome{Queued: tc.wantTurns, Processed: tc.wantTurns, EndConfirmed: true}) {
				t.Fatal("incorrect final handoff", out, err)
			}
			if _, err := a.Recent(""); !errors.Is(err, access.ErrDenied) {
				t.Fatal("ended call retained an accessible window", err)
			}
		})
	}
}
