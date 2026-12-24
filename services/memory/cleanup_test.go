//go:build cgo && vfs_sqlite

package memory

import "testing"

func TestCleanupOriginalReceipt(t *testing.T) {
	f := setup(t)
	facts := f.ingest(t)
	d := Deletion{RequestID: "forget-original", FactID: facts[0].ID, ExpectedVersion: facts[0].Version}
	must(t, f.Forget(ctx, f.s, d))
	want := Cleanup{CleanupID: d.RequestID, Watermark: 2, State: "pending"}
	if got, err := f.Cleanup(ctx, f.s, d.RequestID); err != nil || got != want {
		t.Fatalf("original receipt = %+v, %v", got, err)
	}
	if got := f.recall(t, "报告"); len(got.Facts) != 0 || got.Watermark != want.Watermark {
		t.Fatal("forget did not advance the watermark and block reads", got)
	}
	assertRemoved(t, f, d.FactID)
	later := Deletion{RequestID: "withdraw-later", SourceID: f.ev.SourceID}
	must(t, f.Forget(ctx, f.s, later))
	f.restart(t)
	must(t, f.Forget(ctx, f.s, d))
	if got, err := f.Cleanup(ctx, f.s, d.RequestID); err != nil || got != want {
		t.Fatalf("replayed receipt = %+v, %v", got, err)
	}
	changed := d
	changed.ExpectedVersion++
	if err := f.Forget(ctx, f.s, changed); err != ErrConflict {
		t.Fatalf("changed replay = %v", err)
	}
	wantLater := Cleanup{CleanupID: later.RequestID, Watermark: 3, State: "pending"}
	if got, err := f.Cleanup(ctx, f.s, later.RequestID); err != nil || got != wantLater {
		t.Fatalf("later receipt = %+v, %v", got, err)
	}
	if got := f.recall(t, "报告"); got.Watermark != wantLater.Watermark || len(got.Facts) != 0 {
		t.Fatal("replay changed partition state", got)
	}
	if got, err := f.Cleanup(ctx, f.s, d.RequestID); err != nil || got != want {
		t.Fatalf("receipt after conflicting replay = %+v, %v", got, err)
	}
}

func TestCleanupRollsBackForget(t *testing.T) {
	f := setup(t)
	f.ingest(t)
	d := Deletion{RequestID: "withdraw-rollback", SourceID: f.ev.SourceID}
	must(t, f.write(ctx, func(tx Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER reject_cleanup BEFORE INSERT ON m1_cleanup
			BEGIN SELECT RAISE(ABORT, 'synthetic receipt failure'); END`)
		return err
	}))
	if err := f.Forget(ctx, f.s, d); err != ErrStorage {
		t.Fatalf("forget without a receipt = %v", err)
	}
	f.restart(t)
	if got, err := f.Cleanup(ctx, f.s, d.RequestID); err != ErrDenied || got != (Cleanup{}) {
		t.Fatalf("failed forget receipt = %+v, %v", got, err)
	}
	if got := f.recall(t, "报告"); got.Watermark != 1 || len(got.Facts) != 1 {
		t.Fatal("failed forget changed persisted facts or sequence", got)
	}
	must(t, f.CheckSource(ctx, f.s, d.SourceID))
	must(t, f.write(ctx, func(tx Tx) error {
		_, err := tx.Exec("DROP TRIGGER reject_cleanup")
		return err
	}))
	revoked := f.s
	checks := 0
	revoked.Check = func(string) error {
		checks++
		if checks == 2 {
			return ErrDenied
		}
		return nil
	}
	if err := f.Forget(ctx, revoked, d); err != ErrDenied || checks != 2 {
		t.Fatalf("forget with precommit revocation = %v (%d checks)", err, checks)
	}
	if got, err := f.Cleanup(ctx, f.s, d.RequestID); err != ErrDenied || got != (Cleanup{}) {
		t.Fatalf("revoked forget receipt = %+v, %v", got, err)
	}
	must(t, f.Forget(ctx, f.s, d))
	want := Cleanup{CleanupID: d.RequestID, Watermark: 2, State: "pending"}
	if got, err := f.Cleanup(ctx, f.s, d.RequestID); err != nil || got != want {
		t.Fatalf("receipt after retry = %+v, %v", got, err)
	}
}

func TestCleanupPrivatePartition(t *testing.T) {
	f := setup(t)
	old := f.s
	f.s.Version++
	d := Deletion{RequestID: "withdraw-private", SourceID: f.ev.SourceID}
	must(t, f.Forget(ctx, f.s, d))
	f.restart(t)
	for name, alter := range map[string]func(*Scope){
		"public":     func(s *Scope) { s.Private = false },
		"no manage":  func(s *Scope) { s.Actions = []string{"memory.read"} },
		"unverified": func(s *Scope) { s.Verified = false },
		"expired":    func(s *Scope) { s.ExpiresAt = f.now },
		"stale":      func(s *Scope) { *s = old },
		"epoch":      func(s *Scope) { s.AuthorityEpoch++ },
		"subject":    func(s *Scope) { s.Subject = "owner-b" },
		"workspace":  func(s *Scope) { s.Workspace = "workspace-B" },
		"purpose":    func(s *Scope) { s.Purpose = "another-purpose" },
	} {
		t.Run(name, func(t *testing.T) {
			s := f.s
			alter(&s)
			if got, err := f.Cleanup(ctx, s, d.RequestID); err != ErrDenied || got != (Cleanup{}) {
				t.Fatalf("unauthorized receipt = %+v, %v", got, err)
			}
		})
	}
	s := f.s
	checks := 0
	s.Check = func(action string) error {
		checks++
		if action != "memory.manage" || checks == 2 {
			return ErrDenied
		}
		return nil
	}
	if got, err := f.Cleanup(ctx, s, d.RequestID); err != ErrDenied || got != (Cleanup{}) || checks != 2 {
		t.Fatalf("receipt after grant revoked = %+v, %v (%d checks)", got, err, checks)
	}
	s = f.s
	s.Workspace = "workspace-B"
	must(t, f.Forget(ctx, s, d))
	want := Cleanup{CleanupID: d.RequestID, Watermark: 1, State: "pending"}
	if got, err := f.Cleanup(ctx, s, d.RequestID); err != nil || got != want {
		t.Fatalf("independent partition receipt = %+v, %v", got, err)
	}
}

func TestCleanupLegacyForgetHasNoReceipt(t *testing.T) {
	f := setup(t)
	d := Deletion{RequestID: "legacy-withdraw", SourceID: f.ev.SourceID}
	must(t, f.Forget(ctx, f.s, d))
	// Restore the previous schema shape while keeping the old mutation ledger.
	must(t, f.write(ctx, func(tx Tx) error {
		_, err := tx.Exec("DROP TABLE m1_cleanup")
		return err
	}))
	f.restart(t)
	must(t, f.Forget(ctx, f.s, Deletion{RequestID: "later-withdraw", SourceID: "b"}))
	must(t, f.Forget(ctx, f.s, d))
	if got, err := f.Cleanup(ctx, f.s, d.RequestID); err != ErrDenied || got != (Cleanup{}) {
		t.Fatalf("legacy forget returned a receipt = %+v, %v", got, err)
	}
	if got := f.recall(t, "报告"); got.Watermark != 2 {
		t.Fatal("legacy replay advanced sequence", got)
	}
}
