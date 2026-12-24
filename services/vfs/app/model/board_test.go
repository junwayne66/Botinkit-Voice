package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func boardFragment(name, args string, index int) toolDelta {
	var part toolDelta
	data, _ := json.Marshal(map[string]any{"index": index, "function": map[string]string{"name": name, "arguments": args}})
	_ = json.Unmarshal(data, &part)
	return part
}

func TestDisplayBoard(t *testing.T) {
	var board boardCall
	if _, _, err := board.result("stop"); err != nil {
		t.Fatal(err)
	}
	for _, part := range []toolDelta{
		boardFragment("display_", `{"speech":"短句。","markdown":"## 清`, 0),
		boardFragment("board", `单"}`, 0),
	} {
		if err := board.add(part); err != nil {
			t.Fatal(err)
		}
	}
	speech, markdown, err := board.result("tool_calls")
	if err != nil || speech != "短句。" || markdown != "## 清单" {
		t.Fatalf("speech %q markdown %q err %v", speech, markdown, err)
	}
}

func TestBoardContentPolicy(t *testing.T) {
	for _, tc := range []struct {
		text  string
		valid bool
	}{
		{"## 清单\n- [资料](https://docs.example.invalid/guide)\n\n`a < b`", true},
		{"| 类型 | 数量 |\n|---|---|\n| 已确认 | 3 |", true},
		{"<b>标题</b>", false},
		{"![图](https://docs.example.invalid/image)", false},
		{"[本机](file:///notes)", false},
		{"[引用][note]\n[note]: local", false},
		{"标题\u0001", false},
		{"标题\u202e", false},
	} {
		data, _ := json.Marshal(map[string]string{"speech": "请看。", "markdown": tc.text})
		var b boardCall
		if err := b.add(boardFragment("display_board", string(data), 0)); err != nil {
			t.Fatal(err)
		}
		_, _, err := b.result("tool_calls")
		if (err == nil) != tc.valid {
			t.Errorf("wrong board policy for %q", tc.text)
		}
	}
}

func TestRejectIncompleteOrForeignTool(t *testing.T) {
	const valid = `{"speech":"好","markdown":"## 清单"}`
	part := boardFragment("display_board", valid, 0)
	for _, tc := range []struct {
		name, finish string
		parts        []toolDelta
	}{
		{"unfinished", "length", []toolDelta{part}},
		{"wrong-name", "tool_calls", []toolDelta{boardFragment("other", valid, 0)}},
		{"parallel", "tool_calls", []toolDelta{boardFragment("display_board", valid, 1)}},
		{"repeated", "tool_calls", []toolDelta{part, part}},
		{"missing-call", "tool_calls", nil},
		{"untyped", "stop", []toolDelta{{}}},
		{"oversize", "tool_calls", []toolDelta{boardFragment("display_board", valid+strings.Repeat(" ", 16384), 0)}},
	} {
		var call boardCall
		var err error
		for _, p := range tc.parts {
			if err = call.add(p); err != nil {
				break
			}
		}
		if err == nil {
			_, _, err = call.result(tc.finish)
		}
		if err == nil {
			t.Errorf("accepted %s", tc.name)
		}
	}
	for _, args := range []string{
		"{", `{"markdown":"x"}`, `{"speech":"ok","markdown":4}`,
		`{"speech":"ok","markdown":"x","extra":true}`,
		`{"speech":"ok","markdown":" "}`,
		`{"speech":"` + strings.Repeat("字", 121) + `","markdown":"x"}`,
		`{"speech":"ok","markdown":"` + strings.Repeat("字", 4097) + `"}`,
	} {
		var call boardCall
		if err := call.add(boardFragment("display_board", args, 0)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := call.result("tool_calls"); err == nil {
			t.Errorf("accepted invalid arguments (length %d)", len(args))
		}
	}
}
