//go:build cgo && vfs_sqlite

package memory

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestExportRequiresPrivateOwnerAndBothGrants(t *testing.T) {
	f := setup(t)
	f.ingest(t)
	scope := f.s
	scope.Actions = []string{"memory.manage", "memory.export"}

	for _, tc := range []struct {
		name string
		edit func(*Scope)
	}{
		{"manage only", func(s *Scope) { s.Actions = []string{"memory.manage"} }},
		{"export only", func(s *Scope) { s.Actions = []string{"memory.export"} }},
		{"public", func(s *Scope) { s.Private = false }},
		{"unverified", func(s *Scope) { s.Verified = false }},
		{"no consent", func(s *Scope) { s.Consent = false }},
		{"expired grant", func(s *Scope) { s.ExpiresAt = f.now }},
		{"wrong epoch", func(s *Scope) { s.AuthorityEpoch++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := scope
			tc.edit(&s)
			if data, err := f.Export(ctx, s); data != nil || err != ErrDenied {
				t.Fatalf("export returned %d bytes and %v", len(data), err)
			}
		})
	}

	for _, revoked := range scope.Actions {
		t.Run("revoked "+revoked, func(t *testing.T) {
			s := scope
			checks := 0
			s.Check = func(action string) error {
				if action == revoked {
					checks++
					if checks == 3 {
						return ErrDenied
					}
				}
				return nil
			}
			if data, err := f.Export(ctx, s); data != nil || err != ErrDenied {
				t.Fatalf("export returned %d bytes and %v after %d checks", len(data), err, checks)
			}
		})
	}

	current := f.s
	current.Version++
	_, err := f.Ingest(ctx, current, f.ev)
	must(t, err)
	if data, err := f.Export(ctx, scope); data != nil || err != ErrDenied {
		t.Fatalf("stale scope returned %d bytes and %v", len(data), err)
	}
}

func TestExportMatchesInspectVisibility(t *testing.T) {
	f := setup(t)
	f.ingest(t)
	backup := f.ev
	backup.SourceID, backup.EventID = "b", "backup"
	_, err := f.Ingest(ctx, f.s, backup)
	must(t, err)
	_, err = f.Compact(ctx, f.s, 1)
	must(t, err)

	for _, event := range []struct{ id, source, text string }{
		{"conflict", "b", "以后报告先列风险"},
		{"ungranted", "a", "我喜欢苹果"},
		{"expired", "b", "我喜欢香蕉"},
		{"forgotten", "b", "我喜欢葡萄"},
	} {
		ev := f.ev
		ev.EventID, ev.TurnID, ev.SourceID, ev.Text = event.id, event.id, event.source, event.text
		if event.id == "expired" {
			ev.RetainUntil = f.now.Add(time.Second)
		}
		facts, err := f.Ingest(ctx, f.s, ev)
		must(t, err)
		if event.id == "forgotten" {
			must(t, f.Forget(ctx, f.s, Deletion{RequestID: "forget-fact", FactID: facts[0].ID, ExpectedVersion: facts[0].Version}))
		}
	}
	f.now = f.now.Add(time.Second)

	s := f.s
	s.Actions = []string{"memory.manage", "memory.export"}
	s.Sources = []string{"b"}
	data, err := f.Export(ctx, s)
	must(t, err)
	visible, err := f.Inspect(ctx, s)
	must(t, err)
	if len(visible) != 1 || !visible[0].Cold || visible[0].EventID != backup.EventID || visible[0].SourceID != "b" {
		t.Fatalf("unexpected visible facts: %+v", visible)
	}
	want, err := json.Marshal(visible)
	must(t, err)
	if string(data) != string(want) || strings.Contains(string(data), "无关原文") {
		t.Fatalf("unexpected export: %s", data)
	}

	for _, edit := range []func(*Scope){
		func(s *Scope) { s.Subject = "other-owner" },
		func(s *Scope) { s.Workspace = "other-workspace" },
		func(s *Scope) { s.Purpose = "other-purpose" },
	} {
		other := s
		edit(&other)
		data, err := f.Export(ctx, other)
		must(t, err)
		if string(data) != "[]" {
			t.Fatalf("unexpected cross-partition export: %s", data)
		}
	}
	must(t, f.Forget(ctx, f.s, Deletion{RequestID: "withdraw-b", SourceID: "b"}))
	data, err = f.Export(ctx, s)
	must(t, err)
	if string(data) != "[]" {
		t.Fatalf("unexpected export after source withdrawal: %s", data)
	}
}

func TestExportRejectsOversizeJSON(t *testing.T) {
	f := setup(t)
	s := f.s
	s.Actions = []string{"memory.manage", "memory.export", "memory.write"}
	ev := f.ev
	ev.SourceID = strings.Repeat("源", 256)
	s.Sources = []string{ev.SourceID}

	for i := range 120 {
		ev.EventID = fmt.Sprintf("%s-%03d", strings.Repeat("证", 252), i)
		ev.TurnID = strings.Repeat("轮", 256)
		ev.Text = fmt.Sprintf("项目P%03d叫小刺猬", i)
		_, err := f.Ingest(ctx, s, ev)
		must(t, err)
	}
	if data, err := f.Export(ctx, s); data != nil || err != ErrCapacity {
		t.Fatalf("oversize export returned %d bytes and %v", len(data), err)
	}
}
