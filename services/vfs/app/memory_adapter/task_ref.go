package memoryadapter

import (
	"strings"
	"time"

	"vfs.local/memory"
	"vfs.local/server/app/access"
)

// TaskRef is the C07 locator kept in the call's working memory. The host must
// check current task and source permissions at the ledger before using it.
type TaskRef struct {
	TaskID        string    `json:"task_id"`
	TaskVersion   int64     `json:"task_version"`
	ScopeRef      string    `json:"scope_ref"`
	RetainUntil   time.Time `json:"retain_until"`
	ReportID      string    `json:"report_id,omitempty"`
	ReportVersion int64     `json:"report_version,omitempty"`
}

// RememberTaskRef accepts an authorized locator from the trusted host.
func (a *Adapter) RememberTaskRef(ref TaskRef) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if a.closed || !now.Before(a.binding.RetainUntil) || a.scope.Check("memory.write") != nil {
		return access.ErrDenied
	}
	if strings.TrimSpace(ref.TaskID) == "" || ref.TaskVersion < 1 || strings.TrimSpace(ref.ScopeRef) == "" ||
		ref.RetainUntil.IsZero() || ref.ReportVersion < 0 ||
		(ref.ReportID == "") != (ref.ReportVersion == 0) ||
		(ref.ReportID != "" && strings.TrimSpace(ref.ReportID) == "") {
		return memory.ErrInvalid
	}
	if !now.Before(ref.RetainUntil) {
		return access.ErrDenied
	}
	for id, stored := range a.taskRefs {
		if !now.Before(stored.RetainUntil) {
			delete(a.taskRefs, id)
		}
	}
	if a.taskRefs == nil {
		a.taskRefs = make(map[string]TaskRef)
	}
	a.taskRefs[ref.TaskID] = ref
	return nil
}

// TaskRef returns a locator to the trusted host for a fresh ledger lookup.
func (a *Adapter) TaskRef(taskID string) (TaskRef, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.readable() {
		return TaskRef{}, access.ErrDenied
	}
	ref := a.taskRefs[taskID]
	if !time.Now().Before(ref.RetainUntil) {
		delete(a.taskRefs, taskID)
		return TaskRef{}, access.ErrDenied
	}
	return ref, nil
}
