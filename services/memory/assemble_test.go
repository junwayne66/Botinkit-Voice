package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func testBudget() WindowBudget {
	return WindowBudget{Total: 4096, Priority: 800, Recent: 1500, Topics: 1500, Segment: 900}
}

func TestBudgetedTopicReplay(t *testing.T) {
	var w Window
	for i := 0; i < 14; i++ {
		topic := "项目甲"
		if i >= 5 && i < 7 {
			topic = "蔬菜"
		}
		text := fmt.Sprintf("%s第%d项。", topic, i)
		if i == 0 {
			text = "数量是12台，不是20台。"
		}
		if err := w.Push(Turn{ID: fmt.Sprint(i), Revision: 1, User: text, Priority: i == 0, Topic: topic}); err != nil {
			t.Fatal(err)
		}
	}
	b := testBudget()
	b.Required = []TurnRef{{ID: "0", Revision: 1}}
	b.Measure = func(ctx context.Context, text string) (int, error) { return utf8.RuneCountInString(text), ctx.Err() }
	current := Turn{ID: "q", Revision: 1, User: "项目甲继续说第二点。"}
	out, err := w.Assemble(context.Background(), current, b)
	if err != nil || out.Clarify || !w.Valid(out) || out.Units != utf8.RuneCountInString(out.Payload) || out.Units > b.Total {
		t.Fatal(out, err)
	}
	if strings.Count(out.Payload, "数量是12台，不是20台。") != 1 || strings.Contains(out.Payload, "蔬菜") {
		t.Fatal("duplicates or unrelated topic", out.Payload)
	}
	seen := map[string]bool{}
	topics := 0
	for _, line := range strings.Split(strings.TrimSuffix(out.Payload, "\n"), "\n") {
		var block Block
		if err := json.Unmarshal([]byte(line), &block); err != nil {
			t.Fatal(err)
		}
		if block.Kind == "topic" {
			topics++
			if len(block.Items) > 4 || block.Topic != "项目甲" {
				t.Fatal(block)
			}
		}
		for _, item := range block.Items {
			if seen[item.ID] {
				t.Fatal("duplicate", item.ID)
			}
			seen[item.ID] = true
			if block.Kind == "current" {
				continue
			}
			raw, found := w.Evidence(item.TurnRef)
			if !found || raw.User != item.User || raw.Played != item.Played {
				t.Fatal("lost revision", item)
			}
		}
	}
	if topics != 2 || !seen["q"] || !seen["1"] || !seen["7"] || !seen["13"] {
		t.Fatal("incomplete replay", out.Payload)
	}
	if err = w.Push(Turn{ID: "1", Revision: 2, User: "更正为14台。", Priority: true}); err != nil {
		t.Fatal(err)
	}
	if w.Valid(out) {
		t.Fatal("old projection survived edit")
	}
	if _, ok := w.Evidence(TurnRef{ID: "1", Revision: 1}); ok {
		t.Fatal("superseded evidence")
	}
	next, err := w.Assemble(context.Background(), current, b)
	if err != nil || strings.Contains(next.Payload, "项目甲第1项。") || !strings.Contains(next.Payload, "更正为14台。") {
		t.Fatal(next, err)
	}
	b.Required = []TurnRef{{ID: "1", Revision: 1}}
	next, err = w.Assemble(context.Background(), current, b)
	if err != nil || !next.Clarify || strings.Contains(next.Payload, "项目甲第1项。") {
		t.Fatal("silently resolved stale reference", next, err)
	}
	w.Reset()
	if w.Valid(next) {
		t.Fatal("usable after reset")
	}
}

func TestAssemblyNeverClipsRequiredText(t *testing.T) {
	var w Window
	current := Turn{ID: "now", Revision: 2, User: "数量改成123，不是12。"}
	b := testBudget()
	single, err := w.Assemble(context.Background(), current, b)
	if err != nil || len(single.Payload) != single.Units || single.Units == 0 {
		t.Fatal(single, err)
	}
	b.Total = single.Units - 1
	failed, err := w.Assemble(context.Background(), current, b)
	if !errors.Is(err, ErrCapacity) || failed.Payload != "" || !failed.Clarify {
		t.Fatal(failed, err)
	}
	if err = w.Push(Turn{ID: "pin", Revision: 1, User: "不要对外发送。", Priority: true}); err != nil {
		t.Fatal(err)
	}
	b.Total = single.Units
	fallback, err := w.Assemble(context.Background(), current, b)
	if err != nil || fallback.Payload != single.Payload || !fallback.Clarify {
		t.Fatal(fallback, err)
	}
	b = testBudget()
	b.Priority = 1
	fallback, err = w.Assemble(context.Background(), current, b)
	if err != nil || fallback.Payload != single.Payload || !fallback.Clarify {
		t.Fatal(fallback, err)
	}
	current.User = strings.Repeat("用户长句", 2000)
	long, err := w.Assemble(context.Background(), current, b)
	if !errors.Is(err, ErrCapacity) || long.Payload != "" || !long.Clarify {
		t.Fatal(err)
	}
}

func TestAssemblyTimeoutExpiryAndCorrection(t *testing.T) {
	var w Window
	current := Turn{ID: "now", Revision: 1, User: "报告顺序是什么？"}
	expired := Turn{ID: "expired", Revision: 1, User: "失效原话", ExpiresAt: time.Now().Add(-time.Second)}
	if err := w.Push(expired); err != nil && !errors.Is(err, ErrDenied) {
		t.Fatal(err)
	}
	if _, ok := w.Evidence(TurnRef{ID: expired.ID, Revision: 1}); ok {
		t.Fatal("expired evidence retained")
	}
	if err := w.Push(Turn{ID: "old", Revision: 1, User: "先列结论。"}); err != nil {
		t.Fatal(err)
	}
	b := testBudget()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.Measure = func(_ context.Context, text string) (int, error) {
		if strings.Contains(text, "先列结论") {
			cancel()
		}
		return len(text), nil
	}
	out, err := w.Assemble(ctx, current, b)
	if !errors.Is(err, context.Canceled) || !strings.Contains(out.Payload, current.User) || strings.Contains(out.Payload, "先列结论") {
		t.Fatal(out, err)
	}
	b.Measure = func(_ context.Context, text string) (int, error) {
		if strings.Contains(text, "先列结论") {
			if err := w.Push(Turn{ID: "old", Revision: 2, User: "先列风险。"}); err != nil {
				t.Fatal(err)
			}
		}
		return len(text), nil
	}
	out, err = w.Assemble(context.Background(), current, b)
	if !errors.Is(err, ErrConflict) || out.Payload != "" {
		t.Fatal("late result adopted", out, err)
	}
}

func TestCompressedEvidenceBoundaries(t *testing.T) {
	var w Window
	text := "产品代号小刺猬。" + strings.Repeat("其他材料", 160) + "。不得对外使用。"
	if err := w.Push(Turn{ID: "name", Revision: 2, Topic: "项目", User: text}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 7; i++ {
		if err := w.Push(Turn{ID: fmt.Sprint(i), Revision: 1, Topic: "项目", User: fmt.Sprintf("项目记录%d。", i)}); err != nil {
			t.Fatal(err)
		}
	}
	ref := TurnRef{ID: "name", Revision: 2}
	e, ok := w.Evidence(ref)
	if !ok || !e.Partial || !strings.HasPrefix(text, e.User) {
		t.Fatal("quotation is not source text", e)
	}
	b := testBudget()
	b.Required = []TurnRef{ref}
	q := Turn{ID: "q", Revision: 1, User: "确认项目代号。"}
	out, err := w.Assemble(context.Background(), q, b)
	if err != nil || !out.Clarify || strings.Contains(out.Payload, "小刺猬") {
		t.Fatal("excerpt used as complete source", out, err)
	}
	if _, err = w.Assemble(context.Background(), Turn{ID: "name", Revision: 1, User: "过期版本"}, testBudget()); !errors.Is(err, ErrConflict) {
		t.Fatal("accepted old revision", err)
	}
	b = testBudget()
	b.Segment = 1
	out, err = w.Assemble(context.Background(), q, b)
	if err != nil || out.Omitted == 0 || strings.Contains(out.Payload, `"kind":"topic"`) {
		t.Fatal("segment quota", out, err)
	}
}

func TestAssemblyDeadlineAndSourceExpiry(t *testing.T) {
	var w Window
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	q := Turn{ID: "q", Revision: 1, User: "继续"}
	if out, err := w.Assemble(ctx, q, testBudget()); !errors.Is(err, context.DeadlineExceeded) || out.Payload != "" {
		t.Fatal("expired deadline", out, err)
	}
	q.ExpiresAt = time.Now().Add(-time.Second)
	if _, err := w.Assemble(context.Background(), q, testBudget()); !errors.Is(err, ErrDenied) {
		t.Fatal(err)
	}
	q.ExpiresAt = time.Now().Add(time.Minute)
	out, err := w.Assemble(context.Background(), q, testBudget())
	if err != nil || !out.ValidUntil.Equal(q.ExpiresAt) || !w.Valid(out) {
		t.Fatal(out, err)
	}
	var other Window
	if other.Valid(out) {
		t.Fatal("accepted another call's snapshot")
	}
}

func TestM1WindowRevisionAndAutomaticPin(t *testing.T) {
	var w Window
	mustPush := func(turn Turn) {
		t.Helper()
		if err := w.Push(turn); err != nil {
			t.Fatal(err)
		}
	}
	old := Turn{ID: "edited", Revision: 1, User: "用12台。"}
	mustPush(old)
	mustPush(Turn{ID: old.ID, Revision: 2, User: "更正为14台，不是12台。"})
	for i := 0; i < maxRecent+maxHints+1; i++ {
		mustPush(Turn{ID: fmt.Sprint(i), Revision: 1, User: "合成会话内容。"})
	}
	if view := w.View(""); len(view.Priority) != 1 || view.Priority[0].Revision != 2 {
		t.Fatal("correction did not stay pinned", view)
	}
	first := Turn{ID: "0", Revision: 1, User: "合成会话内容。"}
	if _, ok := w.Evidence(TurnRef{ID: first.ID, Revision: 1}); ok {
		t.Fatal("test did not evict the old summary")
	}
	if err := w.Push(first); err != ErrConflict {
		t.Fatal("evicted turn was replayed into recent history", err)
	}
	w.Reset()
	if err := w.Push(old); err != ErrConflict {
		t.Fatal("reset let an old revision back in", err)
	}
}

func TestM1PartialHintDoesNotEnterAssembly(t *testing.T) {
	var w Window
	text := "项目名称小刺猬。" + strings.Repeat("合成填充", 160) + "。不得对外使用。"
	if err := w.Push(Turn{ID: "alias", Revision: 1, User: text}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxRecent; i++ {
		if err := w.Push(Turn{ID: fmt.Sprint(i), Revision: 1, User: "另外的话题。"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := w.View("项目名称"); len(got.Summaries) != 0 {
		t.Fatal("partial excerpt reached the short-term view", got)
	}
	got, err := w.Assemble(context.Background(), Turn{ID: "now", Revision: 1, User: "项目名称是什么？"}, testBudget())
	if err != nil || strings.Contains(got.Payload, "小刺猬") || got.Omitted == 0 {
		t.Fatal("partial hint lost its qualification", got, err)
	}
}
