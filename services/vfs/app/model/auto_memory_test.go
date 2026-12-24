package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAutomaticMemoryInOneReply(t *testing.T) {
	const excerpt = "以后报告先写风险"
	for _, tc := range []struct {
		allowed       bool
		text, reply   string
		choice, offer bool
	}{
		{true, "小婷，记住，以后报告先写风险。", `{"name":"speak","arguments":{"text":"好，以后先列风险。","memory":{"kind":"preference","topic":"报告"}}}`, true, false},
		{false, "记住我的习惯。", `{"name":"speak","arguments":{"text":"我会记住的。","memory":{"kind":"preference","topic":"报告"}}}`, false, false},
		{true, "我平时做笔记喜欢先写报告的风险。", `{"name":"speak","arguments":{"text":"好，报告先写风险。","memory":{"kind":"preference","topic":"报告"}}}`, true, false},
		{true, "小婷，做笔记，我喜欢先写报告的风险。", `{"name":"speak","arguments":{"text":"好，报告先写风险。","memory":{"kind":"preference","topic":"报告"}}}`, true, false},
		{true, "报告怎么写？", `{"name":"speak","arguments":{"text":"先写风险。","memory":{"kind":"none","topic":""}}}`, false, false},
		{true, "小李，以后报告先列结论。", `{"name":"stay_quiet","arguments":{}}`, false, false},
		{true, "挂断后保存一条笔记，内容是买菜。", `{"name":"save_note","arguments":{"text":"买菜"}}`, false, true},
		{true, "小婷保存笔记。我平时喜欢喝拿铁。", `{"name":"save_note","arguments":{"text":"我平时喜欢喝拿铁。"}}`, false, true},
	} {
		var calls atomic.Int32
		c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var req struct {
				Messages []Message
				Format   json.RawMessage `json:"response_format"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
				return
			}
			personal := tc.allowed && !tc.offer
			if strings.Contains(string(req.Format), `"memory"`) != personal ||
				strings.Contains(string(req.Format), `"save_note"`) != tc.offer {
				t.Error("incorrect capabilities", string(req.Format))
			}
			if req.Messages[len(req.Messages)-1].Content != tc.text {
				t.Error("modified live utterance")
			}
			if tc.offer {
				for _, name := range []string{"list_tasks", "set_timer", "display_board", "read_text_file", "browser_navigate"} {
					if strings.Contains(string(req.Format), name) || strings.Contains(req.Messages[0].Content, `"name":"`+name+`"`) {
						t.Errorf("unrelated tool %s offered during dictation", name)
					}
				}
				if !strings.Contains(string(req.Format), `"stay_quiet"`) || !strings.Contains(string(req.Format), `"speak"`) {
					t.Error("missing alternatives to saving a note")
				}
			}
			if personal && (len(req.Messages) < 3 || req.Messages[1].Role != "user" || !strings.Contains(req.Messages[1].Content, excerpt)) {
				t.Error("memory must be quoted, separate context")
			}
			if personal {
				guard := req.Messages[len(req.Messages)-2]
				if guard.Role != "system" || !strings.Contains(guard.Content, "stay_quiet") {
					t.Error("missing addressee guidance after recall")
				}
			}
			if tc.offer && len(req.Messages) != 2 {
				t.Error("personal memory leaked into note")
			}
			b, _ := json.Marshal(tc.reply)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
		})
		d := &desktopCall{Client: c, link: &desktopLink{tools: desktopTools{
			Names: []string{"read_text_file", "browser_navigate"}, Files: []string{"清单.txt"},
			Pages: map[string]string{"菜单": "https://example.org/"},
		}}}
		s := Scope{Allow: true, Tasks: true, AutoMemory: tc.allowed}
		if tc.allowed {
			s.Memories = []string{excerpt}
		}
		result, err := d.Plan(context.Background(), Request{ID: "auto", Board: true}, Transcript{Text: tc.text}, s, nil)
		if result.Quiet != strings.Contains(tc.reply, `"stay_quiet"`) {
			t.Fatal("incorrect handling of a turn addressed to another person", result)
		}
		if err != nil || (result.Memory != nil) != tc.choice || (result.Draft != nil) != tc.offer ||
			calls.Load() != 1 || !tc.allowed && strings.Contains(result.Answer, "我会记住") {
			t.Fatal(result, err, calls.Load())
		}
	}
}

func TestSpokenEndingKeepsOriginalMemoryChoice(t *testing.T) {
	for _, tc := range []struct {
		first, repair, want string
	}{
		{"好的，每周三晚上去学游泳，已记下啦！加油哦～", "", "好的，每周三晚上去学游泳，已记下啦！加油哦。"},
		{"以后每周三", "每周三去学游泳。", "每周三去学游泳。"},
		{"以后每周三", "周三去", ""},
	} {
		var calls atomic.Int32
		c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			reply := tc.repair
			if calls.Add(1) == 1 {
				reply = fmt.Sprintf(`{"name":"speak","arguments":{"text":%q,"memory":{"kind":"decision","topic":"游泳"}}}`, tc.first)
			}
			b, _ := json.Marshal(reply)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
		})
		d := &desktopCall{Client: c, link: &desktopLink{}}
		p, err := d.Plan(context.Background(), Request{ID: "decision"}, Transcript{Text: "我决定以后每周三晚上去学游泳。"}, Scope{Allow: true, Tasks: true, AutoMemory: true}, nil)
		if (calls.Load() == 2) != (tc.repair != "") || p.Draft != nil {
			t.Errorf("unexpected action or repair for %q", tc.first)
		}
		if tc.want == "" {
			if err == nil || p.Memory != nil {
				t.Error("incomplete answer offered a memory", p)
			}
		} else if err != nil || p.Answer != tc.want || p.Memory == nil || p.Memory.Kind != "decision" || p.Memory.Topic != "游泳" {
			t.Error("lost original choice", p, err)
		}
	}
}

func TestNoMemoryReceiptPreservesOrdinarySpeech(t *testing.T) {
	for _, a := range []string{"好的，已经帮你忘掉咖啡偏好的记忆了。", "好的，已经忘掉了。", "我以后会记得的。", "我会记得的。", "下次我会记得的。", "以后我会记得。", "我会记住的。", "好的，我记着了。", "我都记在心里了。", "好的，记住了，你喜欢咖啡。"} {
		p := Plan{Answer: a}
		p.NoMemoryReceipt()
		if p.Answer == a {
			t.Error("unverified", a)
		}
	}
	for _, a := range []string{"好的，已经删除了。", "已经删掉了这个计时。", "我已经删除了那个计时。", "已保存了文件。", "我忘掉了钥匙在哪里。", "这个提醒已经删掉了。", "今天可以先列风险。", "记得呀，上次你说咖啡加奶。", "小猫点头说，我记住了。然后跑回家。", "他说我记住了这个故事。", "别担心，我记得你上次说的事。"} {
		p := Plan{Answer: a}
		p.NoMemoryReceipt()
		if p.Answer != a {
			t.Error("unrelated reply lost", a)
		}
	}
}

func TestRejectedMemoryKeepsMainAnswer(t *testing.T) {
	for _, prefix := range []string{"好的，我记下了，", "我记住了，", "我记住了。", "我会记得的！", "好的，我记下了。下次我会记得。", "好的，已为你记下：写报告时习惯先写风险部分。"} {
		const useful = "先列风险能让读者先看到最坏情况。"
		p := Plan{Answer: prefix + useful}
		p.NoMemoryReceipt()
		if p.Answer != useful {
			t.Error(prefix, p.Answer)
		}
	}
}

func TestMemoryAcknowledgementAtEndRequiresReceipt(t *testing.T) {
	for _, tc := range []struct{ answer, want string }{
		{"记住了。", "这次没有更新个人记忆。"},
		{"记着啦！", "这次没有更新个人记忆。"},
		{"，记住了。", "这次没有更新个人记忆。"},
		{"好的，我记着了。", "这次没有更新个人记忆。"},
		{"了解啦，两勺牛奶，记住了。", "了解啦，两勺牛奶。"},
		{"了解啦，两勺牛奶，记住了", "了解啦，两勺牛奶。"},
		{"以后你喝咖啡就加燕麦奶，我记住了。", "以后你喝咖啡就加燕麦奶。"},
		{"两勺牛奶。记住啦！", "两勺牛奶。"},
		{"好的，每周三晚上去学游泳，已记下啦！加油哦。", "好的，每周三晚上去学游泳。加油哦。"},
		{"好的，每周三晚上去学游泳，记住了！加油哦。", "好的，每周三晚上去学游泳。加油哦。"},
		{"好的，我来帮你记下来。", "这次没有更新个人记忆。"},
		{"听完他的话，小猫说，我记住了。", "听完他的话，小猫说，我记住了。"},
		{"配方很简单，你记住了吗？", "配方很简单，你记住了吗？"},
		{"配方很简单，记住了就能做。", "配方很简单，记住了就能做。"},
	} {
		p := Plan{Answer: tc.answer}
		p.NoMemoryReceipt()
		if p.Answer != tc.want {
			t.Errorf("%q became %q, want %q", tc.answer, p.Answer, tc.want)
		}
	}
}

func TestRejectedForgetDoesNotConfirmDeletion(t *testing.T) {
	p, err := (step{Arguments: json.RawMessage(`{"text":"好的，已经把咖啡偏好的记忆忘掉了。","memory":{"kind":"forget","topic":"咖啡偏好"}}`)}).speech()
	if err != nil {
		t.Fatal(err)
	}
	p.NoMemoryReceipt()
	if p.Memory != nil || p.Answer != "这次没有删除个人记忆。" {
		t.Fatal(p)
	}
}

func TestSpokenPromiseCannotScheduleOrAcknowledgeANote(t *testing.T) {
	for _, tc := range []struct {
		input, answer, want string
	}{
		{"请在我挂断后保存一条笔记，内容是周末买一个番茄和一个鸡蛋。", "好的，等你挂断后我就帮你保存这条笔记。", noteRetry},
		{"把周末散步写进笔记。", "这条笔记已安排，挂断后保存。", noteRetry},
		{"小婷，帮我保存笔记，内容是周末散步。", "好。", noteRetry},
		{"小婷，帮我记笔记用什么软件好。", "可以用备忘录。", "可以用备忘录。"},
		{"帮我记笔记的方法有哪些。", "可以先列要点。", "可以先列要点。"},
		{"帮我记笔记好吗。", "好，记什么内容？", "好，记什么内容？"},
		{"你能保存笔记吗？", "我可以帮你保存笔记。", "我可以帮你保存笔记。"},
		{"怎么做笔记更高效？", "先写结论，再列要点。", "先写结论，再列要点。"},
		{"不要保存笔记，内容是周末散步。", "好的，先不记。", "好的，先不记。"},
	} {
		client := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			action, _ := json.Marshal(map[string]any{"name": "speak", "arguments": map[string]string{"text": tc.answer}})
			body, _ := json.Marshal(string(action))
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", body)
		})
		d := &desktopCall{Client: client, link: &desktopLink{}}
		out, err := d.Plan(context.Background(), Request{ID: "dictation"}, Transcript{Text: tc.input}, Scope{Allow: true, Tasks: true, AutoMemory: true}, nil)
		if err != nil || out.Draft != nil || out.Memory != nil || out.Answer != tc.want {
			t.Errorf("%s got %+v %v", tc.input, out, err)
		}
	}
}
