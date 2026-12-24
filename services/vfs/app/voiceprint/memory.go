package voiceprint

import (
	"context"
	"slices"

	"vfs.local/memory"
)

// A grant is minted by Match for a specific member in a native-bound call.
// A display tag, a client-supplied speaker ID or model output cannot mint it.
type PersonalGrant struct {
	registry *Registry
	version  uint64
	subject  string
	snapshot *memory.Personal
}

func (g *PersonalGrant) current() int {
	r := g.registry
	if g.version != r.version {
		return -1
	}
	return slices.IndexFunc(r.profiles, func(p profile) bool { return p.ID == g.subject && p.Personal == g.snapshot })
}

func (g *PersonalGrant) Recall(question string) []string {
	g.registry.mu.Lock()
	defer g.registry.mu.Unlock()
	if g.current() < 0 {
		return nil
	}
	return g.snapshot.Recall(question)
}

func (g *PersonalGrant) Commit(ctx context.Context, ev memory.Event, c memory.Choice) error {
	snapshot, err := g.snapshot.Apply(ev, c)
	if err != nil {
		return err
	}
	r := g.registry
	// Serialize writers, keeping in-flight matches on the committed snapshot
	// while the new one is encrypted and synced to disk.
	r.writer.Lock()
	defer r.writer.Unlock()
	r.mu.Lock()
	i := g.current()
	next := slices.Clone(r.profiles)
	r.mu.Unlock()
	if i < 0 || ctx.Err() != nil {
		return memory.ErrDenied
	}
	next[i].Personal = &snapshot
	if err := r.save(next); err != nil {
		return memory.ErrStorage
	}
	r.mu.Lock()
	r.profiles = next
	r.mu.Unlock()
	return nil
}
