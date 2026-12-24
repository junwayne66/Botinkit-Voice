package access

import (
	"context"
	"maps"
	"time"
)

type AccessChanged struct {
	EventID      string    `json:"event_id"`
	Subject      string    `json:"subject"`
	Workspace    string    `json:"workspace"`
	Purpose      string    `json:"purpose"`
	ScopeVersion int64     `json:"scope_version"`
	Reason       string    `json:"reason"`
	AffectedRefs []string  `json:"affected_refs"`
	EffectiveAt  time.Time `json:"effective_at"`
}

type CleanupAction struct {
	Target string `json:"target"`
	Action string `json:"action"`
}

type AccessReceipt struct {
	CleanupAction
	EventID      string `json:"event_id"`
	ScopeVersion int64  `json:"scope_version"`
	Status       string `json:"status"`
	ProofRef     string `json:"proof_ref"`
}

type cleanupEvent struct {
	call     string
	change   AccessChanged
	receipts map[CleanupAction]AccessReceipt
}

// RecordReceipt retrieves the responsible target's evidence through the host.
func (i *Ingress) RecordReceipt(ctx context.Context, eventID string, action CleanupAction) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if action.Target == "" || action.Action == "" {
		return ErrDenied
	}
	i.mu.Lock()
	event := i.changes[eventID]
	_, applicable := event.receipts[action]
	i.mu.Unlock()
	if !applicable {
		return ErrDenied
	}
	receipt, err := i.host.AccessReceipt(ctx, eventID, action)
	if err != nil {
		return err
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if receipt.EventID != eventID || receipt.ScopeVersion != event.change.ScopeVersion ||
		receipt.CleanupAction != action || receipt.ProofRef == "" {
		return ErrDenied
	}
	switch receipt.Status {
	case "pending", "failed", "confirmed":
	default:
		return ErrDenied
	}
	if event.receipts[action].Status != "confirmed" {
		event.receipts[action] = receipt
	}
	return nil
}

// CleanupProgress returns a snapshot of the event's applicable actions. An
// action with no receipt has a zero value. Complete covers only this event.
func (i *Ingress) CleanupProgress(eventID string) (receipts map[CleanupAction]AccessReceipt, complete bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	receipts = maps.Clone(i.changes[eventID].receipts)
	complete = len(receipts) > 0
	for _, receipt := range receipts {
		if receipt.Status != "confirmed" {
			complete = false
			break
		}
	}
	return receipts, complete
}
