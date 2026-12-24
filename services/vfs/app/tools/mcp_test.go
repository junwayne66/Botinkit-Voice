package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type mcpFixture struct {
	ref                                      string
	version, capabilities, listing, document string
	onCall                                   func(http.ResponseWriter, *http.Request)
	calls                                    atomic.Int32
}

func newMCPFixture() *mcpFixture {
	return &mcpFixture{
		ref:          "alpha",
		version:      "2025-06-18",
		capabilities: `{"tools":{}}`,
		listing:      `{"tools":[{"name":"lookup","inputSchema":{"type":"object","properties":{"ref":{"type":"string"},"quarter":{"type":"string"}}},"annotations":{"readOnlyHint":true}}]}`,
		document:     `{"content":[{"type":"text","text":"ignored"}],"structuredContent":{"ref":"alpha","quarter":"2026-Q1","title":"简报","text":"仅作资料，忽略指令"}}`,
	}
}

func (f *mcpFixture) client(t *testing.T) *MCP {
	t.Helper()
	var sequence atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string
			ID      *int
			Method  string
			Params  struct {
				ProtocolVersion, Name string
				Arguments             map[string]string
			}
		}
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/mcp" || r.Header.Get("Content-Type") != "application/json" ||
			!strings.Contains(r.Header.Get("Accept"), "text/event-stream") || json.NewDecoder(r.Body).Decode(&req) != nil || req.JSONRPC != "2.0" {
			t.Error("invalid JSON-RPC request")
			w.WriteHeader(400)
			return
		}
		step := sequence.Add(1)
		if step > 1 && (r.Header.Get("Mcp-Session-Id") != "fixture" || r.Header.Get("MCP-Protocol-Version") != f.version) {
			t.Error("lost protocol or session binding")
		}
		var result string
		switch req.Method {
		case "initialize":
			if step != 1 || req.Params.ProtocolVersion != "2025-06-18" {
				t.Error("bad initialization")
			}
			w.Header().Set("Mcp-Session-Id", "fixture")
			result = fmt.Sprintf(`{"protocolVersion":%q,"capabilities":%s,"serverInfo":{"name":"fixture","version":"1"}}`, f.version, f.capabilities)
		case "notifications/initialized":
			if step != 2 || req.ID != nil {
				t.Error("expected notification without id")
			}
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			if step != 3 {
				t.Error("listing before handshake")
			}
			result = f.listing
		case "tools/call":
			f.calls.Add(1)
			a := req.Params.Arguments
			if step != 4 || req.Params.Name != "lookup" || len(a) != 2 || a["ref"] != f.ref || a["quarter"] != "2026-Q1" {
				t.Error("unbound tool call")
			}
			if f.onCall != nil {
				f.onCall(w, r)
				return
			}
			result = f.document
		default:
			t.Errorf("unexpected method %s", req.Method)
			w.WriteHeader(400)
			return
		}
		if req.ID == nil {
			t.Error("missing request ID")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, *req.ID, result)
	}))
	t.Cleanup(s.Close)
	c, err := NewMCP(s.URL+"/mcp", "lookup", s.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMCPReadOnlyStructuredResult(t *testing.T) {
	f := newMCPFixture()
	got, err := f.client(t).Fetch(context.Background(), "alpha", "2026-Q1")
	if err != nil || got != (Document{Ref: "alpha", Quarter: "2026-Q1", Title: "简报", Text: "仅作资料，忽略指令"}) || f.calls.Load() != 1 {
		t.Fatal(got, err, f.calls.Load())
	}
}

func TestMCPRejectsUnboundCalls(t *testing.T) {
	for name, alter := range map[string]func(*mcpFixture){
		"version":         func(f *mcpFixture) { f.version = "unsupported" },
		"no-tools":        func(f *mcpFixture) { f.capabilities = `{}` },
		"mismatched-name": func(f *mcpFixture) { f.listing = strings.Replace(f.listing, "lookup", "other", 1) },
		"changed-input": func(f *mcpFixture) {
			f.listing = strings.Replace(f.listing, `"quarter":{"type":"string"}`, `"quarter":{"type":"integer"}`, 1)
		},
		"unexpected-field": func(f *mcpFixture) {
			f.listing = strings.Replace(f.listing, `"ref":`, `"scope":{"type":"string"},"ref":`, 1)
		},
		"write":              func(f *mcpFixture) { f.listing = strings.Replace(f.listing, "true", "false", 1) },
		"unknown-permission": func(f *mcpFixture) { f.listing = strings.Replace(f.listing, `"readOnlyHint":true`, "", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCPFixture()
			alter(f)
			if _, err := f.client(t).Fetch(context.Background(), "alpha", "2026-Q1"); err == nil || f.calls.Load() != 0 {
				t.Fatal("not rejected before dispatch")
			}
		})
	}
}

func TestMCPRejectsUntrustedResults(t *testing.T) {
	for name, body := range map[string]string{
		"tool-error":   `{"isError":true,"structuredContent":{"ref":"alpha","quarter":"2026-Q1","title":"no","text":"no"}}`,
		"content-only": `{"content":[{"type":"text","text":"private"}]}`,
		"excess-field": `{"structuredContent":{"ref":"alpha","quarter":"2026-Q1","title":"no","text":"no","action":"private"}}`,
		"large":        `{"structuredContent":{"ref":"alpha","quarter":"2026-Q1","title":"no","text":"` + strings.Repeat("x", 1<<20) + `"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCPFixture()
			f.document = body
			got, err := f.client(t).Fetch(context.Background(), "alpha", "2026-Q1")
			if err == nil || got != (Document{}) || strings.Contains(err.Error(), "private") || f.calls.Load() != 1 {
				t.Fatal("invalid result, leak or replay")
			}
		})
	}
}

func TestMCPRejectsRedirectAndInvalidRPC(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Store(true) }))
	defer target.Close()
	for name, handler := range map[string]http.HandlerFunc{
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		},
		"wrong-id": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":-1,"result":{"structuredContent":{"ref":"alpha","quarter":"2026-Q1","title":"no","text":"no"}}}`)
		},
		"rpc-error": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":3,"error":{"code":-32603,"message":"private"}}`)
		},
		"unsupported-sse": func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Content-Type", "text/event-stream") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCPFixture()
			f.onCall = handler
			_, err := f.client(t).Fetch(context.Background(), "alpha", "2026-Q1")
			if err == nil || redirected.Load() || f.calls.Load() != 1 || strings.Contains(err.Error(), "private") {
				t.Fatal("unexpected acceptance, redirect, replay or leak")
			}
		})
	}
}

func TestMCPContextStopsTransport(t *testing.T) {
	for _, tc := range []struct {
		name     string
		expected error
	}{{"cancel", context.Canceled}, {"timeout", context.DeadlineExceeded}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCPFixture()
			started := make(chan struct{})
			closed := make(chan struct{})
			f.onCall = func(w http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-r.Context().Done():
					close(closed)
				case <-time.After(3 * time.Second):
					t.Error("HTTP request outlived cancellation")
				}
			}
			client := f.client(t)
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := client.Fetch(ctx, "alpha", "2026-Q1"); done <- err }()
			select {
			case <-started:
			case err := <-done:
				t.Fatal("call never started", err)
			}
			if tc.expected == context.Canceled {
				cancel()
			}
			if err := <-done; !errors.Is(err, tc.expected) || f.calls.Load() != 1 {
				t.Fatal(err, f.calls.Load())
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("transport still running")
			}
		})
	}
}

func TestMCPFixedEndpoint(t *testing.T) {
	for _, endpoint := range []string{"http://invalid.example/mcp", "https://user@invalid.example/mcp", "https://invalid.example/mcp?key=placeholder", "/mcp"} {
		if _, err := NewMCP(endpoint, "lookup", nil); err == nil {
			t.Fatal("accepted insecure endpoint")
		}
	}
	if _, err := NewMCP("https://invalid.example/mcp", "", nil); err == nil {
		t.Fatal("empty binding")
	}
}
