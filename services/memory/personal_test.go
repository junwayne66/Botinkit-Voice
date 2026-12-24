package memory

import (
	"slices"
	"testing"
)

func TestPersonalGroundedAutoMemory(t *testing.T) {
	p := Personal{Enabled: true}
	say := func(turn, text string) Event {
		return Event{TurnID: turn, Revision: 1, Text: text, Final: true, Confirmed: true}
	}
	first := Choice{Kind: "preference", Topic: "报告"}
	for _, ev := range []Event{
		{TurnID: "1", Revision: 1, Text: "以后报告先列结论", Final: true},
		{TurnID: "1", Revision: 1, Text: "以后报告先列结论", Confirmed: true},
		say("2", "以后提交文档先列风险。"),
		say("3", "他说，以后报告先列结论。"),
		say("4", "这次先不记，以后报告先列结论。"),
		say("5", "如果以后报告先列结论，会不会更好？"),
		say("6", "我的密码是示例，以后报告先列结论。"),
		say("7", "同事老王，以后报告先列结论。"),
		say("70", "我朋友，以后报告先列结论。"),
		say("71", "今天的报告按日期排序。"),
	} {
		if _, err := p.Apply(ev, first); err == nil {
			t.Errorf("accepted unsupported fact from %v", ev)
		}
	}
	ev := say("8", "小婷，以后报告先列结论。")
	a, err := p.Apply(ev, first)
	if err != nil || len(a.Items) != 1 || len(p.Items) != 0 {
		t.Fatal(err, a)
	}
	duplicate, err := a.Apply(ev, first)
	if err != nil || len(duplicate.Items) != 1 {
		t.Fatal("duplicate", err)
	}
	second := Choice{Kind: "preference", Topic: "报告"}
	b, err := a.Apply(say("9", "以后报告改成先列风险"+"。"), second)
	if err != nil || !slices.Equal(b.Recall("我的报告怎么排？"), []string{"以后报告改成先列风险"}) || len(b.Recall("今晚买什么？")) != 0 {
		t.Fatal(err, b)
	}
	if a.Items[0].Value != "以后报告先列结论" {
		t.Fatal("mutated earlier snapshot")
	}
	c, err := b.Apply(say("10", "忘掉我报告的偏好。"), Choice{Kind: "forget", Topic: "报告"})
	if err != nil || len(c.Items) != 0 {
		t.Fatal(err, c)
	}
	if _, err := b.Apply(say("11", "不要忘掉我报告的偏好。"), Choice{Kind: "forget", Topic: "报告"}); err == nil {
		t.Fatal("forgot on negation")
	}
}

func TestSelectSourceOverParaphraseAndBoundForget(t *testing.T) {
	p := Personal{Enabled: true}
	ev := Event{Final: true, Confirmed: true, TurnID: "t1", Revision: 1, Text: "我改主意了，以后喝咖啡之加燕麦奶。"}
	a, err := p.Apply(ev, Choice{Kind: "preference", Topic: "咖啡"})
	if err != nil || a.Items[0].Value != "我改主意了，以后喝咖啡之加燕麦奶" {
		t.Fatal(err, a)
	}
	ev.Text = "这次评审决定以后用简版报告。"
	ev.Revision++
	b, err := a.Apply(ev, Choice{Kind: "decision", Topic: "报告"})
	if err != nil || len(b.Items) != 2 || b.Items[0].ID == b.Items[1].ID {
		t.Fatal(err, b)
	}
	ev.Text = "以后删除报告里的风险段落。"
	if _, err = b.Apply(ev, Choice{Kind: "forget", Topic: "报告"}); err == nil {
		t.Fatal("forgot report on editing request")
	}
}

func TestPersonalRecallRespectsDayAndTopic(t *testing.T) {
	p := Personal{Enabled: true, Items: []Fact{{Kind: "decision", Key: "瑜伽", Value: "我决定以后每周四晚上去练瑜伽"}, {Kind: "decision", Key: "游泳", Value: "我决定以后每周三晚上去学游泳"}}}
	if got := p.Recall("小婷，还记得我周三晚上有什么安排吗？"); !slices.Equal(got, []string{p.Items[1].Value}) {
		t.Fatal(got)
	}
	if got := p.Recall("小婷，我周三去瑜伽吗？"); !slices.Equal(got, []string{p.Items[0].Value}) {
		t.Fatal(got)
	}
	if got := p.Recall("小婷，你记得我周一晚上去哪里吗？"); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestPersonalTemporaryExceptionIsNotPermanent(t *testing.T) {
	p := Personal{Enabled: true}
	ev := Event{Final: true, Confirmed: true, TurnID: "t1", Revision: 1, Text: "以后报告先写结论，今天先按日期排序。"}
	q, err := p.Apply(ev, Choice{Kind: "preference", Topic: "报告"})
	if err != nil || q.Items[0].Value != "以后报告先写结论" {
		t.Fatal(err, q)
	}
}

func TestPersonalForgetUsesExactSpokenSubject(t *testing.T) {
	p := Personal{Enabled: true, Items: []Fact{{Key: "咖啡", Value: "咖啡加奶"}, {Key: "咖啡豆", Value: "咖啡豆用浅烘焙"}}}
	ev := Event{Final: true, Confirmed: true, TurnID: "t", Revision: 1}
	for _, tc := range []struct {
		text, topic string
		ok          bool
	}{
		{"忘掉我的咖啡偏好。", "咖啡偏好", true},
		{"忘掉我的咖啡偏好。", "咖啡", true},
		{"请删除咖啡的记忆。", "咖啡的记忆", true},
		{"忘掉我的咖啡豆偏好。", "咖啡", false},
		{"不要忘掉我的咖啡偏好。", "咖啡偏好", false},
		{"小明说忘掉我的咖啡偏好。", "咖啡", false},
		{"忘掉我的咖啡偏好。", "咖啡豆", false},
		{"忘掉我的咖啡冰沙偏好。", "咖啡冰沙偏好", false},
	} {
		ev.Text = tc.text
		got, err := p.Apply(ev, Choice{Kind: "forget", Topic: tc.topic})
		if tc.ok {
			if err != nil || len(got.Items) != 1 || got.Items[0].Key != "咖啡豆" {
				t.Errorf("wrong target %+v %v", tc, err)
			}
		} else if err == nil || !slices.Equal(got.Items, p.Items) {
			t.Errorf("unauthorized delete %+v", tc)
		}
	}
}

func TestPersonalNoteTakingHabitIsNotAFileRequest(t *testing.T) {
	p := Personal{Enabled: true}
	choice := Choice{Kind: "preference", Topic: "报告"}
	ev := Event{Final: true, Confirmed: true, TurnID: "spoken", Revision: 1, Text: "我平时做笔记喜欢先写报告的风险。"}
	updated, err := p.Apply(ev, choice)
	if err != nil || !slices.Equal(updated.Recall("我的报告怎么写？"), []string{"我平时做笔记喜欢先写报告的风险"}) {
		t.Fatal(err, updated)
	}
	for _, text := range []string{"帮我保存一条笔记，内容是报告先列风险。", "请把报告先列风险写进便签。"} {
		ev.Text = text
		if _, err := p.Apply(ev, choice); err == nil {
			t.Fatal("dictation retained as profile memory", text)
		}
	}
}
