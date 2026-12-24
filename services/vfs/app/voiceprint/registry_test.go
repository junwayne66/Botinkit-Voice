package voiceprint

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	id  = "00000000-0000-4000-8000-000000000001"
	cid = "00000000-0000-4000-8000-000000000002"
)

func direction(i int) []float32 { v := make([]float32, 192); v[i] = 1; return v }
func encoded(v []float32) string {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.LittleEndian, v)
	return base64.StdEncoding.EncodeToString(b.Bytes())
}
func testRegistry(t *testing.T) (*Registry, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "voices.box")
	r, e := Open(path, bytes.Repeat([]byte{9}, 32))
	if e != nil {
		t.Fatal(e)
	}
	return r, path
}
func create() Request {
	return Request{Op: "create", ID: id, Name: "合成测试甲", Intro: "非真实档案", Consent: true, Model: Model, Feature: direction(0), Supplement: direction(1), Question: direction(2)}
}
func request(t *testing.T, r *Registry, q Request) Response {
	t.Helper()
	b, _ := json.Marshal(q)
	result, err := r.Manage(b)
	if err != nil {
		t.Fatal(q.Op, err)
	}
	return result
}
func TestRegistry(t *testing.T) {
	r, path := testRegistry(t)
	bad := create()
	bad.Consent = false
	wrong := create()
	wrong.Model = "different"
	invalid := create()
	invalid.Question = []float32{1}
	for _, q := range []Request{bad, wrong, invalid, {Op: "remove", ID: id}} {
		b, _ := json.Marshal(q)
		if _, err := r.Manage(b); err == nil {
			t.Fatal("accepted incorrect request", q.Op)
		}
	}
	request(t, r, create())
	if b, _ := json.Marshal(create()); !reject(r, b) {
		t.Fatal("overwrote existing record")
	}
	raw, _ := os.ReadFile(path)
	if len(raw) == 0 || bytes.Contains(raw, []byte(create().Name)) || bytes.Contains(raw, []byte(create().Intro)) {
		t.Fatal("stored plaintext")
	}
	if _, err := Open(path, make([]byte, 32)); err == nil {
		t.Fatal("accepted wrong key")
	}
	re, err := Open(path, bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, active := range []*Registry{r, re} {
		if active.MaskNames("合成，测试 甲发言") != "某位成员发言" {
			t.Fatal("missing redaction after enrollment or reopen")
		}
	}
	list := request(t, re, Request{Op: "list"})
	data, _ := json.Marshal(list)
	if len(list.Profiles) != 1 || !list.Profiles[0].HasQuestion || !list.Profiles[0].HasSupplement || strings.Contains(string(data), "feature") || len(data) > 400 {
		t.Fatal("metadata missing or leaking")
	}
	if re.Claim(cid) != nil {
		t.Fatal("unbound web session")
	}
	if !request(t, re, Request{Op: "bind", ID: cid}).Enabled {
		t.Fatal("no binding")
	}
	if re.Claim(id) != nil {
		t.Fatal("cross-call")
	}
	room := re.Claim(cid)
	if room == nil || re.Claim(cid) != nil {
		t.Fatal("one-time bind")
	}
	for i := 0; i < 3; i++ {
		got := room.Match(encoded(direction(i)), "", 1520, false, "unknown", "turn")
		if got.Name != create().Name || got.Tag != "A" {
			t.Fatal("one member with three samples", i, got.Reason)
		}
	}
	request(t, re, Request{Op: "edit", ID: id, Name: "更新", DropQuestion: true})
	request(t, re, Request{Op: "bind", ID: cid})
	room = re.Claim(cid)
	if room.Match(encoded(direction(2)), "", 1520, false, "unknown", "turn").Name != "" || room.Match(encoded(direction(1)), "", 1520, false, "unknown", "turn").Name != "更新" {
		t.Fatal("independent templates")
	}
	request(t, re, Request{Op: "question", ID: id, Model: Model, Consent: true, Feature: direction(3)})
	if re.MaskNames("合成测试甲和更新") != "合成测试甲和某位成员" {
		t.Fatal("stale redaction after rename")
	}
	request(t, re, Request{Op: "remove", ID: id})
	if re.MaskNames("更新") != "更新" {
		t.Fatal("stale redaction after deletion")
	}
	if request(t, re, Request{Op: "bind", ID: cid}).Enabled || re.Claim(cid) != nil {
		t.Fatal("deleted voice reused")
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("expected final deletion")
	}
	raw[len(raw)-1] ^= 1
	_ = os.WriteFile(path, raw, 0600)
	if _, e := Open(path, bytes.Repeat([]byte{9}, 32)); e == nil {
		t.Fatal("corrupt ciphertext reset")
	}
}
func reject(r *Registry, b []byte) bool { _, e := r.Manage(b); return e != nil }
func TestConservative(t *testing.T) {
	r, _ := testRegistry(t)
	request(t, r, create())
	request(t, r, Request{Op: "bind", ID: cid})
	room := r.Claim(cid)
	v := direction(2)
	v[2] = .79
	v[7] = float32(math.Sqrt(1 - .79*.79))
	for _, s := range []string{encoded(v), encoded([]float32{1}), "wrong", encoded(direction(9))} {
		if m := room.Match(s, "", 1520, false, "unknown", "turn"); m.Name != "" || m.Tag != "unknown" {
			t.Fatal("weak or malformed")
		}
	}
	if m := room.Match(encoded(direction(0)), "", 260, false, "unknown", "turn"); m.Name != "" {
		t.Fatal("short")
	}
	if m := room.Match(encoded(direction(0)), "", 1520, false, "mixed", "turn"); m.Name != "" || m.Tag != "mixed" {
		t.Fatal("overlap")
	}
	q := create()
	q.ID = cid
	q.Name = "合成测试乙"
	request(t, r, q)
	request(t, r, Request{Op: "bind", ID: cid})
	if m := r.Claim(cid).Match(encoded(direction(0)), "", 1520, false, "unknown", "turn"); m.Name != "" || m.Reason != "tie" {
		t.Fatal("ambiguous")
	}
}

func TestNearbyVisitorNeedsSeparateTurns(t *testing.T) {
	r, _ := testRegistry(t)
	request(t, r, create())
	request(t, r, Request{Op: "bind", ID: cid})
	room := r.Claim(cid)
	v := direction(4)
	v[0], v[4] = .6, .8
	next := func(guest, turn string, ms int) Label {
		return room.Match(encoded(v), "", ms, false, guest, turn)
	}
	for _, got := range []Label{next("A", "short", 1300), next("A", "one", 2500), next("A", "one", 2500), next("B", "other", 2500)} {
		if got.Tag != "unknown" {
			t.Fatal("premature guest", got)
		}
	}
	visitor := next("A", "two", 2500)
	if visitor.Tag != "A" || visitor.Name != "" || room.Name(visitor.Tag) != "" {
		t.Fatal("missed anonymous visitor", visitor)
	}
	member := room.Match(encoded(direction(0)), "", 1600, false, "A", "three")
	if member.Name != create().Name || member.Tag == visitor.Tag {
		t.Fatal("reused raw visitor label as membership")
	}
	if next("unknown", "four", 2500).Tag != "unknown" {
		t.Fatal("guest grouping without opt-in")
	}
}
func TestRosterSubsetAndDisclosure(t *testing.T) {
	r, _ := testRegistry(t)
	request(t, r, create())
	other := create()
	other.Name = "合成乙"
	other.ID = "00000000-0000-4000-8000-000000000003"
	other.Feature, other.Supplement, other.Question = direction(3), nil, nil
	request(t, r, other)
	q := Request{Op: "bind", ID: cid, Selection: []string{id}, Consent: true}
	request(t, r, q)
	room := r.Claim(cid)
	if room.Match(encoded(direction(3)), "", 2800, false, "", "u").Name != "" {
		t.Fatal("matched absent person")
	}
	known := room.Match(encoded(direction(1)), "", 2800, false, "", "u")
	if known.Name != create().Name || known.Speak {
		t.Fatal("display consent allowed synthesis")
	}
	q.OnlineName = true
	request(t, r, q)
	room = r.Claim(cid)
	if !room.Match(encoded(direction(2)), "", 1700, false, "", "q").Speak {
		t.Fatal("fully supported question suppressed")
	}
	if room.Match(encoded(direction(2)), "", 640, false, "", "short").Speak {
		t.Fatal("short name disclosure")
	}
	for _, v := range [][]string{{}, {cid}, {id, id}} {
		q.Selection = v
		b, _ := json.Marshal(q)
		if !reject(r, b) {
			t.Fatal("empty or invalid set bound")
		}
	}
	q.Selection = []string{id}
	q.Consent = false
	b, _ := json.Marshal(q)
	if !reject(r, b) {
		t.Fatal("absent consent")
	}
}
