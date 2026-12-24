// Package tools runs registered report tools on the worker lane only.
package tools

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"maps"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"vfs.local/server/app/access"
	"vfs.local/server/app/reports"
)

var (
	ErrInvalid  = reports.ErrInvalid
	ErrEvidence = reports.ErrEvidence
)

type Document = reports.Document
type Source interface {
	Fetch(ctx context.Context, ref, quarter string) (Document, error)
}

// Files is a custom read-only tool. Its filesystem and paths are selected by
// the host. A source reference supplied by a caller is never used as a path.
type Files struct {
	FS    fs.FS
	Paths map[string]string
}

func (f Files) Fetch(ctx context.Context, ref, quarter string) (Document, error) {
	if err := ctx.Err(); err != nil {
		return Document{}, err
	}
	path, ok := f.Paths[ref]
	if !ok {
		return Document{}, access.ErrDenied
	}
	in, err := f.FS.Open(path)
	if err != nil {
		return Document{}, ErrEvidence
	}
	defer in.Close()
	data, err := io.ReadAll(io.LimitReader(in, 65537))
	if err != nil || len(data) > 65536 || !utf8.Valid(data) {
		return Document{}, ErrInvalid
	}
	var d Document
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if dec.Decode(&d) != nil || dec.Decode(new(any)) != io.EOF || d.Quarter != quarter || d.Ref != ref {
		return Document{}, ErrInvalid
	}
	return d, nil
}

type ToolSpec struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Kind      string `json:"kind"`
	TimeoutMS int    `json:"timeout_ms"`
}
type Binding struct {
	ToolSpec
	Source Source
}
type Catalog struct {
	bindings map[string]registeredReader
}

type registeredReader struct {
	registration ToolRegistration
	source       Source
}

func NewCatalog(bindings map[string]Binding) (*Catalog, error) {
	c := &Catalog{bindings: make(map[string]registeredReader, len(bindings))}
	for ref, b := range bindings {
		toolRef := b.Name + "@" + b.Version
		if b.Source == nil || !versioned(toolRef) || toolRef == reportToolRef || b.TimeoutMS <= 0 || b.TimeoutMS > 30000 || !versioned(ref) {
			return nil, ErrInvalid
		}
		mcp, isMCP := b.Source.(*MCP)
		cancel, provider := "local", ""
		switch b.Kind {
		case "custom":
			if isMCP {
				return nil, ErrInvalid
			}
			switch files := b.Source.(type) {
			case Files:
				provider = files.Paths[ref]
				files.Paths = maps.Clone(files.Paths)
				b.Source = files
			case *Files:
				if files == nil {
					return nil, ErrInvalid
				}
				provider = files.Paths[ref]
				b.Source = Files{FS: files.FS, Paths: maps.Clone(files.Paths)}
			}
		case "mcp":
			if !isMCP || mcp == nil || mcp.tool != b.Name {
				return nil, ErrInvalid
			}
			cancel, provider = "http_wait", mcp.contract
		default:
			return nil, ErrInvalid
		}
		reg := ToolRegistration{
			ToolRef: toolRef, Spec: b.ToolSpec, Effect: "read", InputSchema: "ReadInput", OutputSchema: "Document",
			Cancel: cancel, Lookup: "unsupported", Idempotency: "none",
		}
		reg.Contract = contractDigest(struct {
			Registration ToolRegistration
			SourceRef    string
			Provider     string
		}{reg, ref, provider})
		c.bindings[ref] = registeredReader{reg, b.Source}
	}
	return c, nil
}
func versioned(ref string) bool {
	name, v, ok := strings.Cut(ref, "@")
	return ok && name != "" && v != "" && !strings.Contains(v, "@") && strings.IndexFunc(ref, unicode.IsSpace) < 0
}
func digest(data []byte) string {
	return reports.Digest(data)
}

func (c *Catalog) retrieve(ctx context.Context, s access.Scope, ref, quarter string) (Document, error) {
	b, ok := c.bindings[ref]
	if !ok {
		return Document{}, ErrInvalid
	}
	return b.fetch(ctx, s, ref, quarter)
}

func (b registeredReader) fetch(ctx context.Context, s access.Scope, ref, quarter string) (Document, error) {
	if !s.AllowsSource(ref) {
		return Document{}, access.ErrDenied
	}
	req, cancel := context.WithTimeout(ctx, time.Duration(b.registration.Spec.TimeoutMS)*time.Millisecond)
	defer cancel()
	if err := req.Err(); err != nil {
		return Document{}, err
	}
	var d Document
	var err error
	if m, ok := b.source.(*MCP); ok {
		d, err = m.fetch(req, ref, quarter, s.AllowsSource)
	} else {
		d, err = b.source.Fetch(req, ref, quarter)
	}
	if req.Err() != nil {
		return Document{}, req.Err()
	}
	if err != nil {
		return Document{}, err
	}
	if !s.AllowsSource(ref) {
		return Document{}, access.ErrDenied
	}
	if !d.Valid(ref, quarter) {
		return Document{}, ErrInvalid
	}
	return d, nil
}
