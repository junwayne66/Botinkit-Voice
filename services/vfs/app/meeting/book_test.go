package meeting

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const callID = "12345678-1111-4000-a111-010101010101"

func TestSessionGrantHistoryAndHardExpiry(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().Truncate(time.Millisecond)
	key := bytes.Repeat([]byte{42}, 32)
	book, err := Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	book.now = func() time.Time { return now }
	if book.Claim(callID) {
		t.Fatal("websocket alone cannot opt in")
	}
	if _, err := book.Manage([]byte(`{"op":"allow","id":"` + callID + `"}`)); err == nil {
		t.Fatal("missing consent")
	}
	_, err = book.Manage([]byte(`{"op":"allow","id":"` + callID + `","consent":true}`))
	if err != nil || book.Claim("second") || !book.Claim(callID) || book.Claim(callID) {
		t.Fatal("one-use binding", err)
	}
	start := now.Add(-time.Minute)
	record := New(start)
	record.Add("C", "提议周五。", start, false)
	record.Add("B", "只有两人值班。", now.Add(-time.Second), false)
	record.Add("C", "更正，改周一。", now, true)
	record.Add("assistant", "收到。", now, false)
	if err = book.Seal(record, now); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatal(err, files)
	}
	path := filepath.Join(dir, files[0].Name())
	enc, err := os.ReadFile(path)
	if err != nil || bytes.Contains(enc, []byte("提议")) {
		t.Fatal("stored plain text", err)
	}
	book, err = Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	book.now = func() time.Time { return now }
	now = now.Add(72*time.Hour - time.Millisecond)
	list, err := book.Manage([]byte(`{"op":"list"}`))
	if err != nil || len(list.Meetings) != 1 {
		t.Fatal("lost before expiry", err)
	}
	item := list.Meetings[0]
	if item.Read == item.Remove || item.Count != 4 || item.ExpiresMS-now.UnixMilli() != 1 {
		t.Fatal("invalid metadata")
	}
	lookup := func(action, token string) (Response, error) {
		q, _ := json.Marshal(Request{Op: action, ID: item.ID, Grant: token})
		return book.Manage(q)
	}
	if _, e := lookup("remove", item.Read); e == nil {
		t.Fatal("read grants deletion")
	}
	if _, e := lookup("read", item.Remove); e == nil {
		t.Fatal("delete grants read")
	}
	got, err := lookup("read", item.Read)
	if err != nil || len(got.Entries) != 4 || got.Entries[2].Revises != 1 || got.Entries[0].Speaker != "A" || got.Entries[3].Speaker != "assistant" {
		t.Fatalf("bad history: %v %+v", err, got)
	}
	now = now.Add(time.Millisecond)
	if _, err = lookup("read", item.Read); err == nil {
		t.Fatal("readable at deadline")
	}
	if _, err = os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("expired file left behind")
	}
}

func TestRemovalAndLimits(t *testing.T) {
	b, e := Open(t.TempDir(), make([]byte, 32))
	if e != nil {
		t.Fatal(e)
	}
	tm := time.Now()
	for i := 0; i < 2; i++ {
		r := New(tm)
		for j := 0; j < 19; j++ {
			r.Add("unknown", strings.Repeat("段", 150), tm, false)
		}
		if e = b.Seal(r, tm); e != nil {
			t.Fatal(e)
		}
	}
	list, err := b.Manage([]byte(`{"op":"list"}`))
	if err != nil || len(list.Meetings) != 2 {
		t.Fatal(err)
	}
	m, other := list.Meetings[0], list.Meetings[1]
	post := func(q Request) (Response, error) { data, _ := json.Marshal(q); return b.Manage(data) }
	if _, err = post(Request{Op: "read", ID: m.ID, Grant: other.Read}); err == nil {
		t.Fatal("cross-meeting read")
	}
	read := Request{Op: "read", ID: m.ID, Grant: m.Read}
	page, err := post(read)
	if err != nil || page.Next == 0 {
		t.Fatal(err)
	}
	read.Offset = page.Next
	next, err := post(read)
	if err != nil || len(next.Entries)+len(page.Entries) != 19 {
		t.Fatal(err)
	}
	if _, err = post(Request{Op: "remove", ID: m.ID, Grant: m.Remove}); err != nil {
		t.Fatal(err)
	}
	if _, err = post(read); err == nil {
		t.Fatal("deleted still visible")
	}
	next, err = post(Request{Op: "list"})
	if err != nil || len(next.Meetings) != 1 || next.Meetings[0].ID != other.ID {
		t.Fatal("wrong scope")
	}
}
func TestDamagedRecordDoesNotStopExpiryOrExposeOtherMeetings(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	b, err := Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-time.Hour)
	good := New(stamp)
	good.Add("A", "合成发言", stamp, false)
	if err = b.Seal(good, stamp); err != nil {
		t.Fatal(err)
	}
	bad := token()
	path := filepath.Join(dir, bad+".box")
	if err = os.WriteFile(path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	b, err = Open(dir, key)
	if err != nil {
		t.Fatal("one broken record disabled the archive")
	}
	list, err := b.Manage([]byte(`{"op":"list"}`))
	if err != nil || len(list.Meetings) != 1 || list.Meetings[0].ID == bad {
		t.Fatal("exposed unreadable record or lost intact one")
	}
	if _, err = b.Manage([]byte(`{"op":"remove","id":"` + bad + `"}`)); err == nil {
		t.Fatal("blank grant")
	}
	if _, err = os.Stat(path); err != nil {
		t.Fatal("deleted before expiry")
	}
	b.now = func() time.Time { return stamp.Add(retention + time.Second) }
	b.prune()
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatal("expiry stopped")
	}
}

func TestCapacityMarksPartialAndPreservesAcceptedEntries(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	key := make([]byte, 32)
	b, err := Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, full := range []bool{false, true} {
		r := New(now)
		r.Add("A", "先去公园", now, false)
		if full {
			for i := 1; i <= maxEntries; i++ {
				r.Add("B", "同意", now, false)
			}
		} else {
			r.Add("assistant", strings.Repeat("很", 1201), now, false)
		}
		if err := b.Seal(r, now); err != nil {
			t.Fatal(err)
		}
	}
	b, err = Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	list, err := b.Manage([]byte(`{"op":"list"}`))
	if err != nil || len(list.Meetings) != 2 {
		t.Fatal("reopened archive", err)
	}
	total := 0
	for _, m := range list.Meetings {
		data, _ := json.Marshal(m)
		if !strings.Contains(string(data), `"partial":true`) {
			t.Error("history omitted capacity indicator")
		}
		total += m.Count
	}
	if total != maxEntries+1 {
		t.Fatalf("kept %d", total)
	}
}
