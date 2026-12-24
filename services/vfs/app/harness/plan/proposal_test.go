package plan

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func proposalFixture(t *testing.T, name string, dest any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../../../../../contracts/v1/cases", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, dest); err != nil {
		t.Fatal(err)
	}
}

func proposalFixtureWork(t *testing.T) ProposalWorkRequest {
	t.Helper()
	var fixture struct {
		Valid         []json.RawMessage
		IntentRecords map[string]int `json:"intent_records"`
	}
	proposalFixture(t, "C03", &fixture)
	var req ProposalWorkRequest
	if err := json.Unmarshal(fixture.Valid[fixture.IntentRecords["work_request"]], &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func proposalFixtureTools(t *testing.T) []ProposalTool {
	t.Helper()
	var fixture struct {
		Direct struct{ Valid []json.RawMessage }
	}
	proposalFixture(t, "C06", &fixture)
	var tools []ProposalTool
	for _, raw := range fixture.Direct.Valid {
		var reg struct {
			ProposalToolPin
			Effect string
		}
		if err := json.Unmarshal(raw, &reg); err != nil {
			t.Fatal(err)
		}
		switch reg.Ref {
		case "file@1", "lookup@1":
			if reg.Effect != "read" {
				continue
			}
			tools = append(tools, ProposalTool{
				ProposalToolPin: reg.ProposalToolPin,
				Effect:          reg.Effect,
				Purposes:        []string{"read_reference"},
				Validate: func(args map[string]string, evidence []ProposalEvidenceRef) bool {
					return len(args) == 2 && args["quarter"] == "2026-Q1" && args["ref"] == "alpha@1" &&
						len(evidence) == 1 && evidence[0] == (ProposalEvidenceRef{Ref: "alpha", Version: 1})
				},
			})
		case "report@1":
			if reg.Effect != "write" {
				continue
			}
			tools = append(tools, ProposalTool{
				ProposalToolPin: reg.ProposalToolPin,
				Effect:          reg.Effect,
				Purposes:        []string{"make_report", "preview_change"},
				Validate: func(args map[string]string, _ []ProposalEvidenceRef) bool {
					return len(args) == 1 && (args["quarter"] == "Q1" || args["quarter"] == "Q2")
				},
			})
		}
	}
	if len(tools) != 3 {
		t.Fatalf("expected three C06 registrations, got %d", len(tools))
	}
	return tools
}

func proposalAuthorization(req ProposalWorkRequest, pins ...ProposalToolPin) ProposalAuthorization {
	return ProposalAuthorization{
		Key: req.Key, DecisionID: req.DecisionID, Purpose: req.Purpose, Permitted: true,
		Evidence: req.VisibleEvidence, Dependencies: req.Dependencies, Tools: pins,
	}
}

func TestProposalC03WorkRequestBlocksMissingAndHold(t *testing.T) {
	req := proposalFixtureWork(t)
	p := NewProposalPlanner(proposalFixtureTools(t),
		func(context.Context, ProposalKey, string) (ProposalAuthorization, error) {
			t.Fatal("blocked request reached evidence")
			return ProposalAuthorization{}, nil
		},
		func(context.Context, ProposalToolPin, string) (map[string]string, error) {
			t.Fatal("blocked request reached planning")
			return nil, nil
		},
	)
	p.now = func() time.Time { return req.Key.Deadline.Add(-time.Second) }
	if out, err := p.Plan(context.Background(), req); !errors.Is(err, ProposalUncertain) || out.Kind != "" {
		t.Fatalf("incomplete C03 request got %+v, %v", out, err)
	}
	req.Key.RequestID = "resolved-time"
	req.Missing = nil
	if out, err := p.Plan(context.Background(), req); !errors.Is(err, ProposalDenied) || out.Kind != "" {
		t.Fatalf("resolving parameters lifted hold: %+v, %v", out, err)
	}
	req.Key.RequestID, req.Purpose = "uncertain-hold", "read_reference"
	req.Restrictions[0].Uncertainty = "partial"
	if out, err := p.Plan(context.Background(), req); !errors.Is(err, ProposalUncertain) || out.Kind != "" {
		t.Fatalf("uncertain restriction = %+v, %v", out, err)
	}
}

func TestProposalC05CorrectionAndReplay(t *testing.T) {
	var fixture struct {
		Direct struct {
			Valid []struct {
				Proposal struct {
					ToolRef      string `json:"tool_ref"`
					TurnID       string `json:"turn_id"`
					Revision     int64
					IntentID     string            `json:"intent_id"`
					ScopeVersion int64             `json:"scope_version"`
					Arguments    map[string]string `json:"args"`
				}
			}
		}
	}
	proposalFixture(t, "C05", &fixture)
	want := fixture.Direct.Valid[0].Proposal
	req := proposalFixtureWork(t)
	req.Purpose, req.Missing, req.Restrictions = "make_report", nil, nil
	req.Key.TurnID, req.Key.IntentID = "t1", want.IntentID
	req.Key.Revision, req.Key.ScopeVersion = want.Revision, want.ScopeVersion
	req.Input = "Q1"
	tools := proposalFixtureTools(t)
	a := proposalAuthorization(req, tools[2].ProposalToolPin)
	reads, suggestions := 0, 0
	p := NewProposalPlanner(tools,
		func(_ context.Context, _ ProposalKey, _ string) (ProposalAuthorization, error) {
			reads++
			return a, nil
		},
		func(_ context.Context, _ ProposalToolPin, input string) (map[string]string, error) {
			suggestions++
			return map[string]string{"quarter": input}, nil
		},
	)
	p.now = func() time.Time { return req.Key.Deadline.Add(-time.Second) }
	old, err := p.Plan(context.Background(), req)
	if err != nil || old.Args["quarter"] != "Q1" {
		t.Fatalf("first proposal = %+v, %v", old, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Plan(ctx, req); !errors.Is(err, ProposalCanceled) {
		t.Fatalf("canceled read = %v", err)
	}
	if next, err := p.Plan(context.Background(), req); err != nil || next.ArgsDigest != old.ArgsDigest || suggestions != 1 {
		t.Fatalf("canceled read invalidated a delivered proposal: %v, suggestions=%d", err, suggestions)
	}

	correction := req
	correction.Key.RequestID, correction.Key.TurnID, correction.DecisionID = "correction", want.TurnID, "decision-2"
	correction.Input = want.Arguments["quarter"]
	a = proposalAuthorization(correction, tools[2].ProposalToolPin)
	got, err := p.Plan(context.Background(), correction)
	if err != nil || got.Kind != "Proposal" || got.Key != correction.Key || got.DecisionID != correction.DecisionID ||
		got.Tool.Ref != want.ToolRef || got.Tool.Contract != tools[2].Contract || !reflect.DeepEqual(got.Args, want.Arguments) ||
		len(got.ArgsDigest) != 64 || got.ArgsDigest == old.ArgsDigest || !reflect.DeepEqual(got.Evidence, req.VisibleEvidence) ||
		!reflect.DeepEqual(got.Dependencies, req.Dependencies) {
		t.Fatalf("corrected proposal = %+v, %v", got, err)
	}

	got.Args["quarter"] = "Q4"
	got.Evidence[0].Version++
	got.Dependencies[0] = "changed"
	replayed, err := p.Plan(context.Background(), correction)
	if err != nil || !reflect.DeepEqual(replayed.Args, want.Arguments) ||
		!reflect.DeepEqual(replayed.Evidence, req.VisibleEvidence) || !reflect.DeepEqual(replayed.Dependencies, req.Dependencies) || suggestions != 2 {
		t.Fatalf("replay = %+v, %v, suggestions = %d", replayed, err, suggestions)
	}
	changed := correction
	changed.Input = "Q3"
	before := reads
	if out, err := p.Plan(context.Background(), changed); !errors.Is(err, ProposalConflict) || out.Kind != "" || reads != before {
		t.Fatalf("changed request = %+v, %v, reads = %d", out, err, reads)
	}
	if out, err := p.Plan(context.Background(), req); !errors.Is(err, ProposalStale) || out.Kind != "" || suggestions != 2 {
		t.Fatalf("superseded request = %+v, %v, suggestions = %d", out, err, suggestions)
	}
}

func TestProposalC06Matching(t *testing.T) {
	base := proposalFixtureWork(t)
	base.Purpose, base.Missing = "read_reference", nil
	base.VisibleEvidence = []ProposalEvidenceRef{{Ref: "alpha", Version: 1}}
	tools := proposalFixtureTools(t)
	file, mcp := tools[1].ProposalToolPin, tools[0].ProposalToolPin
	tests := []struct {
		name      string
		pins      []ProposalToolPin
		change    func(*ProposalWorkRequest, *ProposalAuthorization)
		wantTool  string
		want      error
		wantReads int
		wantModel int
	}{
		{name: "custom", pins: []ProposalToolPin{file}, wantTool: "file@1", wantReads: 2, wantModel: 1},
		{name: "mcp", pins: []ProposalToolPin{mcp}, wantTool: "lookup@1", wantReads: 2, wantModel: 1},
		{name: "ambiguous", pins: []ProposalToolPin{file, mcp}, want: ProposalUncertain, wantReads: 1},
		{name: "no tool permission", want: ProposalDenied, wantReads: 1},
		{name: "no purpose permission", pins: []ProposalToolPin{file}, want: ProposalDenied, wantReads: 1,
			change: func(_ *ProposalWorkRequest, a *ProposalAuthorization) { a.Permitted = false }},
		{name: "stale scope", pins: []ProposalToolPin{file}, want: ProposalStale, wantReads: 1,
			change: func(_ *ProposalWorkRequest, a *ProposalAuthorization) { a.Key.ScopeVersion++ }},
		{name: "stale policy", pins: []ProposalToolPin{file}, want: ProposalStale, wantReads: 1,
			change: func(_ *ProposalWorkRequest, a *ProposalAuthorization) { a.Key.PolicyVersion++ }},
		{name: "unapproved evidence version", pins: []ProposalToolPin{file}, want: ProposalDenied, wantReads: 1,
			change: func(_ *ProposalWorkRequest, a *ProposalAuthorization) {
				a.Evidence = []ProposalEvidenceRef{{Ref: "alpha", Version: 2}}
			}},
		{name: "unresolved dependency", pins: []ProposalToolPin{file}, want: ProposalUncertain, wantReads: 1,
			change: func(_ *ProposalWorkRequest, a *ProposalAuthorization) { a.Dependencies = nil }},
		{name: "tool definition changed", pins: []ProposalToolPin{file}, want: ProposalStale, wantReads: 1,
			change: func(_ *ProposalWorkRequest, a *ProposalAuthorization) { a.Tools[0].Contract = mcp.Contract + "updated" }},
		{name: "no registered match", pins: []ProposalToolPin{file}, want: ProposalUncertain,
			change: func(r *ProposalWorkRequest, a *ProposalAuthorization) { r.Purpose, a.Purpose = "unknown", "unknown" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			a := proposalAuthorization(req, tc.pins...)
			if tc.change != nil {
				tc.change(&req, &a)
			}
			reads, suggestions := 0, 0
			p := NewProposalPlanner(tools,
				func(context.Context, ProposalKey, string) (ProposalAuthorization, error) {
					reads++
					return a, nil
				},
				func(context.Context, ProposalToolPin, string) (map[string]string, error) {
					suggestions++
					return map[string]string{"ref": "alpha@1", "quarter": "2026-Q1"}, nil
				},
			)
			p.now = func() time.Time { return req.Key.Deadline.Add(-time.Second) }
			got, err := p.Plan(context.Background(), req)
			if !errors.Is(err, tc.want) || got.Tool.Ref != tc.wantTool ||
				(tc.want != nil && got.Kind != "") || reads != tc.wantReads || suggestions != tc.wantModel {
				t.Fatalf("proposal = %+v, %v, reads = %d, suggestions = %d", got, err, reads, suggestions)
			}
		})
	}
}

func TestProposalDropsLateCandidate(t *testing.T) {
	for _, reason := range []ProposalFailure{ProposalCanceled, ProposalTimeout, ProposalStale, ProposalDenied, ProposalUncertain} {
		t.Run(string(reason), func(t *testing.T) {
			req := proposalFixtureWork(t)
			req.Purpose, req.Missing, req.Restrictions = "make_report", nil, nil
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tools := proposalFixtureTools(t)
			a := proposalAuthorization(req, tools[2].ProposalToolPin)
			now := req.Key.Deadline.Add(-time.Second)
			suggestions := 0
			p := NewProposalPlanner(tools,
				func(context.Context, ProposalKey, string) (ProposalAuthorization, error) { return a, nil },
				func(context.Context, ProposalToolPin, string) (map[string]string, error) {
					suggestions++
					switch reason {
					case ProposalCanceled:
						cancel()
					case ProposalTimeout:
						now = req.Key.Deadline
					case ProposalStale:
						a.Key.ConnectionGeneration++
					case ProposalDenied:
						a.Permitted = false
					case ProposalUncertain:
						return map[string]string{"quarter": "unknown"}, nil
					}
					return map[string]string{"quarter": "Q2"}, nil
				},
			)
			p.now = func() time.Time { return now }
			got, err := p.Plan(ctx, req)
			if !errors.Is(err, reason) || got.Kind != "" || suggestions != 1 {
				t.Fatalf("late candidate = %+v, %v, suggestions = %d", got, err, suggestions)
			}
			if reason == ProposalCanceled {
				got, err := p.Plan(context.Background(), req)
				if !errors.Is(err, reason) || got.Kind != "" || suggestions != 1 {
					t.Fatalf("canceled replay = %+v, %v, suggestions = %d", got, err, suggestions)
				}
			}
		})
	}
}

func TestProposalCancellationSurvivesPermissionChange(t *testing.T) {
	req := proposalFixtureWork(t)
	req.Purpose, req.Missing, req.Restrictions = "make_report", nil, nil
	tools := proposalFixtureTools(t)
	a := proposalAuthorization(req, tools[2].ProposalToolPin)
	a.Permitted, a.Canceled = false, true
	p := NewProposalPlanner(tools,
		func(context.Context, ProposalKey, string) (ProposalAuthorization, error) { return a, nil },
		func(context.Context, ProposalToolPin, string) (map[string]string, error) {
			t.Fatal("canceled work reached planning")
			return nil, nil
		},
	)
	p.now = func() time.Time { return req.Key.Deadline.Add(-time.Second) }
	if out, err := p.Plan(context.Background(), req); !errors.Is(err, ProposalCanceled) || out.Kind != "" {
		t.Fatalf("canceled and revoked = %+v, %v", out, err)
	}
	a.Permitted, a.Canceled = true, false
	if out, err := p.Plan(context.Background(), req); !errors.Is(err, ProposalCanceled) || out.Kind != "" {
		t.Fatalf("replay after permission restored = %+v, %v", out, err)
	}
}
