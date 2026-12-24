//go:build cgo && vfs_sqlite

package memory

import (
	"slices"
	"testing"
)

func TestLocalReplayIsolationAndTombstones(t *testing.T) {
	local := setup(t)
	scope := local.s
	instances := []struct {
		name  string
		store *fixture
		value string
		fact  Fact
	}{
		{name: "local-a", store: local, value: "先列结论"},
		{name: "local-b", store: setup(t), value: "先列风险"},
		{name: "server", store: setup(t), value: "先列要点"},
	}
	assertState := func(name string, f *fixture, watermark int64, want ...Fact) {
		t.Helper()
		got, err := f.Recall(ctx, scope, Query{Text: "报告"})
		if err != nil || got.Watermark != watermark || !slices.Equal(got.Facts, want) {
			t.Fatalf("%s Recall = %+v, %v, want watermark %d and facts %+v", name, got, err, watermark, want)
		}
		facts, err := f.Inspect(ctx, scope)
		if err != nil || !slices.Equal(facts, want) {
			t.Fatalf("%s Inspect = %+v, %v, want %+v", name, facts, err, want)
		}
	}

	// Reuse the same scope, event, turn, and source IDs across all three DBs.
	for i := range instances {
		instance := &instances[i]
		assertState(instance.name, instance.store, 0)
		event := local.ev
		event.Text = "以后报告" + instance.value
		instance.store.ev = event
		facts, err := instance.store.Ingest(ctx, scope, event)
		if err != nil || len(facts) != 1 || facts[0].Value != instance.value || facts[0].Version != 1 {
			t.Fatalf("%s Ingest = %+v, %v, want version 1 of %q", instance.name, facts, err, instance.value)
		}
		instance.fact = facts[0]
	}
	for _, instance := range instances {
		assertState(instance.name, instance.store, 1, instance.fact)
	}

	fact := instances[0].fact
	forget := Deletion{RequestID: "forget-local", FactID: fact.ID, ExpectedVersion: fact.Version}
	must(t, local.Forget(ctx, scope, forget))
	must(t, local.Forget(ctx, scope, Deletion{RequestID: "withdraw-local", SourceID: local.ev.SourceID}))
	for _, instance := range instances {
		if err := instance.store.Sync(ctx, scope); err != ErrNoSync {
			t.Fatalf("%s Sync = %v, want %v", instance.name, err, ErrNoSync)
		}
		instance.store.restart(t)
	}

	assertState("local-a", local, 3)
	if got, err := local.Ingest(ctx, scope, local.ev); err != ErrDenied || len(got) != 0 {
		t.Fatalf("replay from withdrawn local source = %+v, %v", got, err)
	}
	replay := local.ev
	replay.EventID, replay.TurnID, replay.SourceID = "resliced-event", "resliced-turn", "b"
	if got, err := local.Ingest(ctx, scope, replay); err != nil || len(got) != 0 {
		t.Fatalf("same fact from a different authorized source = %+v, %v", got, err)
	}
	assertState("local-a", local, 4)
	wantReceipt := Cleanup{CleanupID: forget.RequestID, Watermark: 2, State: "pending"}
	if got, err := local.Cleanup(ctx, scope, forget.RequestID); err != nil || got != wantReceipt {
		t.Fatalf("local cleanup receipt = %+v, %v, want %+v", got, err, wantReceipt)
	}
	for _, peer := range instances[1:] {
		assertState(peer.name, peer.store, 1, peer.fact)
		if _, err := peer.store.Cleanup(ctx, scope, forget.RequestID); err != ErrDenied {
			t.Fatalf("%s returned a receipt for local-a: %v", peer.name, err)
		}
	}
}

// Two isolated SQLite restores have the same scope, key and sequence.
// Only one contains the owner's deletion. A high sequence alone is not proof.
func TestRestoreChecksOriginalDeletion(t *testing.T) {
	live, stale := setup(t), setup(t)
	facts := live.ingest(t)
	stale.ev = live.ev
	stale.ingest(t)
	a := Deletion{RequestID: "forget", FactID: facts[0].ID, ExpectedVersion: facts[0].Version}
	wrong := Deletion{RequestID: a.RequestID, FactID: facts[1].ID, ExpectedVersion: facts[1].Version}
	must(t, live.Forget(ctx, live.s, a))
	must(t, stale.Forget(ctx, stale.s, wrong))
	live.restart(t)
	stale.restart(t)
	if err := stale.VerifyLocalDeletion(ctx, live.s, a); err != ErrConflict {
		t.Fatal("same key and watermark for another fact", err)
	}
	must(t, live.VerifyLocalDeletion(ctx, live.s, a))
	b := Deletion{RequestID: "withdraw", SourceID: live.ev.SourceID}
	if err := live.VerifyLocalDeletion(ctx, live.s, b); err != ErrConflict {
		t.Fatal("receipt not yet present", err)
	}
	must(t, live.Forget(ctx, live.s, b))
	live.restart(t)
	must(t, live.VerifyLocalDeletion(ctx, live.s, a))
	must(t, live.VerifyLocalDeletion(ctx, live.s, b))
	untrusted := live.s
	untrusted.Private = false
	if err := live.VerifyLocalDeletion(ctx, untrusted, b); err != ErrDenied {
		t.Fatal("unverified entry", err)
	}
	if got, err := live.Cleanup(ctx, live.s, b.RequestID); err != nil || got.Watermark != 3 || got.State != "pending" {
		t.Fatal("external proof cannot be inferred", got, err)
	}
}
