package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
)

const mcpVersion = "2025-06-18"

// MCP binds one trusted read-only tool. The host supplies the transport
// (including any credentials); neither the model nor a result chooses a URL.
type MCP struct {
	endpoint, tool, serverVersion, definition, contract string
	allowUnversionedServer                              bool
	client                                              *http.Client
}

// NewMCP uses the C06 baseline for peers that may omit serverInfo.
func NewMCP(endpoint, tool string, transport http.RoundTripper) (*MCP, error) {
	name, _ := json.Marshal(tool)
	pin := MCPPin{
		ServerVersion: "1", HeaderVersion: "1",
		Definition: json.RawMessage(`{"name":` + string(name) + `,"inputSchema":{"type":"object","properties":{"ref":{"type":"string"},"quarter":{"type":"string"}}},"annotations":{"readOnlyHint":true}}`),
	}
	return newMCP(endpoint, tool, transport, pin, true)
}

func NewPinnedMCP(endpoint, tool string, transport http.RoundTripper, pin MCPPin) (*MCP, error) {
	return newMCP(endpoint, tool, transport, pin, false)
}

func newMCP(endpoint, tool string, transport http.RoundTripper, pin MCPPin, allowUnversionedServer bool) (*MCP, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(tool) == "" {
		return nil, ErrInvalid
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, ErrInvalid
	}
	definition, err := pin.definitionDigest(tool)
	if err != nil {
		return nil, err
	}
	if transport == nil {
		transport = &http.Transport{ForceAttemptHTTP2: true}
	}
	contract := contractDigest(struct {
		Endpoint, Tool, Definition, ServerVersion, HeaderVersion    string
		Protocol, VersionHeader, SessionHeader, ContentType, Accept string
		AllowUnversionedServer                                      bool
	}{
		endpoint, tool, definition, pin.ServerVersion, pin.HeaderVersion,
		mcpVersion, mcpVersionHeader, mcpSessionHeader, mcpContentType, mcpAccept, allowUnversionedServer,
	})
	return &MCP{endpoint: endpoint, tool: tool, definition: definition, contract: contract,
		serverVersion: pin.ServerVersion, allowUnversionedServer: allowUnversionedServer, client: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}, nil
}

// Sessions are request-scoped. A cancelled HTTP call gives no proof of the
// remote operation's state; this adapter never replays it or follows Tasks.
type mcpSession struct {
	*MCP
	sessionID string
}

func (m *MCP) Fetch(ctx context.Context, ref, quarter string) (Document, error) {
	return m.fetch(ctx, ref, quarter, nil)
}

func (m *MCP) fetch(ctx context.Context, ref, quarter string, allowsSource func(string) bool) (Document, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s := mcpSession{MCP: m}
	if err := s.initialize(ctx); err != nil {
		return Document{}, err
	}
	if err := s.checkTool(ctx); err != nil {
		return Document{}, err
	}
	if allowsSource != nil && !allowsSource(ref) {
		return Document{}, access.ErrDenied
	}
	params := map[string]any{"name": m.tool, "arguments": map[string]string{"ref": ref, "quarter": quarter}}
	var result struct {
		Content  json.RawMessage `json:"content"`
		Meta     json.RawMessage `json:"_meta"`
		IsError  bool            `json:"isError"`
		Document *Document       `json:"structuredContent"`
	}
	data, err := s.post(ctx, 3, "tools/call", params)
	if err != nil {
		// A failed exchange provides no authoritative outcome for tools/call.
		return Document{}, errors.Join(actions.ErrUnknown, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&result) != nil || (!result.IsError && result.Document == nil) {
		return Document{}, errors.Join(actions.ErrUnknown, ErrInvalid)
	}
	if result.IsError {
		return Document{}, ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	return *result.Document, nil
}

func (s *mcpSession) initialize(ctx context.Context) error {
	data, err := s.post(ctx, 1, "initialize", map[string]any{
		"protocolVersion": mcpVersion, "capabilities": struct{}{},
		"clientInfo": map[string]string{"name": "botinkit-voice", "version": "1"},
	})
	if err != nil {
		return err
	}
	var init struct {
		ProtocolVersion string
		Capabilities    struct{ Tools *struct{} }
		ServerInfo      *struct{ Version string }
	}
	if json.Unmarshal(data, &init) != nil || init.ProtocolVersion != mcpVersion || init.Capabilities.Tools == nil {
		return ErrInvalid
	}
	if init.ServerInfo == nil {
		if !s.allowUnversionedServer {
			return ErrInvalid
		}
	} else if init.ServerInfo.Version != s.serverVersion {
		return ErrInvalid
	}
	_, err = s.post(ctx, 0, "notifications/initialized", struct{}{})
	return err
}

func (s *mcpSession) checkTool(ctx context.Context) error {
	data, err := s.post(ctx, 2, "tools/list", struct{}{})
	if err != nil {
		return err
	}
	var listing struct{ Tools []json.RawMessage }
	if json.Unmarshal(data, &listing) != nil {
		return ErrInvalid
	}
	found := false
	for _, raw := range listing.Tools {
		var tool struct{ Name string }
		if json.Unmarshal(raw, &tool) != nil {
			return ErrInvalid
		}
		if tool.Name != s.tool {
			continue
		}
		fingerprint, err := mcpDefinitionDigest(raw)
		if found || err != nil || fingerprint != s.definition {
			return ErrInvalid
		}
		found = true
	}
	if !found {
		return ErrInvalid
	}
	return nil
}

func (s *mcpSession) post(ctx context.Context, id int, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if id != 0 {
		payload["id"] = id
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, ErrInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, ErrInvalid
	}
	// Prevent transport-level replay of a request body after a failed send.
	req.GetBody = nil
	req.Header.Set("Content-Type", mcpContentType)
	req.Header.Set("Accept", mcpAccept)
	if method != "initialize" {
		req.Header.Set(mcpVersionHeader, mcpVersion)
		if s.sessionID != "" {
			req.Header.Set(mcpSessionHeader, s.sessionID)
		}
	}
	res, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrEvidence
	}
	defer res.Body.Close()
	if id == 0 && res.StatusCode == http.StatusAccepted {
		return nil, nil
	}
	if id == 0 || res.StatusCode != http.StatusOK {
		return nil, ErrEvidence
	}
	if method == "initialize" {
		s.sessionID = res.Header.Get(mcpSessionHeader)
	}
	mediaType, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || mediaType != mcpContentType {
		return nil, ErrInvalid
	}
	const maxResponse = 256 << 10
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, ErrEvidence
	}
	var reply struct {
		JSONRPC string
		ID      int
		Result  json.RawMessage
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if len(body) > maxResponse || !utf8.Valid(body) || dec.Decode(&reply) != nil || dec.Decode(new(any)) != io.EOF ||
		reply.JSONRPC != "2.0" || reply.ID != id || len(reply.Result) == 0 {
		return nil, ErrInvalid
	}
	return reply.Result, nil
}
