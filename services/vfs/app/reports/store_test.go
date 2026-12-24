package reports

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
)

func TestStorePublishAndLookup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	scope := access.Scope{
		Subject: "alice", Workspace: "demo", Purpose: "report", Device: "private", Private: true,
		Verified: true, Version: 1, ExpiresAt: time.Now().Add(time.Hour), Actions: []string{"task.execute"},
		Sources: []string{"source@1"}, Destinations: []string{"reports"},
	}
	task := actions.Task{Proposal: actions.Proposal{
		Draft:       actions.Draft{Contract: "test-contract", Args: map[string]string{"quarter": "Q1"}, Sources: scope.Sources, Destination: "reports"},
		OperationID: "test-operation", IdempotencyKey: "test-key", ArgsDigest: "test-args",
	}}
	sources := []Document{{Ref: "source@1", Quarter: "Q1", Title: "Synthetic", Text: "Original content"}}
	store, err := New(dir, "reports", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Publish(canceled, scope, task, sources); !errors.Is(err, context.Canceled) {
		t.Fatal("canceled publication", err)
	}
	if _, err := store.Lookup(ctx, scope, task); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("lookup after pre-publication cancellation", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("canceled publication left files", entries, err)
	}

	first, err := store.Publish(ctx, scope, task, sources)
	if err != nil || !first.Verified || first.OperationID != task.OperationID {
		t.Fatal("publish evidence", first, err)
	}
	reopened, err := New(dir, "reports", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sources[0].Text = "Different content"
	if replay, err := reopened.Publish(ctx, scope, task, sources); err != nil || replay != first {
		t.Fatal("existing original was replaced", replay, err)
	}
	if saved, err := reopened.Lookup(ctx, scope, task); err != nil || saved != first {
		t.Fatal("lookup changed the original reference", saved, err)
	}
	wrongKey := task
	wrongKey.IdempotencyKey = "different-key"
	if _, err := reopened.Lookup(ctx, scope, wrongKey); !errors.Is(err, ErrEvidence) {
		t.Fatal("lookup accepted a different idempotency key", err)
	}
	if err := os.WriteFile(filepath.Join(dir, first.Location), []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Lookup(ctx, scope, task); !errors.Is(err, ErrEvidence) {
		t.Fatal("lookup accepted corrupted evidence", err)
	}
}
