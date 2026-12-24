package voiceprint

import (
	"bytes"
	"context"
	"os"
	"slices"
	"testing"
	"vfs.local/memory"
)

func TestPersonalMemoryOptInAndRevocation(t *testing.T) {
	r, path := testRegistry(t)
	request(t, r, create())
	probe := encoded(direction(0))
	matchOne := func(r *Registry, allow bool) Label {
		request(t, r, Request{Op: "bind", ID: cid, Consent: true, Selection: []string{id}, UseMemory: allow})
		return r.Claim(cid).Match(probe, "", 2400, false, "", "turn")
	}
	if matchOne(r, true).Personal != nil {
		t.Fatal("enrolment opted into storage")
	}
	request(t, r, Request{Op: "memory", ID: id, Consent: true})
	if matchOne(r, false).Personal != nil {
		t.Fatal("legacy session inherited storage")
	}
	request(t, r, Request{Op: "bind", ID: cid, Consent: true, Selection: []string{id}, UseMemory: true})
	room := r.Claim(cid)
	if room.Match(probe, "", 2000, true, "", "focus").Personal != nil ||
		room.Match(probe, "", 2400, false, "mixed", "mixed").Personal != nil ||
		room.Match(encoded(direction(9)), "", 2000, false, "A", "guest").Personal != nil {
		t.Fatal("partial, mixed or guest acquired memory")
	}
	label := room.Match(probe, "", 2400, false, "", "t1")
	if label.Personal == nil || label.Speak {
		t.Fatal("memory tied to public name permission")
	}
	ev := memory.Event{Text: "我喝咖啡习惯不加糖。", Final: true, Confirmed: true, TurnID: "t1", Revision: 2}
	c := memory.Choice{Kind: "preference", Topic: "咖啡"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if label.Personal.Commit(ctx, ev, c) == nil {
		t.Fatal("canceled turn committed")
	}
	if err := label.Personal.Commit(context.Background(), ev, c); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("咖啡")) {
		t.Fatal("plaintext storage")
	}
	re, err := Open(path, bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	token := matchOne(re, true).Personal
	if token == nil || !slices.Equal(token.Recall("我喝咖啡加什么？"), []string{"我喝咖啡习惯不加糖"}) {
		t.Fatal("no recall on redial")
	}
	items := request(t, re, Request{Op: "memories", ID: id}).Memories
	if len(items) != 1 || items[0].Text != "我喝咖啡习惯不加糖" {
		t.Fatal("cannot manage memory")
	}
	request(t, re, Request{Op: "forget", ID: id, Item: items[0].ID})
	if len(token.Recall("咖啡")) != 0 || token.Commit(context.Background(), ev, c) == nil {
		t.Fatal("stale memory grant")
	}
	if len(matchOne(re, true).Personal.Recall("咖啡")) != 0 {
		t.Fatal("deleted item resurfaced")
	}
	request(t, re, Request{Op: "memory", ID: id, Consent: false})
	if matchOne(re, true).Personal != nil {
		t.Fatal("off still active")
	}
}

func TestPersonalMemoryIndependentMembers(t *testing.T) {
	r, _ := testRegistry(t)
	request(t, r, create())
	second := create()
	second.Name = "合成测试乙"
	second.ID = "00000000-0000-4000-8000-000000000003"
	second.Feature, second.Supplement, second.Question = direction(3), nil, nil
	request(t, r, second)
	request(t, r, Request{Op: "memory", ID: id, Consent: true})
	bind := func() *Room {
		request(t, r, Request{Op: "bind", ID: cid, Consent: true, Selection: []string{id, second.ID}, UseMemory: true})
		return r.Claim(cid)
	}
	room := bind()
	match := func(i int) *PersonalGrant {
		return room.Match(encoded(direction(i)), "", 2400, false, "", "tag").Personal
	}
	if match(3) != nil {
		t.Fatal("enrolled member inherited another member's opt-in")
	}
	choice := memory.Choice{Kind: "preference", Topic: "咖啡"}
	ev := memory.Event{TurnID: "first", Revision: 1, Final: true, Confirmed: true, Text: "我喝咖啡习惯不加糖"}
	if e := match(0).Commit(context.Background(), ev, choice); e != nil {
		t.Fatal(e)
	}
	request(t, r, Request{Op: "memory", ID: second.ID, Consent: true})
	room = bind()
	if got := match(3).Recall("咖啡"); len(got) != 0 {
		t.Fatal("other member recalled", got)
	}
	ev.Text, ev.TurnID = "我喝咖啡习惯加奶", "second"
	if e := match(3).Commit(context.Background(), ev, choice); e != nil {
		t.Fatal(e)
	}
	if got := match(0).Recall("咖啡"); !slices.Equal(got, []string{"我喝咖啡习惯不加糖"}) {
		t.Fatal(got)
	}
	if got := match(3).Recall("咖啡"); !slices.Equal(got, []string{ev.Text}) {
		t.Fatal(got)
	}
}
