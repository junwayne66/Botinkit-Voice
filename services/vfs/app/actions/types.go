// Package actions owns report approvals, durable operations and notification evidence.
// Only trusted callers issue drafts, operation receipts and channel receipts.
package actions

import "errors"

var (
	ErrDenied    = errors.New("access denied")
	ErrInvalid   = errors.New("invalid action")
	ErrConflict  = errors.New("revision conflict")
	ErrAbandoned = errors.New("proposal unavailable")
	ErrCrossCall = errors.New("cross_call_not_authorized")
	ErrPending   = errors.New("no work ready")
	ErrUnknown   = errors.New("result-unknown")
	ErrStorage   = errors.New("action store unavailable")
	ErrBusy      = errors.New("task capacity exhausted")
)

// BaseRevision names the last proposal in this intent, independent of ASR revision.
type Draft struct {
	CallID       string            `json:"call_id"`
	IntentID     string            `json:"intent_id"`
	TurnID       string            `json:"turn_id"`
	Revision     int64             `json:"revision"`
	BaseRevision int64             `json:"base_revision"`
	ToolRef      string            `json:"tool_ref"`
	Contract     string            `json:"contract"`
	Args         map[string]string `json:"args"`
	Sources      []string          `json:"sources"`
	Destination  string            `json:"destination"`
	Target       string            `json:"target,omitempty"`
}

type Proposal struct {
	Draft
	ProposalID     string `json:"proposal_id"`
	IntentRevision int64  `json:"intent_revision"`
	ArgsDigest     string `json:"args_digest"`
	ScopeVersion   int64  `json:"scope_version"`
	OperationID    string `json:"operation_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

type Approval struct {
	ProposalID        string `json:"proposal_id"`
	IntentRevision    int64  `json:"intent_revision"`
	Revision          int64  `json:"revision"`
	ArgsDigest        string `json:"args_digest"`
	Contract          string `json:"contract"`
	Device            string `json:"device"`
	ScopeVersion      int64  `json:"scope_version"`
	ExpiresAt         int64  `json:"expires_at"`
	ContinueAfterCall bool   `json:"continue_after_call"`
}

type Task struct {
	Proposal
	TaskID          string     `json:"task_id"`
	StepID          string     `json:"step_id"`
	State           string     `json:"state"`
	TaskVersion     int64      `json:"task_version"`
	LeaseVersion    int64      `json:"lease_version"`
	DispatchCount   int64      `json:"dispatch_count"`
	BusinessVersion int64      `json:"business_version"`
	AcceptedAt      int64      `json:"accepted_at"`
	CancelRequested bool       `json:"cancel_requested"`
	Report          *ReportRef `json:"report,omitempty"`
	ProofRef        string     `json:"proof_ref,omitempty"`
}

// The adapter verifies readback and provenance. The ledger checks the binding
// before committing the reference, a single terminal fact and the outbox row.
type ReportRef struct {
	ReportID    string `json:"report_id"`
	OperationID string `json:"operation_id"`
	Subject     string `json:"subject"`
	Workspace   string `json:"workspace"`
	Version     int64  `json:"version"`
	Digest      string `json:"digest"`
	Size        int64  `json:"size"`
	Location    string `json:"location"`
	Verified    bool   `json:"verified"`
}

type Receipt struct {
	TaskID          string     `json:"task_id"`
	StepID          string     `json:"step_id"`
	OperationID     string     `json:"operation_id"`
	IdempotencyKey  string     `json:"idempotency_key"`
	ReceiptID       string     `json:"receipt_id"`
	Provider        string     `json:"provider"`
	Revision        int64      `json:"revision"`
	BusinessVersion int64      `json:"business_version"`
	Status          string     `json:"status"`
	ProofRef        string     `json:"proof_ref"`
	Report          *ReportRef `json:"report,omitempty"`
}

type Notification struct {
	NotificationID string `json:"notification_id"`
	TaskID         string `json:"task_id"`
	TaskVersion    int64  `json:"task_version"`
	Target         string `json:"target,omitempty"`
	State          string `json:"state"`
	Attempts       int64  `json:"attempts"`
	SubmittedAt    int64  `json:"submitted_at,omitempty"`
	DisplayedAt    int64  `json:"displayed_at,omitempty"`
	ProofRef       string `json:"proof_ref,omitempty"`
}

// Envelope is the complete public payload. Target addressing is out of band.
type Envelope struct {
	NotificationID string `json:"notification_id"`
	TaskVersion    int64  `json:"task_version"`
	Message        string `json:"message"`
}

type Proof struct {
	NotificationID string `json:"notification_id"`
	TaskVersion    int64  `json:"task_version"`
	Target         string `json:"target"`
	Status         string `json:"status"`
	ProofRef       string `json:"proof_ref"`
	ObservedAt     int64  `json:"observed_at"`
}
