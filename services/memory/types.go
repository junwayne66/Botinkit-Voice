// Package memory implements a single-authority profile store and bounded
// conversational working set. It has no dependency on a voice transport.
package memory

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrDenied   = errors.New("memory access denied")
	ErrInvalid  = errors.New("invalid memory event")
	ErrConflict = errors.New("memory revision conflict")
	ErrStorage  = errors.New("memory storage unavailable")
	ErrCapacity = errors.New("memory quota reached")
	ErrNoSync   = errors.New("memory synchronization unavailable")
)

type Tx interface {
	Exec(query string, args ...any) (int64, error)
	Query(query string, args ...any) ([][]string, error)
}

type DB[T Tx] interface {
	Read(context.Context, func(T) error) error
	Write(context.Context, func(T) error) error
}

// Scope comes from the trusted caller. Check can invalidate a captured grant
// while a transaction waits. Callers must not unmarshal this from untrusted input.
type Scope struct {
	Subject        string                    `json:"subject"`
	Workspace      string                    `json:"workspace"`
	Purpose        string                    `json:"purpose"`
	Version        int64                     `json:"version"`
	AuthorityEpoch int64                     `json:"authority_epoch"`
	Verified       bool                      `json:"verified"`
	Consent        bool                      `json:"consent"`
	Private        bool                      `json:"private"`
	ExpiresAt      time.Time                 `json:"expires_at"`
	Actions        []string                  `json:"actions"`
	Sources        []string                  `json:"sources"`
	Check          func(action string) error `json:"-"`
}

// Confirmed means an attributed, approved user assertion. Playback and
// third-party statements cannot be converted to this evidence by the kernel.
type Event struct {
	EventID     string    `json:"event_id"`
	SourceID    string    `json:"source_id"`
	TurnID      string    `json:"turn_id"`
	Revision    int64     `json:"revision"`
	Text        string    `json:"text"`
	Final       bool      `json:"final"`
	Confirmed   bool      `json:"confirmed"`
	RetainUntil time.Time `json:"retain_until"`
}

type Fact struct {
	ID          string    `json:"id"`
	Key         string    `json:"key"`
	Value       string    `json:"value"`
	Kind        string    `json:"kind"`
	Version     int64     `json:"version"`
	EventID     string    `json:"event_id"`
	TurnID      string    `json:"turn_id"`
	Revision    int64     `json:"revision"`
	SourceID    string    `json:"source_id"`
	Evidence    string    `json:"evidence"`
	RetainUntil time.Time `json:"retain_until"`
	Cold        bool      `json:"cold"`
	Protected   bool      `json:"protected"`
}

type Query struct {
	RequestID string `json:"request_id,omitempty"`
	Text      string `json:"text"`
	Limit     int    `json:"limit,omitempty"`
}

type Snapshot struct {
	RequestID string `json:"request_id,omitempty"`
	Facts     []Fact `json:"facts"`
	Watermark int64  `json:"watermark"`
	Clarify   bool   `json:"clarify"`
}

type Correction struct {
	RequestID       string `json:"request_id"`
	FactID          string `json:"fact_id"`
	ExpectedVersion int64  `json:"expected_version"`
	Value           string `json:"value"`
	Event           Event  `json:"event"`
}

type Deletion struct {
	RequestID       string `json:"request_id"`
	FactID          string `json:"fact_id,omitempty"`
	SourceID        string `json:"source_id,omitempty"`
	ExpectedVersion int64  `json:"expected_version,omitempty"`
}

func isText(s string, limit int) bool {
	return utf8.ValidString(s) && strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= limit
}
func ids(values ...string) bool {
	for _, v := range values {
		if !isText(v, 256) {
			return false
		}
	}
	return true
}

func (s Scope) permits(action string, now time.Time) bool {
	return s.Verified && s.Consent && s.Version > 0 && s.AuthorityEpoch > 0 && now.Before(s.ExpiresAt) && ids(s.Subject, s.Workspace, s.Purpose) && len(s.Sources) > 0 && slices.Contains(s.Actions, action) && (action != "memory.manage" || s.Private) && (s.Check == nil || s.Check(action) == nil)
}

func (ev Event) valid(s Scope, now time.Time) bool {
	return ev.Final && ev.Confirmed && ev.Revision > 0 && ids(ev.EventID, ev.TurnID, ev.SourceID) && isText(ev.Text, 2048) && slices.Contains(s.Sources, ev.SourceID) && ev.RetainUntil.After(now)
}

// No synchronization capability is advertised by this transport-free engine.
func (e *Engine) Sync(context.Context, Scope) error { return ErrNoSync }
