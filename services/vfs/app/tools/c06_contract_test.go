package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
)

func toolContract(t *testing.T, id string, dst any) {
	t.Helper()
	body, err := os.ReadFile("../../../../contracts/v1/cases/" + id + ".json")
	toolCheck(t, err)
	toolCheck(t, json.Unmarshal(body, dst))
}

func toolCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type contractRoundTrip func(*http.Request) (*http.Response, error)

func (f contractRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	return f(r)
}

type contractFiles struct {
	fs.FS
	opens int
}

func (f *contractFiles) Open(name string) (fs.File, error) {
	f.opens++
	return f.FS.Open(name)
}

type c06Case struct {
	Name, Kind, Mode, Error string
	Document                Document
	Calls                   int
	MCPRequests             int `json:"mcp_requests"`
}

func c06Peer(t *testing.T, c c06Case, cancel context.CancelFunc, calls, requests *int) *MCP {
	t.Helper()
	fixture := newMCPFixture()
	steps := []string{"initialize", "notifications/initialized", "tools/list", "tools/call"}
	next := 0
	transport := contractRoundTrip(func(req *http.Request) (*http.Response, error) {
		var rpc struct {
			JSONRPC, Method string
			ID              int
			Params          struct {
				Name, ProtocolVersion string
				Arguments             map[string]string
			}
		}
		toolCheck(t, json.NewDecoder(req.Body).Decode(&rpc))
		if next >= len(steps) || rpc.Method != steps[next] || rpc.JSONRPC != "2.0" ||
			req.Method != http.MethodPost || req.URL.Path != "/mcp" || req.Header.Get("Content-Type") != "application/json" {
			t.Fatal("unexpected MCP request", rpc, next)
		}
		next++
		*requests = next
		if next > 1 && (req.Header.Get("Mcp-Session-Id") != "c06-fixture" || req.Header.Get("MCP-Protocol-Version") != fixture.version) {
			t.Fatal("lost MCP session binding")
		}
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		var response string
		switch rpc.Method {
		case "initialize":
			if rpc.Params.ProtocolVersion != fixture.version {
				t.Fatal("wrong protocol version", rpc)
			}
			w.Header().Set("Mcp-Session-Id", "c06-fixture")
			response = fmt.Sprintf(`{"protocolVersion":%q,"capabilities":{"tools":{}}}`, fixture.version)
		case "notifications/initialized":
			if rpc.ID != 0 {
				t.Fatal("initialization notification carried an ID")
			}
			w.WriteHeader(http.StatusAccepted)
			return w.Result(), nil
		case "tools/list":
			response = fixture.listing
			if c.Mode == "changed" {
				response = strings.Replace(response, `"readOnlyHint":true`, `"readOnlyHint":false`, 1)
			}
		case "tools/call":
			*calls = *calls + 1
			if rpc.Params.Name != "lookup" || len(rpc.Params.Arguments) != 2 ||
				rpc.Params.Arguments["ref"] != c.Document.Ref || rpc.Params.Arguments["quarter"] != c.Document.Quarter {
				t.Fatal("MCP request escaped its input binding", rpc)
			}
			doc := c.Document
			switch c.Mode {
			case "late":
				cancel()
			case "wrong_ref":
				doc.Ref = "ungranted@1"
			case "failure":
				response = `{"isError":true}`
			}
			if response == "" {
				body, err := json.Marshal(doc)
				toolCheck(t, err)
				response = fmt.Sprintf(`{"structuredContent":%s}`, body)
			}
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, rpc.ID, response)
		return w.Result(), nil
	})
	client, err := NewMCP("https://c06.fixture.invalid/mcp", "lookup", transport)
	toolCheck(t, err)
	return client
}

func TestC06Producer(t *testing.T) {
	var cases struct {
		Valid  []json.RawMessage
		Replay []c06Case
	}
	toolContract(t, "C06", &cases)
	specs := map[string]ToolSpec{}
	for _, raw := range cases.Valid[:2] {
		var spec ToolSpec
		toolCheck(t, json.Unmarshal(raw, &spec))
		specs[spec.Kind] = spec
	}
	expected := map[string]error{"": nil, "denied": access.ErrDenied, "evidence": ErrEvidence, "invalid": ErrInvalid, "canceled": context.Canceled}
	for _, c := range cases.Replay {
		t.Run(c.Name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ref := c.Document.Ref
			body, err := json.Marshal(c.Document)
			toolCheck(t, err)
			files := &contractFiles{FS: fstest.MapFS{"source.json": &fstest.MapFile{Data: body}}}
			fileName := "source.json"
			if c.Mode == "missing" {
				fileName = "missing.json"
			}
			var reader Source = Files{FS: files, Paths: map[string]string{ref: fileName}}
			calls, requests := 0, 0
			if c.Kind == "mcp" {
				reader = c06Peer(t, c, cancel, &calls, &requests)
			}
			binding := Binding{ToolSpec: specs[c.Kind], Source: reader}
			catalog, err := NewCatalog(map[string]Binding{ref: binding})
			toolCheck(t, err)
			scope := c06Scope(ref)
			switch c.Mode {
			case "ungranted":
				scope.Sources = []string{"other@1"}
			case "expired":
				scope.ExpiresAt = time.Unix(1, 0)
			case "canceled":
				cancel()
			case "unregistered":
				ref = "unknown@1"
			}
			pinned, err := catalog.Contract([]string{ref})
			if err == nil && c.Mode == "ok" {
				changed := binding
				changed.Version += "-changed"
				changedCatalog, err := NewCatalog(map[string]Binding{ref: changed})
				toolCheck(t, err)
				reports, err := NewReports(changedCatalog, t.TempDir(), "reports", time.Hour)
				toolCheck(t, err)
				job := actions.Task{Proposal: actions.Proposal{Draft: actions.Draft{
					ToolRef: "report@1", Contract: pinned, Args: map[string]string{"quarter": c.Document.Quarter},
					Sources: []string{ref}, Destination: "reports",
				}, OperationID: "op-before-refresh"}, State: "dispatched", DispatchCount: 1}
				executionScope := c06Scope(ref)
				if _, err := reports.Invoke(ctx, executionScope, job); !errors.Is(err, ErrInvalid) || calls+files.opens != 0 {
					t.Fatal("old approval invoked refreshed definition", err, calls, files.opens)
				}
			}
			var doc Document
			if err == nil {
				doc, err = catalog.retrieve(ctx, scope, ref, c.Document.Quarter)
			}
			want, known := expected[c.Error]
			if !known || !errors.Is(err, want) || calls+files.opens != c.Calls {
				t.Fatalf("got %v with %d calls, want %v with %d calls", err, calls+files.opens, want, c.Calls)
			}
			if requests != c.MCPRequests {
				t.Fatalf("got %d MCP requests, want %d", requests, c.MCPRequests)
			}
			if want == nil && doc != c.Document || want != nil && doc != (Document{}) {
				t.Fatal("wrong document or leaked rejected result", doc)
			}
		})
	}
}

func c06Scope(ref string) access.Scope {
	return access.Scope{
		Subject: "alice", Workspace: "demo", Purpose: "report", Device: "private",
		Version: 1, Private: true, Verified: true, ExpiresAt: time.Now().Add(time.Hour),
		Actions: []string{"task.propose", "task.approve", "task.execute", "task.read"},
		Sources: []string{ref}, Destinations: []string{"reports"},
	}
}
