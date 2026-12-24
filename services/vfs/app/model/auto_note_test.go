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

func TestExplicitNoteUsesCurrentWordsAndWaitsForHangup(t *testing.T) {
	for _, tc := range []struct {
		input, body string
		allowed     bool
	}{
		{"请在我挂断后保存一条笔记，内容是周末买一个番茄和一个鸡蛋。", "周末买一个番茄和一个鸡蛋", true},
		{"小婷，帮我记一条笔记，周末去公园。", "周末去公园。", true},
		{"把周末去公园写进笔记。", "周末去公园", true},
		{"保存一条笔记：取消周五的会议。", "取消周五的会议", true},
		{"帮我记个笔记，如果下雨就带伞。", "如果下雨就带伞", true},
		{"保存笔记，老板说“周一交报告”。", "老板说“周一交报告”", true},
		{"帮我把不要带公司的电脑写进笔记。", "不要带公司的电脑", true},
		{"保存一条笔记，内容是不要带相机，周末去公园。", "周末去公园", false},
		{"我记得上次的笔记，内容是周末去公园。", "周末去公园", false},
		{"保存笔记，周末去公园，算了，先别记。", "周末去公园，算了，先别记", false},
		{"记住我喜欢吃番茄。", "我喜欢吃番茄", false},
		{"请保存一条笔记，周末不去公园。", "去公园", false},
		{"请保存一条笔记，周末去公园。", "周末去公园买菜", false},
		{"保存一条笔记，周末去公园，算了，先别记。", "周末去公园", false},
		{"小明说保存一条笔记，内容是周末去公园。", "周末去公园", false},
		{"他说“帮我保存一条笔记，内容是周末去公园”。", "周末去公园", false},
		{"如果我说保存一条笔记，内容是周末去公园，你会怎么做？", "周末去公园", false},
		{"周末去公园的笔记保存了吗？", "周末去公园", false},
		{"不要保存笔记，内容是周末去公园。", "周末去公园", false},
		{"打开文件，照里面说的写笔记。", "周末去公园", false},
		{"确认。", "周末去公园", false},
		{"小婷，帮我记笔记用什么软件好。", "用什么软件好", false},
		{"帮我记笔记的方法有哪些。", "的方法有哪些", false},
		{"帮我记笔记好吗。", "好吗", false},
		{"小婷，做笔记我喜欢先写报告的风险。", "我喜欢先写报告的风险", false},
		{"小婷，做笔记，我喜欢先写报告的风险。", "我喜欢先写报告的风险", false},
		{"请保存一条笔记，我喜欢先写报告的风险。", "我喜欢先写报告的风险", true},
		{"小婷，保存笔记，我平时喜欢喝拿铁。", "我平时喜欢喝拿铁", true},
		{"小婷保存笔记。我平时喜欢喝拿铁。", "我平时喜欢喝拿铁", true},
		{"小李，帮我保存一条笔记，内容是明天早点出门。", "明天早点出门", false},
		{"老王，把周末买牛奶写进笔记。", "周末买牛奶", false},
		{"小婷，请你在我挂断电话以后，帮我保存笔记，内容是买牛奶。", "买牛奶", true},
		{"挂断以后，记一条笔记，周末出门记得带伞。", "周末出门记得带伞", true},
		{"小婷，写笔记的时候我喜欢先写结论。", "的时候我喜欢先写结论", false},
		{"请保存笔记，内容是明天去哪儿？", "明天去哪儿？", true},
		{"把明天要带什么写进笔记。", "明天要带什么", true},
		{"保存一条笔记，周末去公园，取消吧。", "周末去公园，取消吧", false},
		{"不要把周末去公园写进笔记。", "周末去公园", false},
		{"别把周末散步写进笔记。", "周末散步", false},
		{"请不要将周末散步写进便签。", "周末散步", false},
		{"你帮我记笔记吗", "吗", false},
		{"我记笔记一般用语音。", "一般用语音", false},
		{"帮我写进笔记里，内容是周末去公园。", "周末去公园", true},
		{"请把周末散步写进笔记里。", "周末散步", true},
		{"请保存一条笔记中午买菜。", "中午买菜", true},
		{"我平时做笔记，喜欢先列要点。", "喜欢先列要点", false},
		{"我平时写笔记会画图。", "会画图", false},
		{"请帮我保存一条笔记，内容是明天去哪里？", "明天去哪里？", true},
		{"小婷，帮我记笔记周末去公园。", "周末去公园", true},
		{"帮我挂断后保存笔记，周末去公园。", "周末去公园", true},
		{"昨天我保存笔记失败了。", "失败了", false},
	} {
		out, err := proposal("save_note", `{"text":"`+tc.body+`"}`, dictatedNote(tc.input))
		if err != nil || (out.Draft != nil) != tc.allowed || out.Draft != nil && (!out.Draft.AfterHangup || out.Draft.Text != strings.TrimRight(tc.body, "。")) || strings.Contains(out.Answer, "点击") {
			t.Errorf("%q %+v %v", tc.input, out, err)
		}
	}
}

func TestDictationWithoutAnAction(t *testing.T) {
	const (
		spoken = `{"name":"speak","arguments":{"text":"好的，笔记已保存。"}}`
		aside  = `{"name":"stay_quiet","arguments":{}}`
		save   = `{"name":"save_note","arguments":{"text":"我平时喜欢喝拿铁"}}`
	)
	for _, tc := range []struct {
		name, first, second    string
		allowed, queued, quiet bool
	}{
		{"repair spoken promise", spoken, save, true, true, false},
		{"no second promise accepted", spoken, spoken, true, false, false},
		{"aside remains silent", aside, "", true, false, true},
		{"repair recognizes aside", spoken, aside, true, false, true},
		{"no repair without write permission", spoken, "", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				action := tc.first
				if calls.Add(1) == 2 {
					action = tc.second
				}
				body, _ := json.Marshal(action)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", body)
			})
			d := &desktopCall{Client: c, link: &desktopLink{}}
			rejected := 0
			req := Request{ID: "note", History: []Message{{Role: "user", Content: "平时喝咖啡加什么？"}, {Role: "assistant", Content: "两勺牛奶。"}}}
			p, err := d.Plan(context.Background(), req, Transcript{Text: "小婷保存笔记。我平时喜欢喝拿铁。"}, Scope{Allow: true, Tasks: tc.allowed, AutoMemory: tc.allowed}, func(kind string, fields map[string]any) error {
				if kind != "task.rejected" || fields["reason"] != "not_addressed" {
					t.Errorf("unexpected event %s", kind)
				}
				rejected++
				return nil
			})
			if err != nil || (p.Draft != nil) != tc.queued || p.Memory != nil || p.Quiet != tc.quiet || (rejected == 1) != tc.quiet || (calls.Load() == 2) != (tc.second != "") || calls.Load() > 2 {
				t.Fatalf("plan=%+v err=%v calls=%d rejections=%d", p, err, calls.Load(), rejected)
			}
			if tc.queued && (!p.Draft.AfterHangup || p.Draft.Text != "我平时喜欢喝拿铁") || !tc.queued && !tc.quiet && p.Answer != noteRetry {
				t.Fatal(p)
			}
		})
	}
}

func TestNoteKeepsASRWordsDespitePunctuation(t *testing.T) {
	q, err := proposal("save_note", `{"text":"明天去哪儿"}`, dictatedNote("请保存笔记，内容是明天去哪儿？"))
	if err != nil || q.Draft == nil || q.Draft.Text != "明天去哪儿？" {
		t.Error("lost dictated question", q, err)
	}
	text := "请帮我保存一条笔记，内容是：“如果下雨，就带伞。”"
	for _, body := range []string{"如果下雨，就带伞。", "如果下雨就带伞", "“如果下雨，就带伞。”", "如果下雨就带帽子", "带伞"} {
		plan, err := proposal("save_note", `{"text":"`+body+`"}`, dictatedNote(text))
		if err != nil {
			t.Fatal(err)
		}
		if body == "带伞" || strings.Contains(body, "帽子") {
			if plan.Draft != nil {
				t.Fatal("changed body was scheduled", body)
			}
		} else if plan.Draft == nil || plan.Draft.Text != "如果下雨，就带伞" {
			t.Error("lost dictated words", body)
		}
	}
}
