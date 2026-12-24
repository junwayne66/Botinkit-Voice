package tools

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"vfs.local/server/app/access"
)

const reportToolRef = "report@1"

type ToolRegistration struct {
	ToolRef      string   `json:"tool_ref"`
	Spec         ToolSpec `json:"spec"`
	Contract     string   `json:"contract"`
	InputSchema  string   `json:"input_schema"`
	OutputSchema string   `json:"output_schema"`
	ScopeRef     string   `json:"scope_ref"`
	Effect       string   `json:"effect"`
	Cancel       string   `json:"cancel"`
	Lookup       string   `json:"lookup"`
	Idempotency  string   `json:"idempotency"`
	ResultOwner  string   `json:"result_owner"`
}

type ReadInput struct {
	Ref     string `json:"ref"`
	Quarter string `json:"quarter"`
}

type ToolRequest struct {
	Method         string     `json:"method"`
	ToolRef        string     `json:"tool_ref"`
	ScopeRef       string     `json:"scope_ref"`
	OperationID    string     `json:"operation_id"`
	IdempotencyKey string     `json:"idempotency_key"`
	Contract       string     `json:"contract"`
	DeadlineAt     int64      `json:"deadline_at"`
	Input          *ReadInput `json:"input,omitempty"`
}

// ReaderRegistration returns the host's definition in a resolved scope.
func (c *Catalog) ReaderRegistration(scopeRef string, s access.Scope, ref string) (ToolRegistration, error) {
	if !requestID(scopeRef) || !s.Private || s.Require("task.read") != nil || !s.AllowsSource(ref) {
		return ToolRegistration{}, access.ErrDenied
	}
	b, ok := c.bindings[ref]
	if !ok {
		return ToolRegistration{}, ErrInvalid
	}
	reg := b.registration
	reg.ScopeRef, reg.ResultOwner = scopeRef, s.Subject
	// A scope reference can be rebound, so pin the grant as well as the tool definition.
	reg.Contract = contractDigest(struct {
		Contract, ScopeRef, Subject, Workspace, Device, Purpose string
		Version                                                 int64
	}{reg.Contract, scopeRef, s.Subject, s.Workspace, s.Device, s.Purpose, s.Version})
	return reg, nil
}

// reportRegistration pins the writer and the selected readers as one approval contract.
func (c *Catalog) reportRegistration(refs []string) (ToolRegistration, error) {
	if len(refs) == 0 || len(refs) > 16 {
		return ToolRegistration{}, ErrInvalid
	}
	selected := make(map[string]string, len(refs))
	for _, ref := range refs {
		b, ok := c.bindings[ref]
		if !ok || selected[ref] != "" {
			return ToolRegistration{}, ErrInvalid
		}
		selected[ref] = b.registration.Contract
	}
	reg := ToolRegistration{
		ToolRef: reportToolRef, Spec: ToolSpec{Name: "report", Version: "1", Kind: "custom", TimeoutMS: 30000},
		Effect: "write", InputSchema: "C05.Claim", OutputSchema: "C05.Receipt",
		Cancel: "before_publish", Lookup: "operation_key", Idempotency: "operation_key",
	}
	reg.Contract = contractDigest(struct {
		Registration ToolRegistration
		Sources      map[string]string
	}{reg, selected})
	return reg, nil
}

func (c *Catalog) Contract(refs []string) (string, error) {
	reg, err := c.reportRegistration(refs)
	return reg.Contract, err
}

// Invoke accepts a read request on a scope resolved by the trusted caller.
// The scope reference on the request cannot select another caller's grant.
func (c *Catalog) Invoke(ctx context.Context, scopeRef string, s access.Scope, req ToolRequest) (Document, error) {
	if req.Method != "invoke" || req.Input == nil || !versioned(req.Input.Ref) ||
		!quarterPattern.MatchString(req.Input.Quarter) || req.DeadlineAt <= 0 ||
		!requestID(req.ScopeRef) || !requestID(req.OperationID) || !requestID(req.IdempotencyKey) {
		return Document{}, ErrInvalid
	}
	if req.ScopeRef != scopeRef {
		return Document{}, access.ErrDenied
	}
	reg, err := c.ReaderRegistration(scopeRef, s, req.Input.Ref)
	if err != nil || reg.ToolRef != req.ToolRef || reg.Contract != req.Contract || reg.Effect != "read" || reg.InputSchema != "ReadInput" {
		return Document{}, access.ErrDenied
	}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(req.DeadlineAt))
	defer cancel()
	return c.retrieve(ctx, s, req.Input.Ref, req.Input.Quarter)
}

func requestID(v string) bool {
	return strings.TrimSpace(v) != "" && utf8.ValidString(v) && utf8.RuneCountInString(v) <= 256
}

func contractDigest(definition any) string {
	body, _ := json.Marshal(definition)
	return digest(body)
}
