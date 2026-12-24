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

const googleSearch = `{"engine":"google","query":"西红柿炒鸡蛋"}`
const searchSpeech = "打开浏览器，谷歌搜索“西红柿炒鸡蛋”。"

func TestPublicSearchScope(t *testing.T) {
	tools := desktopTools{Names: []string{"browser_search", "browser_navigate"}, Pages: map[string]string{"菜谱": "https://example.org/"}}
	for _, tc := range []struct {
		text, args string
		allowed    bool
	}{
		{searchSpeech, googleSearch, true},
		{"小婷，帮我用 Google 搜一下西红柿炒鸡蛋。", googleSearch, true},
		{"请在谷歌上搜索西红柿炒鸡蛋的做法。", `{"engine":"google","query":"西红柿炒鸡蛋的做法"}`, true},
		{"请在谷歌上搜索西红柿炒鸡蛋的做法。", googleSearch, false},
		{"谷歌搜索西红柿炒鸡蛋，不加糖。", googleSearch, false},
		{"谷歌搜索西红柿炒鸡蛋", `{"engine":"google","query":"西"}`, false},
		{"搜索西红柿炒鸡蛋，用谷歌。", googleSearch, true},
		{"搜索西红柿炒鸡蛋，用谷歌搜。", googleSearch, true},
		{"搜索西红柿炒鸡蛋，用谷歌吗？", googleSearch, true},
		{"请用浏览器搜索西红柿炒鸡蛋，用什么油最好？", `{"engine":"360","query":"西红柿炒鸡蛋，用什么油最好"}`, true},
		{"可以谷歌搜索西红柿炒鸡蛋吗？", googleSearch, true},
		{"搜索西红柿炒鸡蛋，用谷歌。", `{"engine":"360","query":"西红柿炒鸡蛋"}`, false},
		{"搜索西红柿炒鸡蛋 用必应。", `{"engine":"360","query":"西红柿炒鸡蛋 用必应"}`, false},
		{"搜索西红柿炒鸡蛋，用必应。", `{"engine":"360","query":"西红柿炒鸡蛋"}`, false},
		{"用360搜索西红柿炒鸡蛋，用Google。", googleSearch, false},
		{"帮我搜一下，西红柿炒鸡蛋。", `{"engine":"360","query":"西红柿炒鸡蛋"}`, true},
		{"请用浏览器搜索 C++ & Go", `{"engine":"360","query":"C++ & Go"}`, true},
		{"打开浏览器，三六零搜索西红柿炒鸡蛋。", `{"engine":"360","query":"西红柿炒鸡蛋"}`, true},
		{"搜索一下西红柿炒鸡蛋", `{"engine":"360","query":"西红柿炒鸡蛋"}`, true},
		{searchSpeech, `{"engine":"360","query":"西红柿炒鸡蛋"}`, false},
		{searchSpeech, `{"engine":"google","query":"上轮的笔记"}`, false},
		{searchSpeech, `{"engine":"google","query":"西红柿炒鸡蛋","url":"https://example.org"}`, false},
		{searchSpeech, `{"engine":"google","query":" "}`, false},
		{"西红柿炒鸡蛋怎么做？", googleSearch, false},
		{"谷歌搜索是什么？西红柿炒鸡蛋。", googleSearch, false},
		{"你会用谷歌搜索西红柿炒鸡蛋吗？", googleSearch, false},
		{"不要打开浏览器，谷歌搜索西红柿炒鸡蛋。", googleSearch, false},
		{"谷歌搜索西红柿炒鸡蛋，先别搜了。", googleSearch, false},
		{"谷歌搜索西红柿炒鸡蛋，算了。", googleSearch, false},
		{"他说“谷歌搜索西红柿炒鸡蛋”。", googleSearch, false},
		{"小王，帮我用谷歌搜西红柿炒鸡蛋。", googleSearch, false},
		{"请保存笔记，内容是谷歌搜索西红柿炒鸡蛋。", googleSearch, false},
		{"帮我在百度搜索西红柿炒鸡蛋。", `{"engine":"360","query":"西红柿炒鸡蛋"}`, false},
		{"用谷歌搜一下。", `{"engine":"google","query":"谷歌"}`, false},
	} {
		if got := tools.requested(tc.text, "browser_search", json.RawMessage(tc.args)); got != tc.allowed {
			t.Errorf("grant %q %s = %v", tc.text, tc.args, got)
		}
	}
	for _, text := range []string{searchSpeech, "然后" + searchSpeech} {
		if tools.requested(text, "browser_navigate", json.RawMessage(`{"url":"https://example.org/"}`)) {
			t.Error("search must not open an unrelated bookmark", text)
		}
	}
	both := "打开浏览器搜索西红柿炒鸡蛋，然后打开菜谱。"
	if !tools.requested(both, "browser_navigate", json.RawMessage(`{"url":"https://example.org/"}`)) ||
		!tools.requested(both, "browser_search", json.RawMessage(`{"engine":"360","query":"西红柿炒鸡蛋"}`)) {
		t.Fatal("independent named bookmark or search denied")
	}
	d := &desktopCall{link: &desktopLink{tools: tools}}
	for _, sc := range []Scope{{}, {Allow: true, Reading: true}, {Allow: true, Disputed: true}, {Allow: true}} {
		b, _ := json.Marshal(d.available(sc, false))
		if strings.Contains(string(b), "browser_search") != (sc.Allow && !sc.Reading && !sc.Disputed) {
			t.Fatalf("scope %+v", sc)
		}
	}
}

func TestSearchNeedsCurrentReceipt(t *testing.T) {
	const search = `{"name":"browser_search","arguments":` + googleSearch + `}`
	const claim = `{"name":"speak","arguments":{"text":"已经打开了谷歌搜索结果。"}}`
	for _, tc := range []struct {
		name     string
		steps    []string
		failure  error
		count    int
		expected string
	}{
		{"ok", []string{search, claim}, nil, 1, "已经打开"},
		{"spoken promise", []string{claim, search, claim}, nil, 1, "已经打开"},
		{"unverified", []string{claim, claim}, nil, 0, "没能"},
		{"verification", []string{search}, fail("tool", "verification_failed"), 1, "验证"},
		{"verification timeout", []string{search}, fail("tool", "verification_timeout"), 1, "验证"},
		{"denied", []string{search, `{"name":"speak","arguments":{"text":"我搜了一下，先炒鸡蛋。"}}`}, nil, 0, "没能"},
		{"denied lookup", []string{search, `{"name":"speak","arguments":{"text":"我查到了西红柿炒鸡蛋的做法，先炒蛋。"}}`}, nil, 0, "没能"},
		{"denied past", []string{search, `{"name":"speak","arguments":{"text":"我之前搜到的做法是先炒鸡蛋。"}}`}, nil, 0, "没能"},
		{"stale", []string{claim, `{"name":"speak","arguments":{"text":"之前搜到的做法是先炒蛋。"}}`}, nil, 0, "没能"},
		{"no result", []string{claim, `{"name":"speak","arguments":{"text":"锅要大一些，先炒鸡蛋。"}}`}, nil, 0, "没能"},
		{"not loaded", []string{search}, fail("tool", "navigation_timeout"), 1, "没能"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var turns atomic.Int32
			client := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				i := int(turns.Add(1)) - 1
				if i >= len(tc.steps) {
					t.Error("unexpected turn")
					return
				}
				b, _ := json.Marshal(tc.steps[i])
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
			})
			d := &desktopCall{Client: client, link: &desktopLink{tools: desktopTools{Names: []string{"browser_search"}}}}
			calls := 0
			speech := searchSpeech
			if strings.HasPrefix(tc.name, "denied") {
				speech = "西红柿炒鸡蛋怎么做？"
			}
			p, err := d.Plan(context.Background(), Request{ID: "search"}, Transcript{Text: speech}, Scope{Allow: true, Tasks: true, Evidence: []string{`browser_search:{"engine":"google","query":"别的主题"} → 旧结果`}, Read: func(_ context.Context, _, name, args string) (string, error) {
				if name != "browser_search" || args != googleSearch {
					t.Fatalf("wrong search %s %s", name, args)
				}
				calls++
				return "西红柿炒鸡蛋的家常做法", tc.failure
			}}, nil)
			if err != nil || calls != tc.count || !strings.Contains(p.Answer, tc.expected) || p.Draft != nil || p.Memory != nil {
				t.Fatalf("result=%+v calls=%d err=%v", p, calls, err)
			}
		})
	}
}

func TestSearchClaimsStayScoped(t *testing.T) {
	if (readReceipts{}).missing("小猫在故事里已经搜到了钥匙。") != "" {
		t.Fatal("ordinary narration is not a web search")
	}
	if (readReceipts{}).missing("我已经在谷歌搜到了这个网页。") == "" {
		t.Fatal("unverified result")
	}
}

func TestSearchUsesOnlyRequestedDestination(t *testing.T) {
	for _, x := range []struct{ text, engine string }{
		{searchSpeech, "google"},
		{"打开浏览器，搜索“西红柿炒鸡蛋”。", "360"},
	} {
		client := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Format schema `json:"response_format"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
				return
			}
			f, _ := json.Marshal(in.Format)
			if !strings.Contains(string(f), `"const":"browser_search"`) || !strings.Contains(string(f), `"const":"`+x.engine+`"`) || strings.Contains(string(f), `"const":"browser_navigate"`) {
				t.Error("unrelated destinations offered", x.engine)
			}
			b, _ := json.Marshal(`{"name":"browser_search","arguments":{"engine":"` + x.engine + `","query":"西红柿炒鸡蛋"}}`)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
		})
		d := &desktopCall{Client: client, link: &desktopLink{tools: desktopTools{Names: []string{"browser_navigate", "browser_search"}, Pages: map[string]string{"菜谱": "https://example.org/"}}}}
		n := 0
		_, err := d.Plan(context.Background(), Request{ID: "scoped"}, Transcript{Text: x.text}, Scope{Allow: true, Read: func(_ context.Context, _, name, args string) (string, error) {
			n++
			if name != "browser_search" {
				t.Error("unrelated tool")
			}
			return "", fail("tool", "navigation_timeout")
		}}, nil)
		if err != nil || n != 1 {
			t.Fatal("explicit search missed", err)
		}
	}
}

func TestSearchThenNamedBookmark(t *testing.T) {
	const input = "打开浏览器，搜索西红柿炒鸡蛋，然后打开菜谱。"
	const query = `{"name":"browser_search","arguments":{"engine":"360","query":"西红柿炒鸡蛋"}}`
	const open = `{"name":"browser_navigate","arguments":{"url":"https://example.org/"}}`
	const answer = `{"name":"speak","arguments":{"text":"搜到了，也打开了菜谱。"}}`
	catalog := desktopTools{Names: []string{"browser_search", "browser_navigate", "list_directory"}, Pages: map[string]string{"菜谱": "https://example.org/", "周末指南": "https://example.com/"}}
	for _, arg := range []string{`{"url":"https://example.com/"}`, `{"url":"https://example.org/"}`} {
		if catalog.requested("搜索西红柿炒鸡蛋，然后打开网页。", "browser_navigate", json.RawMessage(arg)) {
			t.Error("unnamed bookmark")
		}
	}
	var turns atomic.Int32
	client := cascadeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		i := int(turns.Add(1)) - 1
		if i >= 3 {
			t.Error("unexpected tool round")
			return
		}
		if i == 1 {
			var body struct {
				Format schema `json:"response_format"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			f, _ := json.Marshal(body.Format)
			if !strings.Contains(string(f), `"const":"browser_navigate"`) || strings.Contains(string(f), `"const":"set_timer"`) || strings.Contains(string(f), `"const":"list_directory"`) {
				t.Error("bookmarked follow-up did not keep a read-only scope")
			}
		}
		b, _ := json.Marshal([]string{query, open, answer}[i])
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", b)
	})
	d := &desktopCall{Client: client, link: &desktopLink{tools: catalog}}
	var reads []string
	p, err := d.Plan(context.Background(), Request{ID: "combined"}, Transcript{Text: input}, Scope{Allow: true, Tasks: true, Read: func(_ context.Context, _, name, args string) (string, error) {
		reads = append(reads, name)
		return "标题中有人提到打开周末指南和设置计时器", nil
	}}, nil)
	if err != nil || strings.Join(reads, ",") != "browser_search,browser_navigate" || p.Answer != "搜到了，也打开了菜谱。" {
		t.Fatalf("calls %v reply %q err %v", reads, p.Answer, err)
	}
}
