// Package tasks runs the single-user Mac workspace's approved notes and timers.
// A report with a third-party destination still belongs to the A2 report ledger.
package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type Draft struct {
	Kind        string `json:"kind"`
	Text        string `json:"text,omitempty"`
	AfterHangup bool   `json:"after_hangup,omitempty"`
	Seconds     int    `json:"seconds,omitempty"`
}

func (d Draft) Valid() bool {
	switch d.Kind {
	case "save_note":
		return strings.TrimSpace(d.Text) != "" && utf8.ValidString(d.Text) && len(d.Text) <= 1500 && d.Seconds == 0
	case "set_timer":
		return d.Text == "" && d.Seconds > 0 && d.Seconds <= 86400 && !d.AfterHangup
	}
	return false
}

// Status is safe to show to the desktop. It never contains the note.
type Status struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	State string `json:"state"`
	Due   int64  `json:"due,omitempty"`
	At    int64  `json:"created_ms,omitempty"`
}

type record struct {
	Status
	Call    string
	Created int64
	Binding string
	Text    string `json:",omitempty"`
	Digest  string `json:",omitempty"`
}

type Queue struct {
	mu    sync.Mutex
	dir   string
	items map[string]record
}

func Open(dir string) (*Queue, error) {
	if err := os.MkdirAll(filepath.Join(dir, "成果"), 0700); err != nil {
		return nil, err
	}
	for _, path := range []string{dir, filepath.Join(dir, "成果")} {
		if info, err := os.Lstat(path); err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("private task workspace required")
		}
	}
	q := &Queue{dir: dir, items: make(map[string]record)}
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		var r record
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &r) != nil || r.ID+".json" != filepath.Base(path) || len(r.ID) != 24 {
			return nil, errors.New("invalid task receipt")
		}
		if _, err := hex.DecodeString(r.ID); err != nil {
			return nil, errors.New("invalid task id")
		}
		q.items[r.ID] = r
		// The previous process can no longer prove a pending call's end reason.
		if r.State == "waiting" {
			r.State = "interrupted"
			if err := q.save(r); err != nil {
				return nil, err
			}
		}
	}
	return q, nil
}

func digest(raw []byte) string { v := sha256.Sum256(raw); return hex.EncodeToString(v[:]) }

func (q *Queue) Accept(call, operation string, d Draft) (Status, error) {
	if call == "" || operation == "" || !d.Valid() {
		return Status{}, errors.New("invalid proposal")
	}
	id := digest([]byte(call + "\x00" + operation))[:24]
	raw, _ := json.Marshal(d)
	binding := digest(raw)
	q.mu.Lock()
	defer q.mu.Unlock()
	if old, ok := q.items[id]; ok {
		if old.Binding != binding {
			return Status{}, errors.New("approval changed")
		}
		return old.Status, nil
	}
	now := time.Now()
	r := record{Status: Status{ID: id, Kind: d.Kind, State: "scheduled"}, Created: now.UnixNano(), Call: call, Text: d.Text, Binding: binding}
	if d.AfterHangup {
		r.State = "waiting"
	}
	if d.Kind == "set_timer" {
		r.Due = now.Add(time.Duration(d.Seconds) * time.Second).UnixMilli()
	}
	if d.Kind == "save_note" {
		r.Digest = digest([]byte(d.Text))
	}
	return r.Status, q.save(r)
}

// Only the current call's identical, still pending note can replace a
// repeated proposal. No note text leaves the ledger.
func (q *Queue) WaitingNote(call, text string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.items {
		if r.Call == call && r.State == "waiting" && r.Kind == "save_note" && r.Text == text {
			return true
		}
	}
	return false
}

func (q *Queue) End(call string, explicit bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	var failures error
	for _, r := range q.items {
		if r.Call != call || r.State != "waiting" {
			continue
		}
		r.State = "interrupted"
		if explicit {
			r.State = "scheduled"
		}
		if err := q.save(r); err != nil {
			// Each approval is independent. A failed receipt must not suppress another.
			failures = errors.Join(failures, err)
		}
	}
	return failures
}

func (q *Queue) Cancel(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	r, ok := q.items[id]
	if !ok || r.State != "waiting" && r.State != "scheduled" {
		return false
	}
	r.State = "cancelled"
	return q.save(r) == nil
}

func (q *Queue) List() []Status {
	q.mu.Lock()
	defer q.mu.Unlock()
	ids := make([]string, 0, len(q.items))
	for id := range q.items {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		if q.items[a].Created > q.items[b].Created {
			return -1
		}
		if q.items[a].Created < q.items[b].Created {
			return 1
		}
		return strings.Compare(a, b)
	})
	out := make([]Status, 0, len(ids))
	for _, id := range ids {
		status := q.items[id].Status
		status.At = q.items[id].Created / int64(time.Millisecond)
		out = append(out, status)
	}
	return out
}

func (q *Queue) Run(ctx context.Context) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			q.tick(now)
		}
	}
}

func (q *Queue) tick(now time.Time) {
	q.mu.Lock()
	var ready []record
	for _, item := range q.items {
		if item.State == "running" || item.State == "scheduled" && item.Due <= now.UnixMilli() {
			ready = append(ready, item)
		}
	}
	q.mu.Unlock()
	for _, r := range ready {
		q.mu.Lock()
		if q.items[r.ID].State != r.State {
			q.mu.Unlock()
			continue
		}
		recovering := r.State == "running"
		r.State = "running"
		if !recovering && q.save(r) != nil {
			q.mu.Unlock()
			continue
		}
		q.mu.Unlock()
		r.State = "done"
		if r.Kind == "save_note" && !q.publish(r, recovering) {
			r.State = "failed"
		}
		q.mu.Lock()
		// Persist failure too. If this fails the next tick reconciles the exact same file.
		_ = q.save(r)
		q.mu.Unlock()
	}
}

func (q *Queue) publish(r record, recovering bool) bool {
	dir := filepath.Join(q.dir, "成果")
	path := filepath.Join(dir, r.ID+".txt")
	if !recovering {
		if digest([]byte(r.Text)) != r.Digest {
			return false
		}
		if err := commit(path, []byte(r.Text), true); err != nil {
			return false
		}
	}
	// After a crash never re-create an absent output. The user may have moved it.
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1500 {
		return false
	}
	b, err := os.ReadFile(path)
	return err == nil && digest(b) == r.Digest
}

func (q *Queue) save(r record) error {
	if r.State != "scheduled" && r.State != "waiting" && r.State != "running" {
		r.Text = ""
	}
	b, _ := json.Marshal(r)
	if err := commit(filepath.Join(q.dir, r.ID+".json"), b, false); err != nil {
		return err
	}
	q.items[r.ID] = r
	return nil
}

func commit(path string, data []byte, exclusive bool) error {
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if exclusive {
		err = os.Link(file.Name(), path)
	} else {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}
