package session

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/access"
)

type c03IntentReplay struct {
	Name, Input, Request, Expect string
	ParserReply                  string `json:"parser_reply"`
	PeerReply                    string `json:"peer_reply"`
	Restrictions                 string
	ScopeSource                  string `json:"scope_source"`
	ParseCalls                   int    `json:"parse_calls"`
	HandoffCalls                 int    `json:"handoff_calls"`
	ModelCalls                   int    `json:"model_calls"`
	Proposals, Playback          int
	AdvanceMS                    int    `json:"advance_ms"`
	CurrentGeneration            int    `json:"current_generation"`
	CurrentConversation          string `json:"current_conversation"`
	Cancel, Repeat               bool
}

type c03Permission struct {
	Purpose      string
	ScopeVersion int64 `json:"scope_version"`
	Permitted    bool
}

type c03IntentInput struct {
	Kind, Text string
	Key        struct {
		OriginalCallKey      string `json:"original_call_key"`
		ConversationID       string `json:"conversation_id"`
		ConnectionGeneration int    `json:"connection_generation"`
		TurnID               string `json:"turn_id"`
		RequestID            string `json:"request_id"`
		Revision             int
		InputEpoch           uint16 `json:"input_epoch"`
		PolicyVersion        int    `json:"policy_version"`
		ScopeVersion         int64  `json:"scope_version"`
		Deadline             time.Time
	}
	Permission c03Permission
}

type c03Handoff struct {
	Kind       string
	DecisionID string `json:"decision_id"`
	Key        struct {
		OriginalCallKey             string `json:"original_call_key"`
		ConversationID              string `json:"conversation_id"`
		ConnectionGeneration        int    `json:"connection_generation"`
		TurnID, RequestID, IntentID string
		Revision, PolicyVersion     int
		InputEpoch                  uint16 `json:"input_epoch"`
		ScopeVersion                int64
		Deadline                    time.Time
	}
	Restrictions          json.RawMessage
	Purpose, Text, Reason string
}

// Only the fixture transport owns these receipts. The future planner and
// session policy can use the same vectors without importing each other.
type c03FixturePeer struct {
	calls          int
	requestID      string
	request, reply json.RawMessage
}

func (p *c03FixturePeer) send(id string, request json.RawMessage, respond func() json.RawMessage) (json.RawMessage, string) {
	if p.requestID == id {
		if !bytes.Equal(p.request, request) {
			return nil, "conflict"
		}
		return p.reply, ""
	}
	p.calls++
	p.requestID, p.request, p.reply = id, request, respond()
	return p.reply, ""
}

func c03C04Cases(t *testing.T) (access.Scope, int64) {
	t.Helper()
	data, err := os.ReadFile("../../../../contracts/v1/cases/C04.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Replay struct {
			Scope  access.Scope
			Change struct {
				ScopeVersion int64 `json:"scope_version"`
			}
			ScopeTTL int64 `json:"scope_ttl_ms"`
		}
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	scope := fixture.Replay.Scope
	scope.ExpiresAt = time.Now().Add(time.Duration(fixture.Replay.ScopeTTL) * time.Millisecond)
	if err := scope.Require("task.read"); err != nil {
		t.Fatal("C04 task scope is not active", err)
	}
	return scope, fixture.Replay.Change.ScopeVersion
}

func TestC03IntentAndHandoffFixtureReplay(t *testing.T) {
	var suite struct {
		Valid   []json.RawMessage
		Records map[string]int    `json:"intent_records"`
		Replays []c03IntentReplay `json:"intent_replays"`
	}
	c03SessionCases(t, &suite)
	c04Scope, revokedVersion := c03C04Cases(t)
	answerPermission := c03Permission{
		Purpose: c04Scope.Purpose, ScopeVersion: c04Scope.Version,
		Permitted: c04Scope.Require("model.answer") == nil,
	}
	for _, tc := range suite.Replays {
		t.Run(tc.Name, func(t *testing.T) {
			get := func(name string) json.RawMessage {
				t.Helper()
				i, ok := suite.Records[name]
				if !ok || i < 0 || i >= len(suite.Valid) {
					t.Fatal("missing fixture", name)
				}
				return suite.Valid[i]
			}
			decode := func(data json.RawMessage, dst any) {
				t.Helper()
				if err := json.Unmarshal(data, dst); err != nil {
					t.Fatal(err)
				}
			}
			var input c03IntentInput
			restrictions := tc.Restrictions
			if restrictions == "" {
				restrictions = "restrictions"
			}
			var limits struct {
				Key          json.RawMessage
				Restrictions []struct {
					Evidence []struct {
						Span [2]int
						Text string
					}
				}
			}
			var inputEnvelope struct{ Key json.RawMessage }
			if tc.Input != "" {
				decode(get(tc.Input), &input)
				decode(get(tc.Input), &inputEnvelope)
				decode(get(restrictions), &limits)
				if input.Kind != "IntentInput" || !bytes.Equal(inputEnvelope.Key, limits.Key) || len(limits.Restrictions) == 0 {
					t.Fatal("Inspect restrictions lost the original request binding")
				}
				for _, limit := range limits.Restrictions {
					for _, span := range limit.Evidence {
						text := []rune(input.Text)
						start, end := span.Span[0], span.Span[1]
						if start < 0 || end <= start || end > len(text) || string(text[start:end]) != span.Text {
							t.Fatal("restriction evidence differs from the final transcript", span)
						}
					}
				}
			}
			var parser, peer c03FixturePeer
			var modelCalls, proposals, playback int
			var publishedRequest string
			s, speech, _, messages := liveSession(t)
			write := s.write
			s.write = func(kind int, data []byte) error {
				if kind == websocket.BinaryMessage {
					playback++
				}
				return write(kind, data)
			}
			parse := func(data, restrictions json.RawMessage) json.RawMessage {
				request, err := json.Marshal([]json.RawMessage{data, restrictions})
				if err != nil {
					t.Fatal(err)
				}
				reply, status := parser.send(input.Key.RequestID, request, func() json.RawMessage {
					if !bytes.Equal(data, get("intent_input")) || !bytes.Equal(restrictions, get("restrictions")) {
						t.Fatal("parser received a changed input or restrictions")
					}
					return get(tc.ParserReply)
				})
				if status != "" {
					t.Fatal(status)
				}
				return reply
			}
			replay := func() string {
				if tc.Input != "" {
					permission := input.Permission
					if tc.ScopeSource == "C04.replay.change" {
						projected := c03Permission{
							Purpose: "intent_parse", ScopeVersion: c04Scope.Version,
							Permitted: c04Scope.Require("intent_parse") == nil,
						}
						if permission != projected || input.Key.ScopeVersion != revokedVersion {
							t.Fatal("input does not replay the stale C04 projection", permission)
						}
					}
					if permission.ScopeVersion != input.Key.ScopeVersion {
						return "stale"
					}
					if !permission.Permitted {
						return "not_permitted"
					}
					var candidate struct{ Kind, Reason string }
					decode(parse(get(tc.Input), get(restrictions)), &candidate)
					if candidate.Kind == "ParseFailure" {
						return candidate.Reason
					}
					if candidate.Kind != "IntentFrame" {
						t.Fatal("missing candidate", candidate)
					}
				}
				// The R3 decision is fixture data supplied at the handoff boundary.
				request := get(tc.Request)
				var outgoing c03Handoff
				decode(request, &outgoing)
				k, origin := outgoing.Key, input.Key
				if tc.Input != "" {
					if k.OriginalCallKey != origin.OriginalCallKey || k.TurnID != origin.TurnID || k.Revision != origin.Revision ||
						k.ConversationID != origin.ConversationID || k.ConnectionGeneration != origin.ConnectionGeneration ||
						k.InputEpoch != origin.InputEpoch || k.PolicyVersion != origin.PolicyVersion || k.ScopeVersion != origin.ScopeVersion || !k.Deadline.Equal(origin.Deadline) {
						t.Fatalf("handoff key %+v does not bind input key %+v", k, origin)
					}
					var carried any
					decode(outgoing.Restrictions, &carried)
					var original struct{ Restrictions any }
					decode(get(restrictions), &original)
					carriedJSON, _ := json.Marshal(carried)
					originalJSON, _ := json.Marshal(original.Restrictions)
					if !bytes.Equal(carriedJSON, originalJSON) {
						t.Fatal("handoff changed the restrictions")
					}
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				answerModel := func() json.RawMessage {
					modelCalls++
					return get(tc.PeerReply)
				}
				respond := func() json.RawMessage {
					if tc.Cancel {
						defer cancel()
					}
					if outgoing.Kind != "AnswerRequest" {
						return get(tc.PeerReply)
					}
					if tc.ScopeSource == "C04.replay.scope" {
						if k.ScopeVersion != answerPermission.ScopeVersion || outgoing.Purpose != answerPermission.Purpose {
							t.Fatal("answer request does not bind the C04 scope")
						}
						if !answerPermission.Permitted {
							return get(tc.PeerReply)
						}
					}
					return answerModel()
				}
				reply, status := peer.send(k.RequestID, request, respond)
				if status != "" {
					t.Fatal("first handoff rejected by the fixture transport", status)
				}
				var incoming c03Handoff
				decode(reply, &incoming)
				if incoming.Key != outgoing.Key || incoming.DecisionID != outgoing.DecisionID {
					t.Fatal("candidate lost the caller's binding")
				}
				if tc.Repeat {
					repeated, status := peer.send(k.RequestID, request, func() json.RawMessage {
						t.Fatal("unexpected duplicate peer call")
						return nil
					})
					if status != "" || !bytes.Equal(reply, repeated) {
						t.Fatal("replay lost original result", status)
					}
					var changed map[string]any
					decode(request, &changed)
					changed["input"] = "同键异参"
					body, _ := json.Marshal(changed)
					if _, status := peer.send(k.RequestID, body, respond); status != "conflict" {
						t.Fatal("same request ID with changed input was not rejected")
					}
				}
				if ctx.Err() == context.Canceled {
					return "canceled"
				}
				current := k
				if tc.CurrentGeneration != 0 {
					current.ConnectionGeneration = tc.CurrentGeneration
				}
				if tc.CurrentConversation != "" {
					current.ConversationID = tc.CurrentConversation
				}
				observed := k.Deadline.Add(-time.Second).Add(time.Duration(tc.AdvanceMS) * time.Millisecond)
				if incoming.Key != current || !observed.Before(current.Deadline) {
					return "stale"
				}
				if incoming.Kind == "HandoffFailure" {
					return incoming.Reason
				}
				if publishedRequest == k.RequestID {
					return incoming.Kind
				}
				switch incoming.Kind {
				case "Proposal":
					proposals++
				case "AnswerCandidate":
					c03PlayCandidate(t, s, speech, incoming.Text)
				default:
					t.Fatal("unexpected peer reply", incoming.Kind)
				}
				publishedRequest = k.RequestID
				return incoming.Kind
			}
			got := replay()
			if tc.Repeat && replay() != got {
				t.Fatal("final replay changed the original outcome")
			}
			if got != tc.Expect || parser.calls != tc.ParseCalls || peer.calls != tc.HandoffCalls {
				t.Fatalf("outcome %q, parser %d, handoff %d; want %q, %d, %d", got, parser.calls, peer.calls, tc.Expect, tc.ParseCalls, tc.HandoffCalls)
			}
			if modelCalls != tc.ModelCalls || proposals != tc.Proposals || playback != tc.Playback ||
				len(*messages) != 2*tc.Playback || len(s.provider.(liveFixture).replies) != 0 {
				t.Fatalf("model/proposals/PCM/text/fallback = %d/%d/%d/%d/%d, want %d/%d/%d/%d/0",
					modelCalls, proposals, playback, len(*messages), len(s.provider.(liveFixture).replies),
					tc.ModelCalls, tc.Proposals, tc.Playback, 2*tc.Playback)
			}
		})
	}
}

func c03PlayCandidate(t *testing.T, s *session, speech *speech, text string) {
	t.Helper()
	_, r, err := s.startReply(speech, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.apply(update{owner: r, kind: "response.output_audio_transcript.delta", fields: fields{"delta": text}}); err != nil {
		t.Fatal(err)
	}
	if err := s.apply(update{owner: r, audio: frame(r.epoch, 0, make([]byte, 960), 0)}); err != nil {
		t.Fatal(err)
	}
}
