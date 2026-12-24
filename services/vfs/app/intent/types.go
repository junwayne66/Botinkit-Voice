// Package intent extracts semantic candidates and restrictions from a bound final transcript.
package intent

import (
	"context"
	"time"
)

type Key struct {
	OriginalCallKey      string    `json:"original_call_key"`
	ConversationID       string    `json:"conversation_id"`
	TurnID               string    `json:"turn_id"`
	Revision             int       `json:"revision"`
	InputEpoch           uint16    `json:"input_epoch"`
	ConnectionGeneration int       `json:"connection_generation"`
	RequestID            string    `json:"request_id"`
	ParseVersion         int       `json:"parse_version"`
	PolicyVersion        int       `json:"policy_version"`
	ScopeVersion         int64     `json:"scope_version"`
	Deadline             time.Time `json:"deadline"`
}

// Span uses half-open Unicode code point offsets in the original transcript.
type Span [2]int

type Evidence struct {
	Span Span   `json:"span"`
	Text string `json:"text"`
}

type Mode struct {
	Interaction     string `json:"interaction"`
	Policy          string `json:"policy"`
	Strict          bool   `json:"strict"`
	Waiting         bool   `json:"waiting"`
	InviteCondition string `json:"invite_condition,omitempty"`
}

type Permission struct {
	Purpose      string `json:"purpose"`
	ScopeVersion int64  `json:"scope_version"`
	Permitted    bool   `json:"permitted"`
}

type VisibleRef struct {
	Ref     string `json:"ref"`
	Version int    `json:"version"`
}

// IntentInput is the host's immutable projection of one final transcript.
type IntentInput struct {
	Kind         string       `json:"kind"`
	Key          Key          `json:"key"`
	Text         string       `json:"text"`
	Mode         Mode         `json:"mode"`
	Source       string       `json:"source"`
	Addressee    string       `json:"addressee"`
	Disputed     []Span       `json:"disputed"`
	VisibleRefs  []VisibleRef `json:"visible_refs"`
	Permission   Permission   `json:"permission"`
	Capabilities []string     `json:"capabilities"`
}

type Restriction struct {
	Target      string     `json:"target"`
	Purpose     string     `json:"purpose"`
	Evidence    []Evidence `json:"evidence"`
	Uncertainty string     `json:"uncertainty"`
}

type Restrictions struct {
	Kind         string        `json:"kind"`
	Key          Key           `json:"key"`
	Restrictions []Restriction `json:"restrictions"`
}

type IntentFrame struct {
	Kind     string    `json:"kind"`
	Segments []Segment `json:"segments"`
	Key      Key       `json:"-"` // Bound by Parse, outside the C03 model frame.
}

type Segment struct {
	ID        string `json:"id"`
	Span      Span   `json:"span"`
	Source    string `json:"source"`
	Addressee string `json:"addressee"`
	Force     string `json:"force"`
	Acts      []Act  `json:"acts"`
}

type Act struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	TargetRef string     `json:"target_ref,omitempty"`
	Slots     []Slot     `json:"slots"`
	Links     []Link     `json:"links"`
	Evidence  []Evidence `json:"evidence"`
	Status    string     `json:"status"`
	Score     *float64   `json:"score,omitempty"`
}

type Slot struct {
	Name     string     `json:"name"`
	Span     Span       `json:"span"`
	Raw      string     `json:"raw"`
	Value    *string    `json:"value"`
	Evidence []Evidence `json:"evidence"`
}

type Link struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
}

type ParseFailure string

func (f ParseFailure) Error() string { return string(f) }

const (
	ErrNotPermitted  ParseFailure = "not_permitted"
	ErrTimeout       ParseFailure = "timeout"
	ErrCanceled      ParseFailure = "canceled"
	ErrUnavailable   ParseFailure = "unavailable"
	ErrInvalidOutput ParseFailure = "invalid_output"
	ErrStale         ParseFailure = "stale"
)

// ModelInput contains the bounded text projection for one C03 parse call.
type ModelInput struct {
	Text         string        `json:"text"`
	Mode         Mode          `json:"mode"`
	Source       string        `json:"source"`
	Addressee    string        `json:"addressee"`
	Disputed     []Span        `json:"disputed"`
	VisibleRefs  []VisibleRef  `json:"visible_refs"`
	Capabilities []string      `json:"capabilities"`
	Restrictions []Restriction `json:"restrictions"`
}

// TextParser returns a single C03 IntentFrame or ParseFailure JSON object.
type TextParser func(context.Context, ModelInput) (string, error)

// Parser is stateless. CurrentKey reads the host's live binding. A nil Now uses
// the system clock. The host owns replay deduplication and final acceptance.
type Parser struct {
	CurrentKey func() Key
	Now        func() time.Time
	Model      TextParser
}
