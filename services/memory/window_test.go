package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestWindow(t *testing.T) {
	var w Window
	u := Turn{ID: "1", Revision: 1, User: "我想确认项目代号。", Priority: true}
	if err := w.Push(u); err != nil {
		t.Fatal(err)
	}
	u.Played = "代号是"
	for i := 0; i < 2; i++ {
		if err := w.Push(u); err != nil {
			t.Fatal(err)
		}
	}
	if x := w.View(""); len(x.Recent) != 1 || x.Recent[0].Played != "代号是" {
		t.Fatal(x)
	}
	stale := u
	stale.User = "不同内容"
	if err := w.Push(stale); err != ErrConflict {
		t.Fatal("conflict", err)
	}
	u.Revision++
	u.User = "项目 P 内部叫小刺猬，不可对外说。"
	u.Played = ""
	if err := w.Push(u); err != nil {
		t.Fatal(err)
	}
	if err := w.Push(stale); err != ErrConflict {
		t.Fatal("rollback", err)
	}
	for i := 2; i <= 44; i++ {
		if err := w.Push(Turn{ID: fmt.Sprint(i), Revision: 1, Topic: "水果", User: fmt.Sprintf("香蕉 %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	view := w.View("香蕉")
	if len(view.Recent) != 6 || len(view.Priority) != 1 || view.Priority[0].User != u.User || view.Priority[0].Played != "" || len(view.Summaries) != 5 || len(w.summaries) > 32 {
		t.Fatal("bad budgets", view)
	}
	if err := w.Push(Turn{ID: "long", Revision: 1, User: strings.Repeat("汉", 4001)}); err != ErrCapacity {
		t.Fatal(err)
	}
	view.Priority[0].User = "mutated"
	if w.View("").Priority[0].User != u.User {
		t.Fatal("unsafe snapshot")
	}
	w.Reset()
	after := w.View("香蕉")
	if len(after.Recent)+len(after.Priority)+len(after.Summaries) != 0 {
		t.Fatal(after)
	}
}

func TestClausesAndSensitiveContent(t *testing.T) {
	input := "以后我的报告先列结论。无关语句。项目 P 叫小刺猬，组内简称刺猬。"
	f := extract(input)
	if len(f) != 2 || strings.Contains(f[1].evidence, "结论") || strings.Contains(f[0].evidence, "刺猬") {
		t.Fatal(f)
	}
	for _, text := range []string{"也许以后报告先列结论", "我喜欢密码", "我喜欢账号", "今天先这样", "他说我喜欢游泳", "我喜欢游泳？", "以后报告先列结论。我的手机号是123456789"} {
		if len(extract(text)) > 0 {
			t.Fatal(text)
		}
	}
	if got := normalize("Ｐ  1"); got != "p1" {
		t.Fatal(got)
	}
	if got := grams("小刺猬"); len(got) != 2 || got[1] != "刺猬" {
		t.Fatal(got)
	}
}

func TestC09Cases(t *testing.T) {
	b, err := os.ReadFile("../../contracts/v1/cases/C09.json")
	if err != nil {
		t.Fatal(err)
	}
	var c struct{ Valid []json.RawMessage }
	if err = json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	examples := []any{&Scope{}, &Event{}, &Query{}, &Fact{}, &Snapshot{}, &Correction{}, &Deletion{}, &Deletion{}}
	if len(c.Valid) != len(examples) {
		t.Fatal("count")
	}
	for i, x := range examples {
		d := json.NewDecoder(strings.NewReader(string(c.Valid[i])))
		d.DisallowUnknownFields()
		if err = d.Decode(x); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := new(Engine).Sync(context.Background(), Scope{}); err != ErrNoSync {
		t.Fatal(err)
	}
}
