package tasks

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestExplicitHangupOnlyAndRecovery(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := Draft{Kind: "save_note", Text: "周末见", AfterHangup: true}
	task, err := q.Accept("call", "operation", p)
	if err != nil || task.State != "waiting" {
		t.Fatal(task, err)
	}
	if again, err := q.Accept("call", "operation", p); err != nil || again.ID != task.ID || len(q.List()) != 1 {
		t.Fatal("duplicate")
	}
	p.Text = "改写"
	if _, err := q.Accept("call", "operation", p); err == nil {
		t.Fatal("rebound intent")
	}
	q.End("another", true)
	q.tick(time.Now().Add(time.Hour))
	if q.List()[0].State != "waiting" {
		t.Fatal("wrong hangup")
	}
	q.End("call", false)
	if q.List()[0].State != "interrupted" {
		t.Fatal("disconnect treated as approval")
	}
	p.Text = "周日十点"
	accepted, err := q.Accept("next", "next-operation", p)
	if err != nil {
		t.Fatal(err)
	}
	q.End("next", true)
	q, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	q.tick(time.Now())
	items, err := os.ReadDir(filepath.Join(dir, "成果"))
	if err != nil || len(items) != 1 || items[0].Name() != accepted.ID+".txt" {
		t.Fatal(items, err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "成果", items[0].Name()))
	if string(b) != p.Text || q.List()[0].State != "done" {
		t.Fatal("no durable receipt")
	}
	q.tick(time.Now())
	if len(q.List()) != 2 {
		t.Fatal("double execution")
	}
}
func TestTimersSurviveRestartAndCancel(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	timer := Draft{Kind: "set_timer", Seconds: 1}
	item, err := q.Accept("call", "one", timer)
	if err != nil {
		t.Fatal(err)
	}
	if !q.Cancel(item.ID) {
		t.Fatal("cancel")
	}
	if _, err := q.Accept("call", "two", timer); err != nil {
		t.Fatal(err)
	}
	q, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go q.Run(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && q.List()[0].State != "scheduled" {
		time.Sleep(time.Millisecond)
	}
	for time.Now().Before(deadline) && q.List()[0].State != "done" {
		time.Sleep(30 * time.Millisecond)
	}
	if q.List()[0].State != "done" || q.List()[1].State != "cancelled" {
		t.Fatal(q.List())
	}
}
func TestNoClobberOrSyntheticHangup(t *testing.T) {
	dir := t.TempDir()
	q, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	job, _ := q.Accept("a", "save", Draft{Kind: "save_note", Text: "replacement"})
	path := filepath.Join(dir, "成果", job.ID+".txt")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	q.tick(time.Now())
	if b, _ := os.ReadFile(path); string(b) != "original" || q.List()[0].State != "failed" {
		t.Fatal("overwritten or false success")
	}
	_, _ = q.Accept("b", "hang", Draft{Kind: "save_note", Text: "excluded", AfterHangup: true})
	q, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	q.tick(time.Now())
	if q.List()[0].State != "interrupted" {
		t.Fatal("restart is not hangup")
	}
}
