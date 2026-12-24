package tasks

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// Manage serves the authenticated native task panel. The dialogue model only
// receives Status values, never this readback port, file data or cancellation.
func (q *Queue) Manage(raw []byte) (any, error) {
	var req struct{ Op, ID string }
	invalid := errors.New("invalid task request")
	if json.Unmarshal(raw, &req) != nil {
		return nil, invalid
	}
	switch req.Op {
	case "list":
		items := q.List()
		return map[string]any{"tasks": items[:min(60, len(items))]}, nil
	case "cancel":
		return map[string]bool{"cancelled": q.Cancel(req.ID)}, nil
	case "read":
		q.mu.Lock()
		r, ok := q.items[req.ID]
		q.mu.Unlock()
		if !ok || r.State != "done" || r.Kind != "save_note" {
			return nil, invalid
		}
		path := filepath.Join(q.dir, "成果", r.ID+".txt")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1500 {
			return nil, invalid
		}
		b, err := os.ReadFile(path)
		if err != nil || digest(b) != r.Digest {
			return nil, invalid
		}
		return map[string]string{"text": string(b)}, nil
	}
	return nil, invalid
}
