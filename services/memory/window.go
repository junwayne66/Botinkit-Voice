package memory

import (
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxRecent    = 6
	maxPinned    = 8
	maxHints     = 32
	maxHintBytes = 64 << 10
	maxCallTurns = 4096
	maxTurnUnits = 4000
)

// Window is ephemeral and belongs to one call and speaker. Its owner resets it
// on a scope change. Played may contain only an attested contiguous prefix.
type Window struct {
	mu        sync.Mutex
	version   uint64
	archived  uint64
	recent    []Turn
	pinned    []Turn
	summaries []Summary
	revisions map[[sha256.Size]byte]int64
	lostPin   bool
}

type Turn struct {
	ID, Topic, User, Played string
	sequence                uint64
	Revision                int64
	Priority                bool
	ExpiresAt               time.Time
}
type Summary struct {
	Topic, TurnID, Excerpt string
	Revision               int64
	ExpiresAt              time.Time
	order, sequence        uint64
	partial                bool
}
type Context struct {
	Recent, Priority []Turn
	Summaries        []Summary
	Clarify          bool
}

// TrackWindow keeps only active call windows. A change to a personal fact
// invalidates old wording in unrelated-looking summaries of the same profile.
func (e *Engine) TrackWindow(s Scope, w *Window) func() {
	e.windows.Store(w, e.tag("space", s.Subject, s.Workspace, s.Purpose))
	return func() { e.windows.Delete(w) }
}

func (e *Engine) resetWindows(s Scope) {
	space := e.tag("space", s.Subject, s.Workspace, s.Purpose)
	e.windows.Range(func(w, partition any) bool {
		if partition == space {
			w.(*Window).Reset()
		}
		return true
	})
}

// CheckSource also enforces the durable withdrawal marker for old source IDs.
func (e *Engine) CheckSource(ctx context.Context, s Scope, source string) error {
	if !slices.Contains(s.Sources, source) {
		return ErrDenied
	}
	return e.within(ctx, s, "memory.read", false, func(p *partition) error { return p.sourceOK(source) })
}

func (w *Window) Reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.version++
	w.recent = nil
	w.pinned = nil
	w.summaries = nil
	w.lostPin = false
}

// Version changes when a projection may contain superseded text.
func (w *Window) Version() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.version
}

func (t Turn) Sensitive() bool {
	return sensitive.MatchString(t.User) || sensitive.MatchString(t.Played)
}

// Restrictions can be pinned without replacing a prior statement.
func (t Turn) Correction() bool {
	return strings.Contains(t.User, "更正") || strings.Contains(t.User, "改为") || strings.Contains(t.User, "改成")
}

func turnSize(t Turn) int { return utf8.RuneCountInString(t.User) + utf8.RuneCountInString(t.Played) }

// Push can extend delivery proof for the same revision. Newer corrections
// invalidate that turn's old excerpts before the next snapshot is released.
func (w *Window) Push(t Turn) error {
	if !ids(t.ID) || t.Revision <= 0 || len(t.Topic) > 512 || !utf8.ValidString(t.Topic) || !utf8.ValidString(t.User) || !utf8.ValidString(t.Played) || turnSize(t) == 0 {
		return ErrInvalid
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if expired(t.ExpiresAt) {
		return ErrDenied
	}
	key := sha256.Sum256([]byte(t.ID))
	last := w.revisions[key]
	if last > t.Revision {
		return ErrConflict
	}
	if last == 0 && len(w.revisions) >= maxCallTurns {
		return ErrCapacity
	}
	for _, set := range [][]Turn{w.recent, w.pinned} {
		for i, prev := range set {
			if prev.ID != t.ID {
				continue
			}
			t.Priority = t.Priority || prev.Priority
			if prev.Revision == t.Revision {
				if expired(prev.ExpiresAt) {
					return ErrDenied
				}
				t.ExpiresAt = prev.ExpiresAt
				t.sequence = prev.sequence
				if t.User == "" {
					t.User = prev.User
				}
				if t.Topic == "" {
					t.Topic = prev.Topic
				}
				if prev.User != t.User || prev.Topic != t.Topic || !strings.HasPrefix(t.Played, prev.Played) {
					return ErrConflict
				}
				if turnSize(t) > maxTurnUnits {
					return ErrCapacity
				}
				if t != prev {
					set[i] = t
					w.version++
					w.trim()
				}
				return nil
			}
		}
	}
	// Keep revision numbers when excerpts expire or a reset scrubs their text.
	if t.User == "" || t.Revision == last {
		return ErrConflict
	}
	if turnSize(t) > maxTurnUnits {
		return ErrCapacity
	}
	t.Priority = t.Priority || t.Correction() ||
		restriction.MatchString(strings.TrimRight(t.User, "。！；!;")) ||
		strings.HasPrefix(t.User, "不要") || strings.HasPrefix(t.User, "禁止") ||
		strings.HasPrefix(t.User, "不得") || strings.HasPrefix(t.User, "仅限")
	if w.revisions == nil {
		w.revisions = make(map[[sha256.Size]byte]int64)
	}
	w.revisions[key] = t.Revision
	w.version++
	match := func(old Turn) bool { return old.ID == t.ID }
	w.recent = slices.DeleteFunc(w.recent, match)
	w.pinned = slices.DeleteFunc(w.pinned, match)
	w.summaries = slices.DeleteFunc(w.summaries, func(old Summary) bool { return old.TurnID == t.ID })
	t.sequence = w.version
	w.recent = append(w.recent, t)
	w.trim()
	return nil
}

func (w *Window) trim() {
	size := 0
	for _, v := range w.recent {
		size += turnSize(v)
	}
	for len(w.recent) > maxRecent || size > maxTurnUnits {
		old := w.recent[0]
		w.archived++
		w.recent = slices.Delete(w.recent, 0, 1)
		size -= turnSize(old)
		if expired(old.ExpiresAt) {
			continue
		}
		if old.Priority {
			w.pinned = append(w.pinned, old)
		} else if old.User != "" {
			// Extract whole clauses. Never clip a negation or number into a fact.
			excerpt := old.User
			if utf8.RuneCountInString(excerpt) > 500 {
				end := strings.IndexAny(excerpt, "。！；？")
				if end < 0 || utf8.RuneCountInString(excerpt[:end]) >= 500 {
					continue
				}
				_, size := utf8.DecodeRuneInString(excerpt[end:])
				excerpt = strings.Clone(excerpt[:end+size])
			}
			w.summaries = append(w.summaries, Summary{Topic: old.Topic, TurnID: old.ID, Excerpt: excerpt, Revision: old.Revision, ExpiresAt: old.ExpiresAt, order: w.archived, sequence: old.sequence, partial: excerpt != old.User})
			bytes := 0
			for _, hint := range w.summaries {
				bytes += len(hint.Topic) + len(hint.TurnID) + len(hint.Excerpt)
			}
			for len(w.summaries) > maxHints || bytes > maxHintBytes {
				head := w.summaries[0]
				bytes -= len(head.Topic) + len(head.TurnID) + len(head.Excerpt)
				w.summaries = slices.Delete(w.summaries, 0, 1)
			}
		}
	}
	w.pinned = slices.DeleteFunc(w.pinned, func(t Turn) bool { return expired(t.ExpiresAt) })
	size = 0
	for _, t := range w.pinned {
		size += turnSize(t)
	}
	for len(w.pinned) > maxPinned || size > maxTurnUnits {
		w.lostPin = true
		size -= turnSize(w.pinned[0])
		w.pinned = slices.Delete(w.pinned, 0, 1)
	}
}

// View keeps current and unresolved turns verbatim. Old excerpts remain
// non-authoritative hints, never fresh long-term evidence.
func (w *Window) View(query string) Context {
	out, _ := w.view(query)
	return out
}

func (w *Window) view(query string) (Context, int) {
	terms := grams(query)
	w.mu.Lock()
	defer w.mu.Unlock()
	omit := func(t Turn) bool { return expired(t.ExpiresAt) }
	out := Context{
		Recent: slices.DeleteFunc(slices.Clone(w.recent), omit), Priority: slices.DeleteFunc(slices.Clone(w.pinned), omit),
		Clarify: w.lostPin,
	}
	partial := 0
	for i := len(w.summaries) - 1; i >= 0 && len(out.Summaries) < 5; i-- {
		v := w.summaries[i]
		if expired(v.ExpiresAt) {
			continue
		}
		text := normalize(v.Topic + " " + v.Excerpt)
		for _, term := range terms {
			if strings.Contains(text, term) {
				if v.partial {
					partial++
				} else {
					out.Summaries = append(out.Summaries, v)
				}
				break
			}
		}
	}
	return out, partial
}
