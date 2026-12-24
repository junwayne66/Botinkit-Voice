package model

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This call can only present a completed display. It never dispatches work.
var boardTool = map[string]any{
	"type": "function",
	"function": map[string]any{
		"name":        "display_board",
		"description": "在用户的聊天板上展示便于阅读的解释、表格或步骤。普通口头回答不要调用。",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"speech":   map[string]string{"type": "string", "description": "只读这一句简短的中文口语，不念表格和标记"},
				"markdown": map[string]string{"type": "string", "description": "供用户看的简明 Markdown，最多两百字，禁止 HTML 和图片"},
			},
			"required":             []string{"speech", "markdown"},
			"additionalProperties": false,
		},
	},
}

type toolDelta struct {
	ID       string
	Index    *int
	Type     string
	Function *struct{ Name, Arguments string }
}

type boardCall struct {
	name   string
	args   strings.Builder
	length int
}

func (b *boardCall) add(delta toolDelta) error {
	if delta.Index == nil || *delta.Index != 0 || (delta.Type != "" && delta.Type != "function") || delta.Function == nil {
		return fail("llm", "unexpected_call")
	}
	fn := delta.Function
	b.name += fn.Name
	b.length += utf8.RuneCountInString(fn.Arguments)
	if b.length > 16384 || !strings.HasPrefix("display_board", b.name) {
		return fail("llm", "invalid_display")
	}
	b.args.WriteString(fn.Arguments)
	return nil
}

func (b *boardCall) result(finish string) (string, string, error) {
	if b.name == "" && b.args.Len() == 0 && finish == "stop" {
		return "", "", nil
	}
	if b.name != "display_board" || finish != "tool_calls" {
		return "", "", fail("llm", "incomplete_display")
	}
	var data map[string]string
	if json.Unmarshal([]byte(b.args.String()), &data) != nil || len(data) != 2 {
		return "", "", fail("llm", "invalid_fields")
	}
	speech, markdown := data["speech"], data["markdown"]
	if strings.TrimSpace(speech) == "" || strings.TrimSpace(markdown) == "" || utf8.RuneCountInString(speech) > 120 || utf8.RuneCountInString(markdown) > 4096 {
		return "", "", fail("llm", "invalid_display")
	}
	if !validBoardText(speech) || !validBoardText(markdown) {
		return "", "", fail("llm", "invalid_display")
	}
	return strings.TrimSpace(speech), strings.TrimSpace(markdown), nil
}

// Only inline web links are part of the board format. Renderers must still
// use text nodes, never interpret the message as HTML or load remote media.
var unsupportedMarkup = regexp.MustCompile(`<[a-zA-Z!/?]|!\[|\]\s*\[|(?m)^\s*\[[^]\n]+\]:`)

func validBoardText(text string) bool {
	for _, r := range text {
		if (unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r') || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			return false
		}
	}
	if unsupportedMarkup.MatchString(text) {
		return false
	}
	for {
		_, target, found := strings.Cut(text, "](")
		if !found {
			return true
		}
		raw, rest, closed := strings.Cut(target, ")")
		u, err := url.Parse(raw)
		if !closed || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
			strings.ContainsAny(raw, "\\<>()") || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
			return false
		}
		decoded, err := url.PathUnescape(raw)
		if err != nil || strings.IndexFunc(decoded, unicode.IsControl) >= 0 {
			return false
		}
		text = rest
	}
}
