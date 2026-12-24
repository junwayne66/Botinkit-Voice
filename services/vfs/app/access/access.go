// Package access binds trusted identity results to server-owned call keys.
// A device ticket, a transcript, or a client-supplied subject is not a grant.
package access

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var ErrDenied = errors.New("access denied")

type Scope struct {
	Subject      string    `json:"subject"`
	Workspace    string    `json:"workspace"`
	Device       string    `json:"device"`
	Purpose      string    `json:"purpose"`
	Version      int64     `json:"version"`
	ExpiresAt    time.Time `json:"expires_at"`
	Actions      []string  `json:"actions"`
	Sources      []string  `json:"sources"`
	Destinations []string  `json:"destinations"`
	Verified     bool      `json:"verified"`
	Private      bool      `json:"private"`
	revoked      *atomic.Bool
}

func (s Scope) active() bool {
	return s.Verified && s.Subject != "" && s.Workspace != "" && s.Device != "" && s.Purpose != "" && s.Version > 0 && time.Now().Before(s.ExpiresAt) && (s.revoked == nil || !s.revoked.Load())
}
func (s Scope) Require(a string) error {
	if !s.active() || a == "" || !slices.Contains(s.Actions, a) {
		return ErrDenied
	}
	return nil
}
func (s Scope) AllowsSource(v string) bool {
	return s.active() && v != "" && slices.Contains(s.Sources, v)
}
func (s Scope) AllowsDestination(v string) bool {
	return s.active() && v != "" && slices.Contains(s.Destinations, v)
}
func (s Scope) clone() Scope {
	s.Actions = slices.Clone(s.Actions)
	s.Sources = slices.Clone(s.Sources)
	s.Destinations = slices.Clone(s.Destinations)
	return s
}

type Registry struct {
	mu    sync.RWMutex
	calls map[string]Scope
}

func NewRegistry() *Registry { return &Registry{calls: make(map[string]Scope)} }

// Bind is called only by the trusted verifier. A replacement invalidates all
// issued views of the old grant, including those held by a worker.
func (r *Registry) Bind(call string, s Scope) error {
	if call == "" || !s.active() {
		return ErrDenied
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.calls[call]
	if s.Version <= old.Version {
		return ErrDenied
	}
	if old.revoked != nil {
		old.revoked.Store(true)
	}
	s.revoked = &atomic.Bool{}
	r.calls[call] = s.clone()
	return nil
}
func (r *Registry) Resolve(call, action string) (Scope, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s := r.calls[call]
	if err := s.Require(action); err != nil {
		return Scope{}, err
	}
	return s.clone(), nil
}
func (r *Registry) Revoke(call string, version int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.calls[call]
	if !ok || version <= s.Version {
		return false
	}
	if s.revoked != nil {
		s.revoked.Store(true)
	}
	r.calls[call] = Scope{Version: version}
	return true
}

// Release drops a retired binding. Reauthorization after restart must come
// from the authority, never from a persisted request body.
func (r *Registry) Release(call string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.calls[call]; s.revoked != nil {
		s.revoked.Store(true)
	}
	delete(r.calls, call)
}
