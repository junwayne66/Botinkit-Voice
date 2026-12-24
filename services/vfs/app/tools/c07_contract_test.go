//go:build cgo

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"testing/fstest"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/store"
)

type c07Case struct {
	Name, Status string
	Source       Document
	SourceReads  int `json:"source_reads"`
}

func c07Cases(t *testing.T) []c07Case {
	t.Helper()
	var cases struct{ Replay []c07Case }
	toolContract(t, "C07", &cases)
	return cases.Replay
}

func c07Run(t *testing.T, dir string, source Document) (*Reports, *contractFiles, *actions.Ledger, access.Scope, actions.Task) {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(source)
	toolCheck(t, err)
	files := &contractFiles{FS: fstest.MapFS{"source.json": &fstest.MapFile{Data: raw}}}
	reader := Files{FS: files, Paths: map[string]string{source.Ref: "source.json"}}
	catalog, err := NewCatalog(map[string]Binding{
		source.Ref: {ToolSpec: ToolSpec{Name: "file", Version: "1", Kind: "custom", TimeoutMS: 2000}, Source: reader},
	})
	toolCheck(t, err)
	scope := c06Scope(source.Ref)
	contract, err := catalog.Contract(scope.Sources)
	toolCheck(t, err)
	reports, err := NewReports(catalog, dir, "reports", time.Hour)
	toolCheck(t, err)
	db, err := store.Open(filepath.Join(dir, "ledger.sqlite"), true)
	toolCheck(t, err)
	t.Cleanup(func() { toolCheck(t, db.Close()) })
	ledger, err := actions.New(db)
	toolCheck(t, err)
	p, err := ledger.Propose(ctx, scope, actions.Draft{
		CallID: "call-c07", IntentID: "intent-c07", TurnID: "t1", Revision: 1,
		ToolRef: "report@1", Contract: contract, Args: map[string]string{"quarter": source.Quarter},
		Sources: scope.Sources, Destination: "reports",
	})
	toolCheck(t, err)
	accepted, err := ledger.Submit(ctx, scope, actions.Approval{
		ProposalID: p.ProposalID, IntentRevision: p.IntentRevision, Revision: p.Revision,
		ArgsDigest: p.ArgsDigest, Contract: p.Contract, Device: scope.Device, ScopeVersion: p.ScopeVersion,
		ExpiresAt: scope.ExpiresAt.UnixMilli(), ContinueAfterCall: true,
	})
	toolCheck(t, err)
	job, err := ledger.Claim(ctx, scope, accepted.TaskID)
	toolCheck(t, err)
	return reports, files, ledger, scope, job
}

func TestC07Producer(t *testing.T) {
	c := c07Cases(t)[0]
	dir := t.TempDir()
	reports, files, _, scope, job := c07Run(t, dir, c.Source)
	ctx := context.Background()
	first, err := reports.Invoke(ctx, scope, job)
	toolCheck(t, err)
	if c.Status != "readable" || first.Status != "succeeded" || first.Report == nil || !first.Report.Verified || first.OperationID != job.OperationID {
		t.Fatal("missing verified output", first)
	}
	raw, err := os.ReadFile(filepath.Join(dir, first.Report.Location))
	toolCheck(t, err)
	if first.Report.Digest != digest(raw) || first.Report.Size != int64(len(raw)) || len(raw) == 0 {
		t.Fatal("reference does not identify the stored bytes", first.Report)
	}
	lookup, err := reports.Lookup(ctx, scope, job)
	toolCheck(t, err)
	replayed, err := reports.Invoke(ctx, scope, job)
	toolCheck(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	job.CancelRequested = true
	afterCancel, err := reports.Invoke(canceled, scope, job)
	toolCheck(t, err)
	if !reflect.DeepEqual(first, lookup) || !reflect.DeepEqual(first, replayed) || !reflect.DeepEqual(first, afterCancel) || files.opens != c.SourceReads {
		t.Fatal("replay changed the verified reference or read sources again", files.opens, first, lookup, replayed, afterCancel)
	}
}

func TestC07Consumer(t *testing.T) {
	for _, c := range c07Cases(t)[1:] {
		t.Run(c.Name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			reports, files, ledger, scope, job := c07Run(t, dir, c.Source)
			// Seed the simulated producer's original directly. The consumer
			// replays lookup, ledger commit and reopen without invoking a writer.
			original := Report{
				ID: "report-" + digest([]byte(job.OperationID)), Version: 1, OperationID: job.OperationID,
				ArgsDigest: job.ArgsDigest, Contract: job.Contract, Subject: scope.Subject,
				Workspace: scope.Workspace, Purpose: scope.Purpose, Quarter: c.Source.Quarter,
				RetainUntil: time.Now().UTC().Add(time.Hour), Sources: []Document{c.Source},
			}
			raw := c07Original(t, original)
			path := filepath.Join(dir, original.ID+".json")
			toolCheck(t, os.WriteFile(path, raw, 0600))
			verified, err := reports.Lookup(ctx, scope, job)
			toolCheck(t, err)
			done, err := ledger.Record(ctx, scope, verified)
			toolCheck(t, err)
			scope.Device, scope.Version = "new-private-device", scope.Version+1
			switch c.Name {
			case "wrong_owner":
				scope.Subject = "other-subject"
			case "revoked_source":
				scope.Sources = nil
			case "expired":
				original.RetainUntil = time.Unix(1, 0).UTC()
				toolCheck(t, os.WriteFile(path, c07Original(t, original), 0600))
				if _, err := reports.Lookup(ctx, scope, job); !errors.Is(err, ErrEvidence) {
					t.Fatal("expired original passed even without a committed digest", err)
				}
			case "empty":
				toolCheck(t, os.WriteFile(path, nil, 0600))
			case "digest_mismatch":
				// Keep internal content valid while changing the exact persisted bytes.
				toolCheck(t, os.WriteFile(path, append(raw, '\n'), 0600))
				changed, err := reports.Lookup(ctx, scope, job)
				toolCheck(t, err)
				if changed.Report.Digest == verified.Report.Digest {
					t.Fatal("raw byte digest was reused")
				}
			}
			got, err := reports.Reopen(ctx, ledger, scope, done.TaskID)
			switch c.Status {
			case "readable":
				toolCheck(t, err)
				if got.ID != done.Report.ReportID || got.Version != done.Report.Version ||
					got.OperationID != job.OperationID || !reflect.DeepEqual(got.Sources, []Document{c.Source}) {
					t.Fatal("reopened a different original", got)
				}
			case "denied":
				if !errors.Is(err, actions.ErrDenied) {
					t.Fatal("expected access denial", err)
				}
			case "expired", "unverified":
				if !errors.Is(err, ErrEvidence) {
					t.Fatal("expected readback evidence failure", err)
				}
			default:
				t.Fatal("unknown replay outcome", c.Status)
			}
			if files.opens != c.SourceReads {
				t.Fatal("read-only reopen retrieved sources again", files.opens)
			}
		})
	}
}

func c07Original(t *testing.T, original Report) []byte {
	t.Helper()
	body, err := json.Marshal(original)
	toolCheck(t, err)
	original.ContentSHA256 = digest(body)
	body, err = json.Marshal(original)
	toolCheck(t, err)
	return body
}
