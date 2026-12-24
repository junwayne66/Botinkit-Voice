package memoryadapter

import (
	"context"
	"time"

	"vfs.local/memory"
	"vfs.local/server/app/access"
)

const freezeBudget = 80 * time.Millisecond

// FrozenContext is the trusted host's per-turn snapshot. Recall contains
// candidates that still need the host's disclosure and prompt-budget checks.
type FrozenContext struct {
	Short  memory.Assembly
	Recall memory.Snapshot
}

// Freeze uses the observed final as the clock origin and accepts a counter for
// the selected model through b.Measure. Without a counter, only local material
// measured in UTF-8 bytes is eligible. A recall timeout can return a usable
// local assembly alongside the error.
func (a *Adapter) Freeze(ctx context.Context, ref memory.TurnRef, b memory.WindowBudget, query *memory.Query) (out FrozenContext, err error) {
	a.mu.Lock()
	if !a.readable() {
		a.mu.Unlock()
		return out, access.ErrDenied
	}
	matched := a.isCurrent(ref)
	current, found := a.window.Evidence(ref)
	end := a.finalAt.Add(freezeBudget)
	a.mu.Unlock()
	if !matched || !found || current.Hint {
		return out, memory.ErrConflict
	}

	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var withTopics memory.Assembly
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		switch {
		case !a.readable() || err == memory.ErrDenied || err == access.ErrDenied:
			out, err = FrozenContext{}, access.ErrDenied
		case !a.isCurrent(ref) || out.Short.Payload != "" && !a.window.Valid(out.Short):
			out, err = FrozenContext{}, memory.ErrConflict
		case ctx.Err() == context.Canceled:
			out, err = FrozenContext{}, context.Canceled
		case !time.Now().Before(deadline):
			out.Recall = memory.Snapshot{Clarify: query != nil}
			err = context.DeadlineExceeded
		case !withTopics.Clarify && withTopics.Payload != "" && withTopics.Version == out.Short.Version && a.window.Valid(withTopics):
			out.Short = withTopics
		}
	}()

	turn := memory.Turn{ID: ref.ID, Revision: ref.Revision, User: current.User, ExpiresAt: current.ExpiresAt}
	b.Priority = min(b.Priority, 1000)
	b.Recent = min(b.Recent, 4000)
	b.Topics = min(b.Topics, 1000)
	b.Segment = min(b.Segment, 1200)
	local := b
	if local.Topics > 0 && (b.Measure == nil || query != nil) {
		// Keep a snapshot of original call material ready if recall runs out of time.
		local.Topics = 0
	}
	out.Recall.Clarify = query != nil
	out.Short, err = a.window.Assemble(ctx, turn, local)
	if err != nil || out.Short.Clarify || query == nil || b.Measure == nil {
		return out, err
	}

	recalled, err := a.recallBeforeFreeze(ctx, *query)
	if err != nil {
		return out, err
	}
	if b.Topics > 0 {
		withTopics, err = a.window.Assemble(ctx, turn, b)
		if err != nil {
			return out, err
		}
	}
	out.Recall = recalled
	return out, nil
}

func (a *Adapter) isCurrent(ref memory.TurnRef) bool {
	return ref.ID == a.turn && ref.Revision == int64(a.revision)
}

func (a *Adapter) recallBeforeFreeze(ctx context.Context, q memory.Query) (memory.Snapshot, error) {
	type result struct {
		snapshot memory.Snapshot
		err      error
	}
	// SQLite work can finish after cancellation. Each freeze owns its result slot.
	done := make(chan result, 1)
	go func() {
		snapshot, err := a.Recall(ctx, q)
		done <- result{snapshot, err}
	}()
	select {
	case <-ctx.Done():
		return memory.Snapshot{}, ctx.Err()
	case r := <-done:
		return r.snapshot, r.err
	}
}
