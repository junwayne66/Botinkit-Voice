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
	"vfs.local/server/app/harness/tasks"
)

func TestReadRequiresCurrentSource(t *testing.T) {
	for _, tc := range []struct {
		question, name, args string
		permit               bool
	}{
		{"请问，太阳从哪边升起？", "read_text_file", `{"path":"计划.txt"}`, false},
		{"帮我查查太阳几点升起。", "read_text_file", `{"path":"计划.txt"}`, false},
		{"帮我查一下计划生育政策。", "read_text_file", `{"path":"计划.txt"}`, false},
		{"能不能看看计划？", "read_text_file", `{"path":"计划.txt"}`, true},
		{"不能读计划。", "read_text_file", `{"path":"计划.txt"}`, false},
		{"请帮忙看看计划文件。", "read_text_file", `{"path":"计划.txt"}`, true},
		{"看看计划，去哪个馆？", "read_text_file", `{"path":"计划.txt"}`, true},
		{"看看计划，去哪个馆？", "read_text_file", `{"path":"预算.csv"}`, false},
		{"别再读计划文件了，直接回答吧。", "read_text_file", `{"path":"计划.txt"}`, false},
		{"不要打开链接。", "browser_navigate", `{"url":"https://example.org/"}`, false},
		{"看看计划，去哪个馆？", "browser_navigate", `{"url":"https://example.org/"}`, false},
		{"看看计划，打开里面的链接，先别保存。", "browser_navigate", `{"url":"https://example.org/"}`, true},
		{"资料和文件的区别是什么？", "list_directory", `{}`, false},
		{"列一下共享目录里的文件。", "list_directory", `{}`, true},
	} {
		t.Run(tc.question+tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				text := `{"name":"speak","arguments":{"text":"回答完了。"}}`
				if calls.Add(1) == 1 {
					text = fmt.Sprintf(`{"name":%q,"arguments":%s}`, tc.name, tc.args)
				} else if !tc.permit && strings.Contains(string(body), `"role":"tool"`) {
					t.Error("denied read produced a tool result")
				}
				b, _ := json.Marshal(text)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
			})
			d := &desktopCall{Client: c, link: &desktopLink{tools: desktopTools{Names: []string{"list_directory", "read_text_file", "browser_navigate"}, Files: []string{"计划.txt", "预算.csv"}, Pages: map[string]string{"展览": "https://example.org/"}}}}
			reads := 0
			scope := Scope{Allow: true, Tasks: true, Read: func(context.Context, string, string, string) (string, error) {
				reads++
				return "公开事实。", nil
			}}
			in := Request{ID: "test", History: []Message{{Role: "user", Content: "打开链接，读一下预算文件，看看共享目录。"}}}
			p, err := d.Plan(context.Background(), in, Transcript{Text: tc.question}, scope, nil)
			if err != nil || p.Answer != "回答完了。" || calls.Load() != 2 || (reads == 1) != tc.permit || reads > 1 {
				t.Fatalf("err=%v plan=%+v calls=%d reads=%d", err, p, calls.Load(), reads)
			}
		})
	}
}

func TestTaskStatusOwnsSpeech(t *testing.T) {
	for _, tc := range []struct{ kind, state, want string }{
		{"save_note", "cancelled", "笔记已取消，未保存。"},
		{"save_note", "done", "笔记已保存。"},
		{"save_note", "failed", "笔记保存失败。"},
		{"save_note", "interrupted", "笔记任务已中断。"},
		{"save_note", "waiting", "笔记等待挂断后保存。"},
		{"save_note", "running", "笔记正在保存。"},
		{"set_timer", "scheduled", "计时已安排。"},
		{"set_timer", "done", "计时已结束。"},
		{"set_timer", "cancelled", "计时已取消。"},
		{"save_note", "future", "暂时无法确认任务结果。"},
	} {
		t.Run(tc.kind+"/"+tc.state, func(t *testing.T) {
			var calls atomic.Int32
			c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				text := `{"name":"list_tasks","arguments":{}}`
				if calls.Add(1) > 1 {
					text = `{"name":"speak","arguments":{"text":"笔记已经保存成功。"}}`
				}
				b, _ := json.Marshal(text)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
			})
			d := &desktopCall{Client: c, link: &desktopLink{}}
			scope := Scope{Allow: true, Tasks: true, Recent: func() []tasks.Status { return []tasks.Status{{ID: "private", Kind: tc.kind, State: tc.state}} }}
			listed := 0
			p, err := d.Plan(context.Background(), Request{ID: "test"}, Transcript{Text: "请说说最近的任务进度。"}, scope, func(name string, data map[string]any) error {
				if name == "task.listed" && data["count"] == 1 && len(data) == 1 {
					listed++
				}
				return nil
			})
			if err != nil || p.Answer != tc.want || calls.Load() != 1 || listed != 1 {
				t.Fatalf("got=%+v err=%v calls=%d listed=%d", p, err, calls.Load(), listed)
			}
		})
	}
}

func TestReadSourcesAndLedgerOrder(t *testing.T) {
	d := desktopTools{Files: []string{"半日游.txt", "计划.txt", "预算.csv", "计划明细.txt", "行李单.csv", "行李单旧版.csv"}}
	read := func(text, path string) bool {
		b, _ := json.Marshal(map[string]string{"path": path})
		return d.requested(text, "read_text_file", b)
	}
	const trip = "先别保存，看看爸写的半日游，打开里面的展览链接。"
	if !read(trip, "半日游.txt") || !d.requested(trip, "browser_navigate", json.RawMessage(`{"url":"https://example.org/"}`)) {
		t.Error("declining a write must not block file or browser lookup")
	}
	for _, name := range []string{"计划.txt", "预算.csv"} {
		if !read("分别查一下计划和预算。", name) {
			t.Error("missing explicit target", name)
		}
	}
	if read("怎么看文件和资料的区别？", "预算.csv") || read("请看计划文件。", "计划明细.txt") || read("读一下行李单。", "行李单旧版.csv") {
		t.Error("incidental or ambiguous source")
	}
	if !read("别读预算，看看计划。", "计划.txt") || read("别读预算，看看计划。", "预算.csv") || read("看看计划明细。", "计划.txt") || !read("看看计划明细。", "计划明细.txt") {
		t.Error("selection must follow the named target in the right clause")
	}
	d.Pages = map[string]string{"展览": "https://example.org/a", "购物": "https://example.org/b"}
	tripRequest := "先别查看预算，看看爸写的半日游，打开里面的展览链接。"
	if !read(tripRequest, "半日游.txt") || !d.requested(tripRequest, "browser_navigate", json.RawMessage(`{"url":"https://example.org/a"}`)) || d.requested(tripRequest, "browser_navigate", json.RawMessage(`{"url":"https://example.org/b"}`)) {
		t.Error("single requested bookmark")
	}
	if read("帮我查一下预算，算了别看了。", "预算.csv") || read("小婷，帮我看看文件和资料的区别是什么？", "预算.csv") {
		t.Error("revocation or generic explanation")
	}
	for _, req := range []string{"不用查那么多，看看预算就行。", "别查那些没用的，帮我看看预算。", "我不想看他写的那份，帮我查一下预算。"} {
		if !read(req, "预算.csv") || read(req, "计划.txt") {
			t.Error("lost current named request", req)
		}
	}
	for _, req := range []string{"帮我查一下预算，算了别查了，看看计划吧。", "帮我查预算和计划，别看了。"} {
		if read(req, "预算.csv") || read(req, "计划.txt") != strings.HasSuffix(req, "计划吧。") {
			t.Error("revocation crossed an independent source", req)
		}
	}
	for _, q := range []string{"帮我看看文件，算了，看看计划吧。", "帮我看看文件，不用了，看看计划吧。", "看看文件，别查了，看看计划吧。"} {
		if !read(q, "计划.txt") || read(q, "预算.csv") {
			t.Error("withdrawing a generic read must not cancel a later named request", q)
		}
	}
	items := []tasks.Status{{ID: "sensitive", Kind: "save_note", State: "cancelled"}, {Kind: "set_timer", State: "done"}, {Kind: "save_note", State: "done"}}
	got := taskReceipt(items)
	if !strings.Contains(got, "笔记已取消") || !strings.Contains(got, "计时已结束") || strings.Contains(got, "已保存") || strings.Contains(got, "sensitive") {
		t.Fatal("wrong or private status", got)
	}
	if taskReceipt(nil) != "没有查到任务记录。" {
		t.Error("empty list")
	}
}

func TestReadMatchesSourceNotTopicPrefix(t *testing.T) {
	d := desktopTools{Files: []string{"行李单.csv"}}
	args := json.RawMessage(`{"path":"行李单.csv"}`)
	for _, question := range []string{"帮我查一下行李箱能带多重。", "请查看行李限重。", "不用读行李单。", "不能查看行李单。"} {
		if d.requested(question, "read_text_file", args) {
			t.Errorf("unexpected access for %q", question)
		}
	}
	for _, req := range []string{"能看看行李单吗？", "可以看看行李单吗？", "麻烦看看行李单。", "帮忙看看行李单里有什么。", "请帮忙核对行李单。"} {
		if !d.requested(req, "read_text_file", args) {
			t.Errorf("lost named request %q", req)
		}
	}
}

func TestSharedDocumentRequestAllowsTranslatedFilename(t *testing.T) {
	d := desktopTools{Files: []string{"list.txt", "slow.txt", "absent.txt"}}
	for _, tc := range []struct{ question, file string }{
		{"请先帮我看看清单。", "list.txt"},
		{"请帮我看看另一份文件。", "absent.txt"},
		{"帮我查一下慢速文件。", "slow.txt"},
	} {
		if !d.requested(tc.question, "read_text_file", json.RawMessage(`{"path":"`+tc.file+`"}`)) {
			t.Errorf("blocked an explicit document request: %s", tc.question)
		}
	}
}

func TestDirectDirectoryAndContentRequests(t *testing.T) {
	d := desktopTools{Files: []string{"list.txt"}, Pages: map[string]string{"展览": "https://example.org/", "交通": "https://example.org/b"}}
	for _, tc := range []struct {
		q    string
		want bool
	}{
		{"共享目录里有什么？", true},
		{"目录里都有哪些文件？", true},
		{"你有哪些文件？", true},
		{"别查目录里有什么。", false},
		{"目录是什么？", false},
		{"目录和文件有什么区别？", false},
	} {
		if d.requested(tc.q, "list_directory", json.RawMessage(`{}`)) != tc.want {
			t.Error(tc.q)
		}
	}
	for _, tc := range []struct {
		q    string
		want bool
	}{
		{"帮我看看文件内容。", true},
		{"请读一下资料正文。", true},
		{"帮我看看清单，算了。", false},
		{"帮我看看文件，不用了。", false},
		{"帮我看看文件和资料的区别。", false},
		{"帮我查一下什么是共享文件。", false},
		{"帮我看看文件内容是什么意思？", false},
	} {
		if d.requested(tc.q, "read_text_file", json.RawMessage(`{"path":"list.txt"}`)) != tc.want {
			t.Error(tc.q)
		}
	}
	if d.requested("打开链接，不要打开“展览”网页。", "browser_navigate", json.RawMessage(`{"url":"https://example.org/"}`)) {
		t.Error("opened withdrawn bookmark")
	}
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"请打开展览。", true},
		{"打开《展览》。", true},
		{"标题是《请打开展览》。", false},
		{"看看展览。", false},
		{"打开交通。", false},
		{"打开交通展览。", false},
		{"请打开展览文件。", false},
		{"我不想让你打开展览。", false},
		{"我不让你打开展览网页。", false},
		{"不叫你打开展览。", false},
		{"甭帮我打开展览。", false},
		{"请打开网页，先不要了，不打开展览。", false},
		{"我没叫你打开展览网页。", false},
		{"你可不可以帮我打开展览网页？", true},
		{"不能帮我打开展览网页。", false},
		{"能不能别帮我打开展览网页？", false},
		{"不要你打开展览。", false},
		{"我没让你打开展览网页。", false},
		{"不用麻烦你再帮我打开展览网页。", false},
		{"请打开网页，算了不用你打开了。", false},
		{"你能不能帮我打开展览网页？", true},
		{"她说“打开展览”。", false},
		{"打开展览，算了。", false},
		{"打开展览网页，不要了。", false},
		{"打开展览网页，算了算了。", false},
		{"打开展览网页，那就不用了吧，谢谢。", false},
		{"打开展览网页，别了。", false},
		{"我不知道密码，帮我打开展览网页。", true},
		{"打开交通网页，算了，还是请打开展览网页。", true},
		{"打开展览网页，别读文件。", true},
		{"请打开网页，不要打开展览。", false},
	} {
		if d.requested(tc.text, "browser_navigate", json.RawMessage(`{"url":"https://example.org/"}`)) != tc.want {
			t.Error(tc.text)
		}
	}
}

func TestRedirectSpeechEndsBeforePlayback(t *testing.T) {
	const whole = "小猫用树枝把小鸭子拉上岸，两个小伙伴一起回了家。"
	for _, tc := range []struct {
		key, answer, finish, want string
		total                     int32
	}{
		{"complete", whole, "stop", whole, 1},
		{"dangling quote", "小猫救了小鸭子。小鸭子开心地说：", "stop", whole, 2},
		{"truncated speech", "丢弃的残片", "length", whole, 2},
	} {
		t.Run(tc.key, func(t *testing.T) {
			var calls atomic.Int32
			c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				var req map[string]any
				if json.NewDecoder(r.Body).Decode(&req) != nil {
					t.Error("invalid body")
					return
				}
				raw, _ := json.Marshal(req["response_format"])
				text, finish := whole, "stop"
				if calls.Add(1) == 1 {
					if !strings.Contains(string(raw), "speak") || strings.Contains(string(raw), "read_text_file") || strings.Contains(string(raw), "save_note") || strings.Contains(string(raw), "stay_quiet") {
						t.Error("alternative recognition exposed actions")
					}
					finish = tc.finish
					text = fmt.Sprintf(`{"name":"speak","arguments":{"text":%q}}`, tc.answer)
					if finish == "length" {
						text = strings.TrimSuffix(text, `"}}`)
					}
				} else if req["tools"] != nil || req["response_format"] != nil {
					t.Error("speech repair may not request actions")
				} else {
					context, _ := json.Marshal(req["messages"])
					if !strings.Contains(string(context), "讲个长一点的故事") || !strings.Contains(string(context), "换成讲小猫") || strings.Contains(string(context), "丢弃的残片") {
						t.Error("speech repair lost the task or included a truncated fragment")
					}
				}
				b, _ := json.Marshal(text)
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", b, finish)
			})
			d := &desktopCall{Client: c, link: &desktopLink{tools: desktopTools{Names: []string{"read_text_file"}, Files: []string{"计划.txt"}}}}
			plan, err := d.Plan(context.Background(), Request{ID: "redirect", History: []Message{{Role: "user", Content: "讲个长一点的故事。"}}}, Transcript{Text: "换成蒋小猫。", Alternative: "换成讲小猫"}, Scope{RepairOnly: true}, nil)
			if err != nil || plan.Answer != tc.want || plan.Draft != nil || calls.Load() != tc.total {
				t.Fatalf("answer=%q calls=%d err=%v", plan.Answer, calls.Load(), err)
			}
		})
	}
}

func TestBrowserReceiptBelongsToThisTurn(t *testing.T) {
	const (
		page   = "https://example.org/guide"
		nav    = `{"name":"browser_navigate","arguments":{"url":"https://example.org/guide"}}`
		opened = `{"name":"speak","arguments":{"text":"好的，网页已经打开了。"}}`
		query  = "呃，打开How to Learn的研学指南网，网页看看怎么报名。"
	)
	for _, tc := range []struct {
		key, request string
		steps        []string
		failRead     bool
		reads        int
		success      bool
	}{
		{"repeated syllable", query, []string{nav, opened}, false, 1, true},
		{"withdrawal", "请打开网页，算了算了。", []string{nav, opened}, false, 0, false},
		{"withdrawal without verb", "请打开网页，不要了。", []string{nav, opened}, false, 0, false},
		{"full bookmark", "请打开 How to Learn 的研学指南。", []string{nav, opened}, false, 1, true},
		{"ASR title punctuation", "请打开《How to Learn》的研学指南。", []string{nav, opened}, false, 1, true},
		{"revoked", query + "算了别打开了。", []string{nav, opened}, false, 0, false},
		{"negated", "别打开研学指南网页。", []string{nav, opened}, false, 0, false},
		{"quoted", "她说“请打开网页”。", []string{nav, opened}, false, 0, false},
		{"wrong target", query, []string{`{"name":"browser_navigate","arguments":{"url":"https://example.org/other"}}`, opened}, false, 0, false},
		{"direct claim", "请打开网页。", []string{opened, opened}, false, 0, false},
		{"promise without navigating", "请打开网页。", []string{`{"name":"speak","arguments":{"text":"好的，我来帮你看看网页。"}}`, nav, opened}, false, 1, true},
		{"promise without reading", "小婷，请读一下计划里的安排。", []string{`{"name":"speak","arguments":{"text":"好的，我来帮你看看计划。"}}`, `{"name":"read_text_file","arguments":{"path":"计划.txt"}}`, `{"name":"speak","arguments":{"text":"读到的是公开内容。"}}`}, false, 1, false},
		{"title before punctuation", "帮我读一下计划。", []string{`{"name":"speak","arguments":{"text":"我来帮你看看。"}}`, `{"name":"read_text_file","arguments":{"path":"计划.txt"}}`, `{"name":"speak","arguments":{"text":"读到的是公开内容。"}}`}, false, 1, false},
		{"retry with receipt", "请打开网页。", []string{opened, nav, opened}, false, 1, true},
		{"unrelated file receipt", "请读一下计划，打开网页。", []string{`{"name":"read_text_file","arguments":{"path":"计划.txt"}}`, opened, opened}, false, 1, false},
		{"multi-source recovery", "请读一下计划，再打开网页。", []string{`{"name":"read_text_file","arguments":{"path":"计划.txt"}}`, opened, nav, opened}, false, 2, true},
		{"spoken claim", "看看网站。", []string{`{"name":"speak","arguments":{"text":"已经为你点开好了。"}}`, opened}, false, 0, false},
		{"failure", "请打开网页。", []string{nav}, true, 1, false},
		{"prior evidence does not certify a new opening", "今天聊点什么？", []string{opened}, false, 0, false},
		{"title only, no file read", "读一下计划。", []string{`{"name":"speak","arguments":{"text":"我已经查阅了计划，要求带护照。"}}`, `{"name":"speak","arguments":{"text":"我已经查阅了计划，要求带护照。"}}`}, false, 0, false},
		{"title only, after denial", "别读计划。", []string{`{"name":"read_text_file","arguments":{"path":"计划.txt"}}`, `{"name":"speak","arguments":{"text":"已读取计划，限重二十三公斤。"}}`}, false, 0, false},
		{"title only, no browser", "打开研学指南。", []string{`{"name":"speak","arguments":{"text":"已经打开研学指南了。"}}`}, false, 0, false},
		{"short title cannot grant a read", "打开研学指南。", []string{nav, opened}, false, 0, false},
		{"short title with no receipt", "打开研学指南。", []string{`{"name":"speak","arguments":{"text":"已经打开了。"}}`}, false, 0, false},
		{"short title narrows the page", "打开研学指南网页。", []string{`{"name":"browser_navigate","arguments":{"url":"https://example.org/other"}}`, `{"name":"speak","arguments":{"text":"已经打开了。"}}`}, false, 0, false},
		{"right shortened target", "打开研学指南网页。", []string{nav, `{"name":"speak","arguments":{"text":"已经打开了。"}}`}, false, 1, true},
		{"two reads joined by then", "读一下计划，然后打开网页。", []string{`{"name":"read_text_file","arguments":{"path":"计划.txt"}}`, nav, opened}, false, 2, true},
		{"claim names a different short title", "请打开交通网页。", []string{`{"name":"browser_navigate","arguments":{"url":"https://example.org/other"}}`, `{"name":"speak","arguments":{"text":"已经打开研学指南了。"}}`}, false, 1, false},
		{"different named file", "读一下计划。", []string{`{"name":"read_text_file","arguments":{"path":"计划.txt"}}`, `{"name":"speak","arguments":{"text":"我已经读取了计划和行李单。"}}`}, false, 1, false},
		{"earlier action cannot certify reopening", "再聊聊之前的行程。", []string{`{"name":"speak","arguments":{"text":"之前那份我已经重新打开了。"}}`}, false, 0, false},
		{"wrong named page", "请打开网页。", []string{nav, `{"name":"speak","arguments":{"text":"已经打开交通网页了。"}}`}, false, 1, false},
		{"false file read", "今天聊点什么？", []string{`{"name":"speak","arguments":{"text":"我已经读取了文件。"}}`}, false, 0, false},
		{"board", "请展示摘要。", []string{`{"name":"display_board","arguments":{"speech":"请看。","markdown":"网页已打开。"}}`}, false, 0, false},
		{"unverified rephrase", "讲个故事。", []string{`{"name":"speak","arguments":{"text":"后来"}}`, "我已经帮你打开网页了。"}, false, 0, false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			var turns atomic.Int32
			client := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				i := int(turns.Add(1)) - 1
				if i >= len(tc.steps) {
					t.Errorf("unexpected model step %d", i)
					return
				}
				b, _ := json.Marshal(tc.steps[i])
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
			})
			d := &desktopCall{Client: client, link: &desktopLink{tools: desktopTools{Names: []string{"browser_navigate", "read_text_file"}, Files: []string{"计划.txt", "行李单.txt"}, Pages: map[string]string{"How To Learn · 研学指南": page, "交通": "https://example.org/other"}}}}
			reads := 0
			sc := Scope{Allow: true, Tasks: true, Evidence: []string{"browser_navigate: prior lookup"}, Read: func(_ context.Context, _, name, args string) (string, error) {
				reads++
				want := page
				if tc.key == "claim names a different short title" {
					want = "https://example.org/other"
				}
				if name == "browser_navigate" && !strings.Contains(args, want) {
					t.Error("wrong bookmark")
				}
				if tc.failRead {
					return "", fmt.Errorf("fixture failure")
				}
				return "公开内容", nil
			}}
			p, err := d.Plan(context.Background(), Request{ID: "test", Board: true}, Transcript{Text: tc.request}, sc, func(string, schema) error { t.Error("unverified board"); return nil })
			claimed := strings.Contains(p.Answer, "已经") || strings.Contains(p.Answer, "已打开") || strings.Contains(p.Answer, "已读取")
			if err != nil || p.Answer == "" || strings.Contains(p.Answer, "我来帮你") || reads != tc.reads || claimed != tc.success || p.Quiet || p.Draft != nil {
				t.Fatalf("got plan=%+v reads=%d error=%v", p, reads, err)
			}
		})
	}
}

func TestToolReceiptsKeepClarificationsAndEarlierResults(t *testing.T) {
	const planFile = `{"name":"read_text_file","arguments":{"path":"计划.txt"}}`
	const partial = "计划里要求带护照。网页我还没打开，需要指定书签。"
	const previous = "我之前已经浏览过官网，限重二十三公斤。"
	for _, tc := range []struct {
		question, answer string
		read             bool
	}{
		{"读一下计划，再打开网页看看报名。", partial, true},
		{"上一次查到的限重是多少？", previous, false},
		{"上次报名网页说什么？", "上次已经打开报名网页，带护照就可以。", false},
		{"再写一段独白。", "我已经打开了房门，桌上有份清单。", false},
		{"先看看有没有灵感，讲个故事。", "我已经打开了房门，走进了森林。", false},
		{"用第一人称讲故事。", "我打开了房门，走进了森林。", false},
		{"用第一人称讲故事。", "我已经打开了房门，走进了森林。", false},
		{"用第一人称讲故事，从打开房门开始。", "我已经打开了房门，走进了森林。", false},
		{"先打开房门，然后讲个故事。", "我已经打开了房门，走进了森林。", false},
		{"打开房门，开始讲故事。", "我已经打开了房门，走进了森林。", false},
		{"请进入森林，开始讲故事。", "我已经进入了森林。", false},
		{"给我写一句独白。", "我已经读取了那封信。", false},
		{"给我讲个故事。", "小熊打开了房门，走进了森林。", false},
		{"怎么查资料？", "需要我帮你打开网页吗？", false},
	} {
		var calls atomic.Int32
		c := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			out := fmt.Sprintf(`{"name":"speak","arguments":{"text":%q}}`, tc.answer)
			if calls.Add(1) == 1 && tc.read {
				out = planFile
			}
			b, _ := json.Marshal(out)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
		})
		d := &desktopCall{Client: c, link: &desktopLink{tools: desktopTools{Names: []string{"browser_navigate", "read_text_file"}, Files: []string{"计划.txt"}, Pages: map[string]string{"报名": "https://example.org/signup"}}}}
		sc := Scope{Allow: true, Evidence: []string{`browser_navigate:{"url":"https://example.org/signup"} → 带护照`}, Read: func(context.Context, string, string, string) (string, error) { return "带护照", nil }}
		out, err := d.Plan(context.Background(), Request{}, Transcript{Text: tc.question}, sc, nil)
		if err != nil || out.Answer != tc.answer || calls.Load() > 2 {
			t.Fatal(tc.question, out, err)
		}
	}
}

func TestImplicitPageClaimUsesTheNamedRequest(t *testing.T) {
	const guide = "https://example.org/guide"
	const other = "https://example.org/other"
	catalog := desktopTools{Pages: map[string]string{"How To Learn · 研学指南": guide, "交通": other}}
	urls := func(url string) []string { return []string{`browser_navigate:{"url":"` + url + `"}`} }
	for _, tt := range []struct {
		url string
		ok  bool
	}{{guide, true}, {other, false}} {
		_, pages := catalog.sources("请打开研学指南网页。")
		r := readReceipts{catalog: catalog, current: urls(tt.url), previous: urls(guide), requestedPages: pages, askedToRead: true, openRequested: true}
		if (r.missing("已经打开了。") == "") != tt.ok {
			t.Errorf("receipt for %s does not match expected attribution", tt.url)
		}
	}
}
