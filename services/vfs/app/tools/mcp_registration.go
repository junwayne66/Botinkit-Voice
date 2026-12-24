package tools

import (
	"bytes"
	"encoding/json"
	"strings"
)

const (
	mcpVersionHeader = "MCP-Protocol-Version"
	mcpSessionHeader = "Mcp-Session-Id"
	mcpContentType   = "application/json"
	mcpAccept        = "application/json, text/event-stream"
)

// MCPPin is supplied by the host from its reviewed registration. A change to
// the transport's request header mapping requires a new HeaderVersion.
type MCPPin struct {
	ServerVersion string
	HeaderVersion string
	Definition    json.RawMessage
}

func (p MCPPin) definitionDigest(tool string) (string, error) {
	var d struct {
		Name        string
		InputSchema struct {
			Type       string
			Properties map[string]struct{ Type string }
			Required   []string
		}
		Annotations struct{ ReadOnlyHint, DestructiveHint bool }
	}
	if strings.TrimSpace(p.ServerVersion) == "" || strings.TrimSpace(p.HeaderVersion) == "" ||
		json.Unmarshal(p.Definition, &d) != nil || d.Name != tool {
		return "", ErrInvalid
	}
	s := d.InputSchema
	if s.Type != "object" || !d.Annotations.ReadOnlyHint || d.Annotations.DestructiveHint ||
		len(s.Properties) != 2 || s.Properties["ref"].Type != "string" || s.Properties["quarter"].Type != "string" {
		return "", ErrInvalid
	}
	for _, key := range s.Required {
		if key != "ref" && key != "quarter" {
			return "", ErrInvalid
		}
	}
	return mcpDefinitionDigest(p.Definition)
}

func mcpDefinitionDigest(raw json.RawMessage) (string, error) {
	// Object key ordering is not part of the MCP definition.
	var definition any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&definition); err != nil {
		return "", ErrInvalid
	}
	return contractDigest(definition), nil
}
