package access

import (
	"testing"
	"time"
)

func TestBoundScopes(t *testing.T) {
	a := Scope{Subject: "a", Device: "one", Workspace: "x", Purpose: "report", Verified: true, Private: true, Actions: []string{"task.read"}, Sources: []string{"doc"}, Destinations: []string{"reports"}, Version: 1, ExpiresAt: time.Now().Add(time.Minute)}
	r := NewRegistry()
	if err := r.Bind("call1", a); err != nil {
		t.Fatal(err)
	}
	a.Actions[0] = "admin"
	s, err := r.Resolve("call1", "task.read")
	if err != nil || s.Subject != "a" || s.Require("admin") == nil || !s.AllowsSource("doc") || s.AllowsSource("other") || !s.AllowsDestination("reports") {
		t.Fatal("scope altered")
	}
	if _, err = r.Resolve("call2", "task.read"); err == nil {
		t.Fatal("unbound call")
	}
	if r.Bind("call1", a) == nil {
		t.Fatal("same version replacement")
	}
	if !r.Revoke("call1", 2) || s.Require("task.read") == nil || r.Bind("call1", a) == nil {
		t.Fatal("revoked grant or stale version accepted")
	}
	for _, bad := range []func(*Scope){func(x *Scope) { x.Verified = false }, func(x *Scope) { x.ExpiresAt = time.Now() }, func(x *Scope) { x.Workspace = "" }} {
		s := a
		bad(&s)
		if r.Bind("unknown", s) == nil {
			t.Fatal("invalid identity")
		}
	}
}
