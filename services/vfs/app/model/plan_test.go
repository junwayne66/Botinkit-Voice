package model

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPlanConsumesOnlyCompleteAdvertisedActions(t *testing.T) {
	const delta = `data: {"choices":[{"delta":{"content":"{\"name\":\"read_text_file\",\"arguments\":{\"pa"}}]}
data: {"choices":[{"delta":{"content":"th\":\"行李单.txt\"}}"},"finish_reason":"stop"}]}
data: [DONE]
`
	read := func(src string) (step, error) {
		return readPlan(strings.NewReader(src), map[string]any{}, time.Now(), []string{"speak", "read_text_file"})
	}
	v, err := read(delta)
	if err != nil || v.Name != "read_text_file" || string(v.Arguments) != `{"path":"行李单.txt"}` {
		t.Fatal(v, err)
	}
	for _, bad := range []string{strings.Replace(delta, "[DONE]", "", 1), strings.Replace(delta, "read_text_file", "shell", 1), strings.Replace(delta, "read_text_file", "<|reset|>", 1), strings.Replace(delta, "stop", "length", 1)} {
		if _, err := read(bad); err == nil {
			t.Fatal("accepted incomplete or unavailable step")
		}
	}
}
func TestPlanOnlyAdvertisesGrantedCapabilities(t *testing.T) {
	d := &desktopCall{link: &desktopLink{tools: desktopTools{Names: []string{"read_text_file", "shell", "browser_navigate"}, Files: []string{"行李单.txt"}}}}
	for _, c := range []struct {
		scope       Scope
		read, timer bool
	}{
		{Scope{}, false, false}, {Scope{Allow: true, Tasks: true, Reading: true}, false, true}, {Scope{Allow: true}, true, false}, {Scope{Allow: true, Tasks: true}, true, true}, {Scope{Tasks: true}, false, false},
	} {
		tools := d.available(c.scope, false)
		b, _ := json.Marshal(tools)
		s := string(b)
		if strings.Contains(s, "shell") || strings.Contains(s, "browser_navigate") || strings.Contains(s, "read_text_file") != c.read || strings.Contains(s, "set_timer") != c.timer {
			t.Fatal(s)
		}
	}
	for _, arg := range []string{`{"path":".."}`, `{"path":"行李单.txt","url":"other"}`, `{}`} {
		if _, err := d.Read(context.Background(), "read_text_file", arg); err == nil {
			t.Fatal("accepted unscoped read")
		}
	}
}

func TestOperationFormatBindsArgumentsToOneAction(t *testing.T) {
	d := &desktopCall{link: &desktopLink{}}
	for _, scope := range []Scope{{Allow: true, Tasks: true}, {Disputed: true, Allow: true, Tasks: true}} {
		tools := d.available(scope, false)
		raw, err := json.Marshal(operationFormat(tools))
		if err != nil {
			t.Fatal(err)
		}
		var format struct {
			JSONSchema struct {
				Schema struct {
					AnyOf []struct {
						Properties struct {
							Name      struct{ Const string }
							Arguments struct{ Required []string }
						}
					}
				}
			} `json:"json_schema"`
		}
		if json.Unmarshal(raw, &format) != nil {
			t.Fatal(string(raw))
		}
		cases := format.JSONSchema.Schema.AnyOf
		if len(cases) != len(tools) || (scope.Disputed && len(cases) != 1) {
			t.Fatal(string(raw))
		}
		for _, item := range cases {
			want := map[string]string{"speak": "text", "set_timer": "seconds", "save_note": "text"}
			if strings.Join(item.Properties.Arguments.Required, ",") != want[item.Properties.Name.Const] {
				t.Fatal(string(raw))
			}
		}
	}
}

// Some structured decoders close valid JSON at an opening quote in
// prose. Only speech may be regenerated from the existing receipt.
func TestIncompleteToolSpeech(t *testing.T) {
	for _, tc := range []struct {
		reply   string
		success bool
	}{
		{"展览在**东馆**。", true},
		{"去看", false},
		{`{"name":"save_note","arguments":{"text":"写入","after_hangup":true}}`, false},
	} {
		var calls atomic.Int32
		client := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			step := calls.Add(1)
			var text string
			switch step {
			case 1:
				text = `{"name":"read_text_file","arguments":{"path":"计划.txt"}}`
			case 2:
				text = `{"name":"speak","arguments":{"text":"核对完了。计划里写着去看"}}`
			case 3:
				if strings.Contains(string(body), `"response_format"`) || strings.Contains(string(body), `"tools"`) || !strings.Contains(string(body), "展览在东馆") {
					t.Error("expected speech-only repair")
				}
				text = tc.reply
			default:
				t.Error("unbounded repair")
				return
			}
			b, _ := json.Marshal(text)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
		})
		d := &desktopCall{Client: client, link: &desktopLink{tools: desktopTools{Names: []string{"read_text_file"}, Files: []string{"计划.txt"}}}}
		reads := 0
		scope := Scope{Allow: true, Tasks: true, Read: func(context.Context, string, string, string) (string, error) {
			reads++
			return "展览在东馆。", nil
		}}
		result, err := d.Plan(context.Background(), Request{ID: "demo"}, Transcript{Text: "看看计划，去哪个馆？"}, scope, nil)
		if tc.success != (err == nil) || tc.success && result.Answer != "展览在东馆。" || result.Draft != nil || reads != 1 || calls.Load() != 3 {
			t.Fatalf("result=%+v err=%v reads=%d calls=%d", result, err, reads, calls.Load())
		}
	}
}

func TestAnswerWithoutToolCanEndInsideAQuote(t *testing.T) {
	var calls atomic.Int32
	c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		content := `{"name":"speak","arguments":{"text":"我不能放音乐，不过你可以在应用里搜"}}`
		if calls.Add(1) > 1 {
			content = "我不能播放音乐，你可以在音乐应用中搜索轻音乐。"
		}
		b, _ := json.Marshal(content)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
	})
	desktop := &desktopCall{Client: c, link: &desktopLink{}}
	plan, err := desktop.Plan(context.Background(), Request{ID: "simple"}, Transcript{Text: "放点音乐吧。"}, Scope{Allow: true}, nil)
	if err != nil || plan.Answer != "我不能播放音乐，你可以在音乐应用中搜索轻音乐。" || calls.Load() != 2 {
		t.Fatalf("answer %q, calls %d, err %v", plan.Answer, calls.Load(), err)
	}
}

func TestMaterialConflictOnlyClarifies(t *testing.T) {
	d := &desktopCall{link: &desktopLink{}, Client: &Client{}}
	p, err := d.Plan(context.Background(), Request{}, Transcript{Text: "查一下第十条"}, Scope{Disputed: true}, nil)
	if err != nil || p.Quiet || p.Draft != nil || !strings.HasSuffix(p.Answer, "？") {
		t.Fatal("need a clarification, not a claim of missing capability", p, err)
	}
}

func TestFollowUpGetsEvidenceAdjacentToCurrentRequest(t *testing.T) {
	const request = "改成三个人，还差什么？"
	const fact = "每人要两张纸，彩贴可选。"
	const unfinished = "等等，先别查了。"
	client := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var packet struct{ Messages []Message }
		if err := json.NewDecoder(r.Body).Decode(&packet); err != nil {
			t.Error(err)
			return
		}
		msg := packet.Messages
		if len(msg) != 5 || msg[1].Content != "两个人够用吗？" || msg[2].Role != "assistant" ||
			msg[3].Role != "user" || !strings.Contains(msg[3].Content, fact) || !strings.Contains(msg[3].Content, unfinished) ||
			msg[4].Role != "user" || msg[4].Content != request {
			t.Error("prior exchange, quoted evidence, and current request are not distinct or in order")
		}
		b, _ := json.Marshal(`{"name":"speak","arguments":{"text":"还缺两张纸。"}}`)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
	})
	d := &desktopCall{Client: client, link: &desktopLink{}}
	history := []Message{{Role: "user", Content: "两个人够用吗？"}, {Role: "assistant", Content: "刚好够用。"},
		{Role: "user", Content: unfinished}}
	result, err := d.Plan(context.Background(), Request{ID: "exercise", History: history}, Transcript{Text: request}, Scope{Allow: true, Tasks: true, Evidence: []string{fact}}, nil)
	if err != nil || result.Draft != nil || result.Answer != "还缺两张纸。" {
		t.Fatal(result, err)
	}
}

func TestLimitedSpeechRetriesOnlyAsPlainText(t *testing.T) {
	const spoken = `{"name": "speak", "arguments": {"text":"不应沿用的残片`
	const complete = "小刺猬想找到回家的路，萤火虫帮它照亮了山坡。"
	for _, tc := range []struct {
		key, partial, finish, repair string
		allowed, success             bool
		wantCalls                    int32
	}{
		{"story", spoken, "length", complete, true, true, 2},
		{"unfinished draft", `{"name":"save_note","arguments":{"text":"speak`, "length", complete, true, false, 1},
		{"unfinished discriminator", `{"name":"spe`, "length", complete, true, false, 1},
		{"corrupt stop", spoken, "stop", complete, true, false, 1},
		{"no normal reply authority", spoken, "length", complete, false, false, 1},
		{"no second retry", spoken, "length", "没说完", true, false, 2},
		{"no upgrade", spoken, "length", `{"name":"set_timer","arguments":{"seconds":30}}`, true, false, 2},
	} {
		t.Run(tc.key, func(t *testing.T) {
			var calls atomic.Int32
			c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				var req map[string]any
				if json.Unmarshal(raw, &req) != nil {
					t.Error("invalid request")
					return
				}
				text, finish := tc.partial, tc.finish
				if calls.Add(1) > 1 {
					if req["tools"] != nil || req["response_format"] != nil || strings.Contains(string(raw), "不应沿用的残片") || !strings.Contains(string(raw), "讲个故事") {
						t.Error("expected new speech using only original context")
					}
					text, finish = tc.repair, "stop"
				}
				b, _ := json.Marshal(text)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"%s\"}]}\n\ndata: [DONE]\n\n", b, finish)
			})
			d := &desktopCall{Client: c, link: &desktopLink{}}
			metrics := map[string]any{}
			result, err := d.Plan(context.Background(), Request{ID: "length"}, Transcript{Text: "讲个故事。", Metrics: metrics}, Scope{Allow: tc.allowed, Tasks: tc.allowed}, nil)
			if tc.success != (err == nil) || result.Draft != nil || calls.Load() != tc.wantCalls || tc.success && (result.Answer != complete || metrics["speech_repair"] != true || metrics["llm_calls"] != 2) {
				t.Fatalf("answer=%+v err=%v calls=%d", result, err, calls.Load())
			}
		})
	}
}

func TestSpokenReplyCannotSetListening(t *testing.T) {
	const status = "旁听状态请看通话窗口。"
	for reply, want := range map[string]string{
		"好的，小田开始旁听啦。":     status,
		"我已经进入旁听模式了。":     status,
		"好，我来旁听。":         status,
		"已结束旁听，恢复正常对话。":   status,
		"好的，我会安静地旁听。":     status,
		"进入旁听模式，我不会主动说话。": "进入旁听模式，我不会主动说话。",
		"你可以说“小婷，开始旁听”。":  "你可以说“小婷，开始旁听”。",
		"我在旁听，你们提出了两个方案。": "你们提出了两个方案。",
		"十点到公园。我已经开始旁听了。": "十点到公园。",
		"我已经记住了。我来旁听。":    "这次没有更新个人记忆。",
	} {
		client := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			action, _ := json.Marshal(`{"name":"speak","arguments":{"text":"` + reply + `"}}`)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", action)
		})
		d := &desktopCall{Client: client, link: &desktopLink{}}
		p, err := d.Plan(context.Background(), Request{ID: "test"}, Transcript{Text: "我们在说旁听。"}, Scope{Allow: true}, func(string, map[string]any) error { return nil })
		if err != nil || p.Answer != want || p.Memory != nil || p.Draft != nil {
			t.Error("no state receipt", reply, p.Answer, err)
		}
	}
}
