package plan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"
)

type ProposalKey struct {
	OriginalCallKey      string    `json:"original_call_key"`
	ConversationID       string    `json:"conversation_id"`
	ConnectionGeneration int64     `json:"connection_generation"`
	InputEpoch           uint16    `json:"input_epoch"`
	TurnID               string    `json:"turnId"`
	Revision             int64     `json:"revision"`
	RequestID            string    `json:"requestId"`
	IntentID             string    `json:"intentId"`
	PolicyVersion        int64     `json:"policyVersion"`
	ScopeVersion         int64     `json:"scopeVersion"`
	Deadline             time.Time `json:"deadline"`
}

type ProposalEvidenceRef struct {
	Ref     string `json:"ref"`
	Version int64  `json:"version"`
}

type ProposalQuote struct {
	Span [2]int `json:"span"`
	Text string `json:"text"`
}

type ProposalRestriction struct {
	Target      string          `json:"target"`
	Purpose     string          `json:"purpose"`
	Evidence    []ProposalQuote `json:"evidence"`
	Uncertainty string          `json:"uncertainty"`
}

type ProposalWorkRequest struct {
	Kind            string                `json:"kind"`
	Key             ProposalKey           `json:"key"`
	DecisionID      string                `json:"decision_id"`
	Purpose         string                `json:"purpose"`
	VisibleEvidence []ProposalEvidenceRef `json:"visible_evidence"`
	Missing         []string              `json:"missing"`
	Input           string                `json:"input"`
	Dependencies    []string              `json:"dependencies"`
	Restrictions    []ProposalRestriction `json:"restrictions"`
}

type ProposalToolPin struct {
	Ref      string `json:"tool_ref"`
	Contract string `json:"contract"`
	ScopeRef string `json:"scope_ref"`
}

type ProposalTool struct {
	ProposalToolPin
	Effect   string
	Purposes []string
	// Validate applies the registered input constraints, including any
	// argument that must bind to a versioned evidence reference.
	Validate func(args map[string]string, evidence []ProposalEvidenceRef) bool
}

// ProposalAuthorization is the current read-only projection for the request.
// Dependency IDs in this projection have satisfied their R3 prerequisites.
type ProposalAuthorization struct {
	Key          ProposalKey
	DecisionID   string
	Purpose      string
	Permitted    bool
	Canceled     bool
	Evidence     []ProposalEvidenceRef
	Dependencies []string
	Tools        []ProposalToolPin
}

type ProposalReadEvidence func(context.Context, ProposalKey, string) (ProposalAuthorization, error)
type ProposalSuggestArgs func(context.Context, ProposalToolPin, string) (map[string]string, error)

// Proposal is a C03 candidate with tool and argument bindings for the local
// caller. The C05 ledger owns intent revisions, approvals and operation keys.
type Proposal struct {
	Kind       string                `json:"kind"`
	Key        ProposalKey           `json:"key"`
	DecisionID string                `json:"decision_id"`
	Evidence   []ProposalEvidenceRef `json:"evidence"`
	Summary    string                `json:"summary"`

	Tool         ProposalToolPin   `json:"-"`
	Args         map[string]string `json:"-"`
	ArgsDigest   string            `json:"-"`
	Dependencies []string          `json:"-"`
}

type ProposalFailure string

func (f ProposalFailure) Error() string { return string(f) }

const (
	ProposalDenied    ProposalFailure = "denied"
	ProposalUncertain ProposalFailure = "uncertain"
	ProposalFailed    ProposalFailure = "failed"
	ProposalTimeout   ProposalFailure = "timeout"
	ProposalCanceled  ProposalFailure = "canceled"
	ProposalStale     ProposalFailure = "stale"
	ProposalConflict  ProposalFailure = "conflict"
)

type proposalReplay struct {
	digest   [32]byte
	result   *Proposal
	canceled bool
}

// ProposalPlanner is scoped to one serialized R3 replay. Context cancellation
// can interrupt the read-only ports during a call.
type ProposalPlanner struct {
	tools   []ProposalTool
	read    ProposalReadEvidence
	suggest ProposalSuggestArgs
	now     func() time.Time
	replays map[[2]string]*proposalReplay
}

func NewProposalPlanner(tools []ProposalTool, read ProposalReadEvidence, suggest ProposalSuggestArgs) *ProposalPlanner {
	return &ProposalPlanner{
		tools: tools, read: read, suggest: suggest, now: time.Now,
		replays: make(map[[2]string]*proposalReplay),
	}
}

func (p *ProposalPlanner) Plan(ctx context.Context, req ProposalWorkRequest) (out Proposal, err error) {
	k := &req.Key
	k.Deadline = k.Deadline.UTC()
	if req.Kind != "WorkRequest" || !proposalNonempty(k.OriginalCallKey, k.ConversationID, k.TurnID, k.RequestID,
		k.IntentID, req.DecisionID, req.Purpose, req.Input) || k.ConnectionGeneration < 1 || k.Revision < 1 ||
		k.PolicyVersion < 1 || k.ScopeVersion < 1 || k.Deadline.IsZero() {
		return Proposal{}, ProposalFailed
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Proposal{}, ProposalFailed
	}
	id := [2]string{k.OriginalCallKey, k.RequestID}
	digest := sha256.Sum256(body)
	replay := p.replays[id]
	if replay == nil {
		replay = &proposalReplay{digest: digest}
		p.replays[id] = replay
	}
	if replay.digest != digest {
		return Proposal{}, ProposalConflict
	}
	defer func() {
		if err == ProposalCanceled && replay.result == nil {
			replay.canceled = true
		}
	}()
	if replay.canceled {
		return Proposal{}, ProposalCanceled
	}
	if err := p.checkTime(ctx, k.Deadline); err != nil {
		return Proposal{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, k.Deadline.Sub(p.now()))
	defer cancel()

	candidates, err := p.match(req)
	if err != nil {
		return Proposal{}, err
	}
	tool, err := p.authorizedTool(ctx, req, candidates)
	if err != nil {
		return Proposal{}, err
	}
	if previous := replay.result; previous != nil {
		if previous.Tool != tool.ProposalToolPin {
			return Proposal{}, ProposalStale
		}
		return previous.clone(), nil
	}
	if p.suggest == nil {
		return Proposal{}, ProposalFailed
	}

	args, suggestErr := p.suggest(ctx, tool.ProposalToolPin, req.Input)
	if err := p.checkTime(ctx, k.Deadline); err != nil {
		return Proposal{}, err
	}
	if suggestErr != nil || len(args) == 0 || !tool.Validate(args, req.VisibleEvidence) {
		return Proposal{}, ProposalUncertain
	}
	current, err := p.authorizedTool(ctx, req, candidates)
	if err != nil {
		return Proposal{}, err
	}
	if current.ProposalToolPin != tool.ProposalToolPin {
		return Proposal{}, ProposalStale
	}
	argBytes, _ := json.Marshal(args)
	argDigest := sha256.Sum256(argBytes)
	result := Proposal{
		Kind: "Proposal", Key: *k, DecisionID: req.DecisionID, Summary: tool.Ref,
		Evidence: append([]ProposalEvidenceRef{}, req.VisibleEvidence...),
		Tool:     tool.ProposalToolPin, Args: maps.Clone(args), ArgsDigest: hex.EncodeToString(argDigest[:]),
		Dependencies: slices.Clone(req.Dependencies),
	}
	replay.result = &result
	return result.clone(), nil
}

func (p *ProposalPlanner) match(req ProposalWorkRequest) ([]ProposalTool, error) {
	for _, restriction := range req.Restrictions {
		if restriction.Purpose == req.Purpose || restriction.Purpose == "*" {
			return nil, ProposalDenied
		}
		if restriction.Uncertainty != "none" {
			return nil, ProposalUncertain
		}
	}
	if len(req.Missing) > 0 {
		return nil, ProposalUncertain
	}
	var candidates []ProposalTool
	for _, tool := range p.tools {
		if !slices.Contains(tool.Purposes, req.Purpose) {
			continue
		}
		if (tool.Effect != "read" && tool.Effect != "write") || tool.Validate == nil ||
			!proposalNonempty(tool.Ref, tool.Contract, tool.ScopeRef) {
			return nil, ProposalFailed
		}
		for _, restriction := range req.Restrictions {
			// A relevant hold cannot be cleared by inferring a different target
			// from the handoff's free-form input.
			if restriction.Target == tool.Ref || restriction.Purpose == tool.Effect ||
				(restriction.Purpose == "dispatch" && tool.Effect == "write") {
				return nil, ProposalDenied
			}
		}
		candidates = append(candidates, tool)
	}
	if len(candidates) == 0 {
		return nil, ProposalUncertain
	}
	return candidates, nil
}

func (p *ProposalPlanner) authorizedTool(ctx context.Context, req ProposalWorkRequest, candidates []ProposalTool) (ProposalTool, error) {
	if p.read == nil {
		return ProposalTool{}, ProposalDenied
	}
	a, readErr := p.read(ctx, req.Key, req.Purpose)
	if err := p.checkTime(ctx, req.Key.Deadline); err != nil {
		return ProposalTool{}, err
	}
	if readErr != nil || a.Purpose != req.Purpose {
		return ProposalTool{}, ProposalDenied
	}
	a.Key.Deadline = a.Key.Deadline.UTC()
	if a.Key != req.Key || a.DecisionID != req.DecisionID {
		return ProposalTool{}, ProposalStale
	}
	if a.Canceled {
		return ProposalTool{}, ProposalCanceled
	}
	if !a.Permitted {
		return ProposalTool{}, ProposalDenied
	}
	for _, ref := range req.VisibleEvidence {
		if !slices.Contains(a.Evidence, ref) {
			return ProposalTool{}, ProposalDenied
		}
	}
	for _, dep := range req.Dependencies {
		if !slices.Contains(a.Dependencies, dep) {
			return ProposalTool{}, ProposalUncertain
		}
	}
	var selected ProposalTool
	var definitionChanged bool
	for _, tool := range candidates {
		if slices.Contains(a.Tools, tool.ProposalToolPin) {
			if selected.Ref != "" {
				return ProposalTool{}, ProposalUncertain
			}
			selected = tool
		} else if slices.ContainsFunc(a.Tools, func(pin ProposalToolPin) bool { return pin.Ref == tool.Ref }) {
			definitionChanged = true
		}
	}
	if selected.Ref != "" {
		return selected, nil
	}
	if definitionChanged {
		return ProposalTool{}, ProposalStale
	}
	return ProposalTool{}, ProposalDenied
}

func (p *ProposalPlanner) checkTime(ctx context.Context, deadline time.Time) error {
	switch {
	case ctx.Err() == context.Canceled:
		return ProposalCanceled
	case ctx.Err() == context.DeadlineExceeded || !p.now().Before(deadline):
		return ProposalTimeout
	default:
		return nil
	}
}

func (r Proposal) clone() Proposal {
	r.Args = maps.Clone(r.Args)
	r.Evidence = append([]ProposalEvidenceRef{}, r.Evidence...)
	r.Dependencies = slices.Clone(r.Dependencies)
	return r
}

func proposalNonempty(values ...string) bool {
	for _, s := range values {
		if strings.TrimSpace(s) == "" {
			return false
		}
	}
	return true
}
