package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"
	"vfs.local/server/app/harness/tasks"
	"vfs.local/server/app/model"
)

func TestSpokenNoteRequiresNoClickAndNeverWritesEarly(t *testing.T) {
	for _, mode := range []string{"hangup", "cancel", "disconnect", "listen", "storage", "expired"} {
		t.Run(mode, func(t *testing.T) {
			s, _, events := deskFixture(t, false)
			dir := t.TempDir()
			if e := os.Chmod(dir, 0700); e != nil {
				t.Fatal(e)
			}
			queue, e := tasks.Open(dir)
			if e != nil {
				t.Fatal(e)
			}
			s.sid, s.workspace, s.jobs = "test-call", true, queue
			_, r, err := s.startReply(&speech{id: "explicit", epoch: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer r.stop()
			r.scope = &model.Scope{Allow: true, Tasks: true}
			if mode == "storage" {
				if e := os.Rename(dir, dir+".moved"); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "listen" {
				s.policy = "listen_only"
			}
			if mode == "expired" {
				s.origin++
			}
			d := tasks.Draft{Kind: "save_note", Text: "周末散步", AfterHangup: true}
			applied := make(chan bool, 1)
			if err := s.apply(update{owner: r, draft: &d, noteResult: applied}); err != nil {
				t.Fatal(err)
			}
			if s.offer != nil {
				t.Fatal("unnecessary UI approval")
			}
			if mode == "listen" || mode == "expired" || mode == "storage" {
				if len(queue.List()) != 0 || len(applied) > 0 && <-applied {
					t.Fatal("accepted without a receipt")
				}
				return
			}
			select {
			case ok := <-applied:
				if !ok {
					t.Fatal("not accepted")
				}
			case <-time.After(time.Second):
				t.Fatal("no receipt")
			}
			proof := queue.List()
			if len(proof) != 1 || proof[0].State != "waiting" || (*events)[len(*events)-1]["type"] != "task.accepted" {
				t.Fatal("no waiting event")
			}
			if files, err := os.ReadDir(filepath.Join(dir, "成果")); err != nil || len(files) > 0 {
				t.Fatal("early write")
			}
			if mode == "cancel" && !queue.Cancel(proof[0].ID) {
				t.Fatal("cancel")
			}
			reason := "hangup"
			if mode == "disconnect" {
				reason = "disconnect"
			}
			if e := s.control("conversation.end", fields{"reason": reason}); e != nil {
				t.Fatal(e)
			}
			want := map[string]string{"hangup": "scheduled", "cancel": "cancelled", "disconnect": "interrupted"}[mode]
			if got := queue.List()[0].State; got != want {
				t.Fatal(got, want)
			}
		})
	}
}
