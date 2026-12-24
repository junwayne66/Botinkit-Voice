//go:build cgo

package memoryadapter

import (
	"context"
	"errors"
	"testing"
	"time"

	"vfs.local/memory"
	"vfs.local/server/app/access"
)

func TestPrivateExportAfterHangup(t *testing.T) {
	f := setup(t)
	a := f.attach(t)
	a.Observe(final("only", "以后我的报告先列结论。无关原文。"))
	a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if out, err := a.Wait(ctx); err != nil || out.Processed != 1 {
		t.Fatal(out, err)
	}
	expectDenied := func(b Binding) {
		t.Helper()
		data, err := Export(ctx, f.engine, f.reg, b)
		if len(data) != 0 || !(errors.Is(err, access.ErrDenied) || errors.Is(err, memory.ErrDenied)) {
			t.Fatal("export did not fail closed", len(data), err)
		}
	}
	expectDenied(f.binding)
	grant := f.scope
	grant.Actions = []string{"memory.manage", "memory.export"}
	grant.Private = false
	grant.Version++
	if err := f.reg.Bind(f.binding.OriginalCallKey, grant); err != nil {
		t.Fatal(err)
	}
	expectDenied(f.binding)
	grant.Private = true
	grant.Version++
	if err := f.reg.Bind(f.binding.OriginalCallKey, grant); err != nil {
		t.Fatal(err)
	}
	disabled := f.binding
	disabled.Consent = false
	expectDenied(disabled)
	data, err := Export(ctx, f.engine, f.reg, f.binding)
	if err != nil || len(data) <= 2 {
		t.Fatal("no authorized evidence", err)
	}
	if !f.reg.Revoke(f.binding.OriginalCallKey, grant.Version+1) {
		t.Fatal("revoke")
	}
	expectDenied(f.binding)
}
