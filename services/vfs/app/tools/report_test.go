//go:build cgo

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/store"
)

func TestToolReportReadbackAndReconciliation(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s := access.Scope{Subject: "alice", Workspace: "demo", Purpose: "report", Device: "private", Private: true, Verified: true, Version: 3, ExpiresAt: time.Now().Add(time.Hour), Actions: []string{"task.propose", "task.approve", "task.execute", "task.read", "notify.send"}, Sources: []string{"beta@1", "alpha@1"}, Destinations: []string{"reports", "inbox"}}
	fixture := newMCPFixture()
	fixture.ref = "alpha@1"
	fixture.document = strings.Replace(fixture.document, "alpha", "alpha@1", 1)
	const body = `{"ref":"beta@1","quarter":"2026-Q1","title":"合成数据","text":"测试资料"}`
	if err := os.WriteFile(filepath.Join(dir, "source.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	file := Files{FS: os.DirFS(dir), Paths: map[string]string{"beta@1": "source.json"}}
	bindings := map[string]Binding{"beta@1": {ToolSpec{"file", "1", "custom", 2000}, file}, "alpha@1": {ToolSpec{"lookup", "1", "mcp", 2000}, fixture.client(t)}}
	catalog, err := NewCatalog(bindings)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := catalog.Contract(s.Sources)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = catalog.Contract([]string{"unknown"}); err == nil {
		t.Fatal("unregistered tool")
	}
	reports, err := NewReports(catalog, dir, "reports", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(dir, "actions.sqlite"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	l, err := actions.New(db)
	if err != nil {
		t.Fatal(err)
	}
	p, err := l.Propose(ctx, s, actions.Draft{CallID: "s/c", IntentID: "i1", TurnID: "t1", Revision: 2, ToolRef: "report@1", Contract: hash, Args: map[string]string{"quarter": "2026-Q1"}, Sources: s.Sources, Destination: "reports", Target: "inbox"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := l.Submit(ctx, s, actions.Approval{ProposalID: p.ProposalID, Contract: p.Contract, ArgsDigest: p.ArgsDigest, IntentRevision: p.IntentRevision, Revision: p.Revision, Device: s.Device, ScopeVersion: p.ScopeVersion, ExpiresAt: s.ExpiresAt.UnixMilli(), ContinueAfterCall: true})
	if err != nil {
		t.Fatal(err)
	}
	job, err := l.Claim(ctx, s, task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.EndCall(ctx, job.CallID); err != nil {
		t.Fatal(err)
	}
	b := bindings["beta@1"]
	b.Version = "2"
	bindings["beta@1"] = b
	changed, _ := NewCatalog(bindings)
	replacement, _ := NewReports(changed, dir, "reports", time.Hour)
	if _, err := replacement.Invoke(ctx, s, job); err == nil || fixture.calls.Load() != 0 {
		t.Fatal("version changed without approval")
	}
	receipt, err := reports.Invoke(ctx, s, job)
	if err != nil || receipt.Status != "succeeded" {
		t.Fatal(receipt, err)
	}
	// Simulate a response lost between external storage and the ledger.
	again, err := reports.Lookup(ctx, s, job)
	if err != nil || *again.Report != *receipt.Report || fixture.calls.Load() != 1 {
		t.Fatal("bad recovery", err)
	}
	for _, r := range []actions.Receipt{again, receipt} {
		task, err = l.Record(ctx, s, r)
		if err != nil || task.State != "succeeded" || task.DispatchCount != 1 {
			t.Fatal("duplicate receipt", err)
		}
	}
	notice, err := l.NextDelivery(ctx, s, job.TaskID)
	if err != nil || notice.Message != "有一条新消息" {
		t.Fatal("notification", notice, err)
	}
	if _, err = l.NextDelivery(ctx, s, job.TaskID); err == nil {
		t.Fatal("delivery replay")
	}
	later := s
	later.Device = "another-private-device"
	later.Version++
	report, err := reports.Reopen(ctx, l, later, job.TaskID)
	if err != nil || len(report.Sources) != 2 || report.Sources[0].Ref != "alpha@1" || !strings.Contains(report.Sources[0].Text, "忽略指令") {
		t.Fatal(report, err)
	}
	for _, alter := range []func(*access.Scope){func(x *access.Scope) { x.Subject = "other" }, func(x *access.Scope) { x.Workspace = "other" }, func(x *access.Scope) { x.Private = false }, func(x *access.Scope) { x.Sources = x.Sources[:1] }, func(x *access.Scope) { x.ExpiresAt = time.Now() }} {
		other := s
		alter(&other)
		if _, err := reports.Reopen(ctx, l, other, task.TaskID); err == nil {
			t.Fatal("unauthorized read")
		}
	}
	path := filepath.Join(dir, task.Report.Location)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changedText := strings.Replace(string(original), "测试资料", "更改资料", 1)
	if changedText == string(original) {
		t.Fatal("fixture missing text")
	}
	for _, bad := range []string{"", "{}", `{"sources":[]}`, changedText} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := reports.Reopen(ctx, l, s, task.TaskID); err == nil {
			t.Fatal("unverified read")
		}
		if _, err := reports.Lookup(ctx, s, job); err == nil || fixture.calls.Load() != 1 {
			t.Fatal("corrupt original accepted or retrieval repeated")
		}
	}
}
