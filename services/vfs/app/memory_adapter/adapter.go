// Package memoryadapter maps a single authorized voice call to one memory
// authority. It neither selects a storage location nor grants model access.
package memoryadapter

import (
	"context"
	"sync"
	"time"

	"vfs.local/memory"
	"vfs.local/server/app/access"
	"vfs.local/server/app/session"
)

// Binding is supplied by the trusted host, never decoded from a client.
// Confirm must check attribution for this specific final without blocking.
// Recognizing words or verifying the device alone does not identify a speaker.
type Binding struct {
	OriginalCallKey, SourceID string
	AuthorityEpoch            int64
	Consent                   bool
	RetainUntil               time.Time
	Confirm                   func(session.Event) bool
}

// Processed counts successful Ingest calls, not published personal facts.
type Outcome struct {
	Queued, Processed, Dropped int
	EndConfirmed               bool
}

type Adapter struct {
	revokedThrough int64
	engine         *memory.Engine
	scope          memory.Scope
	binding        Binding
	pending        chan memory.Event
	done           chan struct{}
	cancel         context.CancelFunc

	mu           sync.Mutex
	window       memory.Window
	untrack      func()
	taskRefs     map[string]TaskRef
	lastID, turn string
	revision     int
	finalAt      time.Time
	closed       bool
	out          Outcome
	firstErr     error
}

func Bind(engine *memory.Engine, registry *access.Registry, b Binding) (*Adapter, error) {
	g, err := registry.Resolve(b.OriginalCallKey, "memory.write")
	if err != nil || !b.Consent || b.Confirm == nil || b.AuthorityEpoch < 1 || !g.AllowsSource(b.SourceID) || !time.Now().Before(b.RetainUntil) {
		return nil, access.ErrDenied
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := memory.Scope{
		Subject: g.Subject, Workspace: g.Workspace, Purpose: g.Purpose, Version: g.Version, AuthorityEpoch: b.AuthorityEpoch,
		Verified: g.Verified, Consent: b.Consent, Private: g.Private, ExpiresAt: g.ExpiresAt, Actions: g.Actions, Sources: g.Sources,
		Check: func(action string) error {
			if ctx.Err() != nil {
				return access.ErrDenied
			}
			return g.Require(action)
		},
	}
	a := &Adapter{engine: engine, scope: s, binding: b, pending: make(chan memory.Event, 16), done: make(chan struct{}), cancel: cancel}
	a.untrack = engine.TrackWindow(s, &a.window)
	go a.drain(ctx)
	return a, nil
}

// Observe receives server-owned events through session.Observer. Only user
// finals reach the RAM-only queue. The host calls Close when releasing a call.
func (a *Adapter) Observe(e session.Event) {
	if e.OriginalCallKey != a.binding.OriginalCallKey {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	if e.Kind == "CallEnded" {
		if e.EndConfirmed && (e.Reason == "hangup" || e.Reason == "resume_expired") {
			a.out.EndConfirmed = true
			a.finish()
		}
		return
	}
	if a.scope.Check("memory.write") != nil || !time.Now().Before(a.binding.RetainUntil) {
		a.cancel()
		a.finish()
		return
	}
	if !e.Final || e.EventID == "" || e.Text == "" {
		return
	}
	switch e.Kind {
	case "FinalEvent":
		if e.EventID == a.lastID {
			return
		}
		a.turn = ""
		if !a.binding.Confirm(e) {
			return
		}
		if err := a.window.Push(memory.Turn{ID: e.TurnID, Revision: int64(e.Revision), User: e.Text, ExpiresAt: a.binding.RetainUntil}); err != nil {
			a.failed(err)
			return
		}
		a.lastID, a.turn, a.revision = e.EventID, e.TurnID, e.Revision
		a.finalAt = e.OccurredAt
		if a.finalAt.IsZero() {
			a.finalAt = time.Now()
		}
		ev := memory.Event{EventID: e.EventID, SourceID: a.binding.SourceID, TurnID: e.TurnID, Revision: int64(e.Revision),
			Text: e.Text, Final: true, Confirmed: true, RetainUntil: a.binding.RetainUntil}
		select {
		case a.pending <- ev:
			a.out.Queued++
		default:
			a.failed(memory.ErrCapacity)
		}
	case "PlaybackPrefix":
		// Only calibrated output evidence enters this short-lived window.
		// Device timing and loopback are distinct from a listener's report.
		if e.TurnID != a.turn || e.Revision != a.revision || e.Reason != "done" || e.PlayedMS <= 0 ||
			(e.Alignment != "word" && e.Alignment != "sentence") ||
			(e.Method != "render_cursor" && e.Method != "loopback" && e.Method != "output_timestamp") ||
			e.ClockSegment == "" || e.ErrorBoundMS == nil || *e.ErrorBoundMS < 0 {
			return
		}
		if err := a.window.Push(memory.Turn{ID: e.TurnID, Revision: int64(e.Revision), Played: e.Text}); err != nil {
			a.failed(err)
		}
	}
}

func (a *Adapter) drain(ctx context.Context) {
	defer close(a.done)
	defer a.cancel()
	for ev := range a.pending {
		_, err := a.engine.Ingest(ctx, a.scope, ev)
		a.mu.Lock()
		if err != nil {
			a.failed(err)
		} else {
			a.out.Processed++
		}
		a.mu.Unlock()
	}
}

func (a *Adapter) failed(err error) {
	a.out.Dropped++
	if a.firstErr == nil {
		a.firstErr = err
	}
}

func (a *Adapter) readable() bool {
	return !a.closed && time.Now().Before(a.binding.RetainUntil) && a.scope.Check("memory.read") == nil
}

func (a *Adapter) Recent(query string) (memory.Context, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.readable() {
		return memory.Context{}, access.ErrDenied
	}
	return a.window.View(query), nil
}

// Recall returns data to the authenticated host only. The caller owns the
// deadline, turn/revision check and permission for any onward disclosure.
func (a *Adapter) Recall(ctx context.Context, q memory.Query) (memory.Snapshot, error) {
	a.mu.Lock()
	active := a.readable()
	a.mu.Unlock()
	if !active {
		return memory.Snapshot{}, access.ErrDenied
	}
	snapshot, err := a.engine.Recall(ctx, a.scope, q)
	if err != nil {
		return memory.Snapshot{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.readable() {
		return memory.Snapshot{}, access.ErrDenied
	}
	return snapshot, nil
}

// Revoke aborts queued work for this grant only. A1 owns global revocation,
// and a separate authorized Forget operation owns deletion of existing facts.
func (a *Adapter) Revoke(version int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if version <= a.scope.Version || version < a.revokedThrough {
		return false
	}
	if version == a.revokedThrough {
		return true
	}
	a.revokedThrough = version
	a.cancel()
	a.finish()
	return true
}

// Block consumes a trusted C04 change for this call. A receipt confirms that
// this adapter has cleared its window, blocked reads and stopped its writer.
func (a *Adapter) Block(ctx context.Context, callKey string, change access.AccessChanged) (access.AccessReceipt, error) {
	if callKey != a.binding.OriginalCallKey || change.Subject != a.scope.Subject ||
		change.Workspace != a.scope.Workspace || change.Purpose != a.scope.Purpose ||
		change.EventID == "" || change.EffectiveAt.IsZero() || change.EffectiveAt.After(time.Now()) ||
		!a.Revoke(change.ScopeVersion) {
		return access.AccessReceipt{}, access.ErrDenied
	}
	select {
	case <-ctx.Done():
		return access.AccessReceipt{}, ctx.Err()
	case <-a.done:
		return access.AccessReceipt{
			CleanupAction: access.CleanupAction{Target: "memory", Action: "block"},
			EventID:       change.EventID, ScopeVersion: change.ScopeVersion,
			Status: "confirmed", ProofRef: change.EventID + "/memory/block",
		}, nil
	}
}

func (a *Adapter) finish() {
	if a.closed {
		return
	}
	a.closed = true
	a.untrack()
	a.window.Reset()
	a.taskRefs = nil
	close(a.pending)
}

func (a *Adapter) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.finish()
}

// Wait runs off the media loop. Keep the registry binding valid while
// draining approved finals; a revoked binding always takes precedence.
func (a *Adapter) Wait(ctx context.Context) (Outcome, error) {
	select {
	case <-ctx.Done():
		return Outcome{}, ctx.Err()
	case <-a.done:
		return a.out, a.firstErr
	}
}
