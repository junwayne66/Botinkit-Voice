//go:build cgo

package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/store"
	"vfs.local/server/app/tools"
)

var ctx = context.Background()

type address struct {
	target string
	env    actions.Envelope
}

type controlledReceiver struct {
	sends, lookups []address
	send, lookup   string
	beforeSend     func()
	alterProof     func(actions.Proof) actions.Proof
}

func (r *controlledReceiver) Send(_ context.Context, target string, env actions.Envelope) (actions.Proof, error) {
	r.sends = append(r.sends, address{target, env})
	if r.beforeSend != nil {
		r.beforeSend()
	}
	if r.send == "" {
		return actions.Proof{}, context.DeadlineExceeded
	}
	return r.proof(target, env, r.send, len(r.sends)), nil
}

func (r *controlledReceiver) Lookup(_ context.Context, target string, env actions.Envelope) (actions.Proof, error) {
	r.lookups = append(r.lookups, address{target, env})
	return r.proof(target, env, r.lookup, len(r.lookups)), nil
}

func (r *controlledReceiver) proof(target string, env actions.Envelope, status string, count int) actions.Proof {
	p := evidence(target, env, status, int64(count))
	if r.alterProof != nil {
		return r.alterProof(p)
	}
	return p
}

func evidence(target string, env actions.Envelope, status string, observation int64) actions.Proof {
	return actions.Proof{NotificationID: env.NotificationID, TaskVersion: env.TaskVersion, Target: target,
		Status: status, ProofRef: status + "-" + strconv.FormatInt(observation, 10), ObservedAt: 1800000050000 + observation}
}

type setup struct {
	dir     string
	db      *store.DB
	ledger  *actions.Ledger
	reports *tools.Reports
	scope   access.Scope
	sources []string
	hash    string
	adapter *Adapter
	channel *controlledReceiver
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func contract(t *testing.T, name string, out any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "contracts", "v1", "cases", name+".json"))
	must(t, err)
	must(t, json.Unmarshal(raw, out))
}

func newSetup(t *testing.T) *setup {
	t.Helper()
	var c07 struct {
		Replay []struct {
			Name   string
			Source json.RawMessage
		}
	}
	contract(t, "C07", &c07)
	var doc tools.Document
	for _, c := range c07.Replay {
		if c.Name == "original" {
			must(t, json.Unmarshal(c.Source, &doc))
			break
		}
	}
	body, err := json.Marshal(doc)
	must(t, err)
	file := tools.Files{FS: fstest.MapFS{"source.json": {Data: body}}, Paths: map[string]string{doc.Ref: "source.json"}}
	catalog, err := tools.NewCatalog(map[string]tools.Binding{doc.Ref: {
		ToolSpec: tools.ToolSpec{Name: "file", Version: "1", Kind: "custom", TimeoutMS: 1000}, Source: file,
	}})
	must(t, err)
	s := &setup{dir: t.TempDir(), sources: []string{doc.Ref}, channel: &controlledReceiver{send: "submitted"}}
	s.scope = access.Scope{Subject: "alice", Workspace: "demo", Purpose: "report", Device: "inbox",
		Version: 1, Verified: true, Private: true, ExpiresAt: time.Now().Add(time.Hour),
		Actions: []string{"task.propose", "task.approve", "task.execute", "task.read", "notify.send"},
		Sources: s.sources, Destinations: []string{"reports", "inbox"}}
	s.hash, err = catalog.Contract(s.sources)
	must(t, err)
	s.reports, err = tools.NewReports(catalog, s.dir, "reports", time.Hour)
	must(t, err)
	s.open(t, true)
	t.Cleanup(func() { must(t, s.db.Close()) })
	return s
}

func (s *setup) open(t *testing.T, create bool) {
	t.Helper()
	var err error
	s.db, err = store.Open(filepath.Join(s.dir, "delivery.sqlite"), create)
	must(t, err)
	s.ledger, err = actions.New(s.db)
	must(t, err)
	s.adapter, err = New(s.db, s.ledger, s.reports, s.channel)
	must(t, err)
}

func (s *setup) complete(t *testing.T, status, target string, hangupFirst bool) actions.Task {
	t.Helper()
	origin := s.scope
	origin.Device = "origin"
	p, err := s.ledger.Propose(ctx, origin, actions.Draft{
		CallID: "call", IntentID: "intent", TurnID: "turn", Revision: 1, ToolRef: "report@1",
		Contract: s.hash, Args: map[string]string{"quarter": "2026-Q1"}, Sources: s.sources, Destination: "reports", Target: target,
	})
	must(t, err)
	job, err := s.ledger.Submit(ctx, origin, actions.Approval{
		ProposalID: p.ProposalID, IntentRevision: p.IntentRevision, Revision: p.Revision, ArgsDigest: p.ArgsDigest,
		Contract: p.Contract, Device: origin.Device, ScopeVersion: p.ScopeVersion, ExpiresAt: origin.ExpiresAt.UnixMilli(), ContinueAfterCall: true,
	})
	must(t, err)
	job, err = s.ledger.Claim(ctx, origin, job.TaskID)
	must(t, err)
	if hangupFirst {
		must(t, s.ledger.EndCall(ctx, job.CallID))
	}
	var receipt actions.Receipt
	if status == "succeeded" {
		receipt, err = s.reports.Invoke(ctx, origin, job)
		must(t, err)
	} else {
		receipt = actions.Receipt{TaskID: job.TaskID, StepID: job.StepID, OperationID: job.OperationID,
			IdempotencyKey: job.IdempotencyKey, ReceiptID: "terminal-fixture", Provider: job.ToolRef,
			Revision: job.Revision, BusinessVersion: 1, Status: status, ProofRef: "terminal-evidence"}
	}
	done, err := s.ledger.Record(ctx, origin, receipt)
	must(t, err)
	return done
}

func (s *setup) state(t *testing.T, job actions.Task, want string, attempts int64) actions.Notification {
	t.Helper()
	n, err := s.ledger.Delivery(ctx, s.scope, job.TaskID)
	must(t, err)
	if n.State != want || n.Attempts != attempts {
		t.Fatalf("delivery = %+v, want %s after %d attempts", n, want, attempts)
	}
	s.checkTerminal(t, job)
	return n
}

func (s *setup) checkTerminal(t *testing.T, job actions.Task) {
	t.Helper()
	current, err := s.ledger.Get(ctx, s.scope, job.TaskID)
	must(t, err)
	if !reflect.DeepEqual(current, job) {
		t.Fatalf("terminal changed from %+v to %+v", job, current)
	}
}

func TestT036C08Replay(t *testing.T) {
	var c08 struct {
		Valid  []json.RawMessage
		Replay []struct {
			Name, Terminal, State string
			HangupFirst           bool `json:"hangup_first"`
			Proofs                []actions.Proof
			Calls, Lookups        int
		}
	}
	contract(t, "C08", &c08)
	var generic actions.Envelope
	must(t, json.Unmarshal(c08.Valid[5], &generic))
	for _, c := range c08.Replay {
		t.Run(c.Name, func(t *testing.T) {
			s := newSetup(t)
			job := s.complete(t, c.Terminal, "inbox", c.HangupFirst)
			if !c.HangupFirst {
				must(t, s.db.Close())
				s.open(t, false)
				if c.Calls > 0 {
					_, err := s.adapter.Deliver(ctx, s.scope, job.TaskID)
					must(t, err)
					s.state(t, job, "pending_decision", 0)
					if len(s.channel.sends) != 0 {
						t.Fatal("sent without confirmed hangup")
					}
				}
				must(t, s.ledger.EndCall(ctx, job.CallID))
			}
			if c.Calls == 0 {
				if _, err := s.adapter.Deliver(ctx, s.scope, job.TaskID); !errors.Is(err, actions.ErrPending) {
					t.Fatalf("terminal %s produced a notice: %v", c.Terminal, err)
				}
				s.checkTerminal(t, job)
				return
			}
			s.channel.send = c.Proofs[0].Status
			switch {
			case c.Lookups > 0:
				s.channel.send, s.channel.lookup = "", c.Proofs[0].Status
			case s.channel.send == "displayed":
				s.channel.send = ""
			}
			_, err := s.adapter.Deliver(ctx, s.scope, job.TaskID)
			if s.channel.send == "" {
				if !errors.Is(err, actions.ErrUnknown) {
					t.Fatalf("lost ACK = %v", err)
				}
				s.state(t, job, "unknown", 1)
			} else {
				must(t, err)
			}
			if s.channel.send == "submitted" {
				n := s.state(t, job, "submitted", 1)
				if n.DisplayedAt != 0 || n.SubmittedAt == 0 {
					t.Fatalf("ACK counted as display: %+v", n)
				}
			}
			sent := s.channel.sends[0]
			if sent.target != "inbox" || sent.env.TaskVersion != job.TaskVersion || sent.env.Message != generic.Message {
				t.Fatalf("unexpected envelope: %+v", sent)
			}
			encoded, err := json.Marshal(sent.env)
			must(t, err)
			for _, value := range []string{job.TaskID, job.Report.ReportID, job.Report.Location, s.scope.Subject, s.scope.Workspace} {
				if strings.Contains(string(encoded), value) {
					t.Fatalf("private data in envelope: %s", encoded)
				}
			}
			if c.Lookups > 0 {
				must(t, s.db.Close())
				s.open(t, false)
				_, err = s.adapter.Deliver(ctx, s.scope, job.TaskID)
				must(t, err)
				if !reflect.DeepEqual(s.channel.lookups, []address{sent}) {
					t.Fatalf("lookup used a different key: %+v", s.channel.lookups)
				}
			}
			for _, p := range c.Proofs {
				p.NotificationID, p.TaskVersion, p.Target = sent.env.NotificationID, sent.env.TaskVersion, sent.target
				switch {
				case p.Status == "displayed":
					_, err = s.adapter.RecordDisplay(ctx, s.scope, p)
				case p.Status == "submitted" && s.channel.send == "":
					_, err = s.ledger.Confirm(ctx, s.scope, p)
				}
				must(t, err)
			}
			final := s.state(t, job, c.State, int64(c.Calls))
			if c.State == "displayed" && (final.DisplayedAt == 0 || final.SubmittedAt == 0) {
				t.Fatalf("missing evidence: %+v", final)
			}
			if c.State == "unreachable" || c.State == "unknown" {
				if got, err := s.adapter.Reopen(ctx, s.scope, sent.env.NotificationID); !errors.Is(err, actions.ErrDenied) || got.ID != "" {
					t.Fatalf("unconfirmed recipient could reopen: %+v, %v", got, err)
				}
			}
			if len(s.channel.sends) != c.Calls || len(s.channel.lookups) != c.Lookups {
				t.Fatalf("send/lookup counts: %d/%d", len(s.channel.sends), len(s.channel.lookups))
			}
			if c.State != "unknown" {
				_, err = s.adapter.Deliver(ctx, s.scope, job.TaskID)
				must(t, err)
				if len(s.channel.sends) != c.Calls {
					t.Fatal("replayed channel send")
				}
			}
		})
	}
}

func TestT036SendAuthorization(t *testing.T) {
	for _, c := range []struct {
		name  string
		alter func(*testing.T, *setup, actions.Task, *access.Scope)
	}{
		{"different_device", func(_ *testing.T, _ *setup, _ actions.Task, s *access.Scope) { s.Device = "other" }},
		{"unbound", func(_ *testing.T, _ *setup, _ actions.Task, s *access.Scope) { s.Destinations = []string{"reports"} }},
		{"revoked_source", func(_ *testing.T, _ *setup, _ actions.Task, s *access.Scope) { s.Sources = nil }},
		{"revoked_report_destination", func(_ *testing.T, _ *setup, _ actions.Task, s *access.Scope) {
			s.Destinations = []string{"inbox"}
		}},
		{"notification_denied", func(_ *testing.T, _ *setup, _ actions.Task, s *access.Scope) { s.Actions = []string{"task.read"} }},
		{"changed_report", func(t *testing.T, f *setup, job actions.Task, _ *access.Scope) {
			must(t, os.WriteFile(filepath.Join(f.dir, job.Report.Location), []byte("{}"), 0600))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSetup(t)
			job := s.complete(t, "succeeded", "inbox", true)
			registry := access.NewRegistry()
			must(t, registry.Bind(job.CallID, s.scope))
			current := s.scope
			current.Version++
			c.alter(t, s, job, &current)
			must(t, registry.Bind(job.CallID, current))
			current, err := registry.Resolve(job.CallID, "task.read")
			must(t, err)
			n, err := s.adapter.Deliver(ctx, current, job.TaskID)
			if n != (actions.Notification{}) || !errors.Is(err, actions.ErrDenied) {
				t.Fatalf("send = %+v, %v, want access denied", n, err)
			}
			s.state(t, job, "suppressed", 0)
			restored := s.scope
			restored.Version = current.Version + 1
			must(t, registry.Bind(job.CallID, restored))
			restored, err = registry.Resolve(job.CallID, "notify.send")
			must(t, err)
			_, err = s.adapter.Deliver(ctx, restored, job.TaskID)
			must(t, err)
			if len(s.channel.sends) != 0 {
				t.Fatal("suppressed notice was sent")
			}
		})
	}
	t.Run("no_target", func(t *testing.T) {
		s := newSetup(t)
		job := s.complete(t, "succeeded", "", true)
		_, err := s.adapter.Deliver(ctx, s.scope, job.TaskID)
		must(t, err)
		s.state(t, job, "unreachable", 0)
		if len(s.channel.sends) != 0 {
			t.Fatal("sent to a fallback target")
		}
	})
}

func TestT036ReadDenialPreservesPendingDelivery(t *testing.T) {
	for _, c := range []struct {
		name  string
		alter func(*access.Scope)
	}{
		{"missing_task_read", func(s *access.Scope) { s.Actions = []string{"notify.send"} }},
		{"missing_both_actions", func(s *access.Scope) { s.Actions = nil }},
		{"shared", func(s *access.Scope) { s.Private = false }},
		{"shared_with_denied_source", func(s *access.Scope) { s.Private = false; s.Sources = nil }},
		{"other_owner", func(s *access.Scope) { s.Subject = "other" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSetup(t)
			job := s.complete(t, "succeeded", "inbox", true)
			current := s.scope
			c.alter(&current)
			n, err := s.adapter.Deliver(ctx, current, job.TaskID)
			if n != (actions.Notification{}) || !errors.Is(err, actions.ErrDenied) {
				t.Fatalf("unauthorized delivery = %+v, %v", n, err)
			}
			s.state(t, job, "pending", 0)
			if len(s.channel.sends) != 0 || len(s.channel.lookups) != 0 {
				t.Fatal("unauthorized delivery contacted the receiver")
			}
			_, err = s.adapter.Deliver(ctx, s.scope, job.TaskID)
			must(t, err)
			s.state(t, job, "submitted", 1)
			if len(s.channel.sends) != 1 {
				t.Fatal("authorized retry did not send exactly once")
			}
		})
	}
}

func TestT036DispatchWaitHonorsCancellation(t *testing.T) {
	s := newSetup(t)
	job := s.complete(t, "succeeded", "inbox", true)
	entered, release := make(chan struct{}), make(chan struct{})
	s.channel.beforeSend = func() {
		close(entered)
		<-release
	}
	first := make(chan error, 1)
	go func() {
		_, err := s.adapter.Deliver(ctx, s.scope, job.TaskID)
		first <- err
	}()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("first dispatch returned before contacting the receiver: %v", err)
	}

	waiting, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() {
		_, err := s.adapter.Deliver(waiting, s.scope, job.TaskID)
		second <- err
	}()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("queued dispatch = %v, want deadline exceeded", err)
		}
	case <-time.After(time.Second):
		t.Error("queued dispatch did not return while the lane was occupied")
	}
	close(release)
	must(t, <-first)
	s.state(t, job, "submitted", 1)
	if len(s.channel.sends) != 1 || len(s.channel.lookups) != 0 {
		t.Fatal("queued dispatch contacted the receiver")
	}
}

func TestT036DisplayRequiresAdapterRecipient(t *testing.T) {
	for _, target := range []string{"", "other"} {
		name := "missing_entry"
		if target != "" {
			name = "other_device_entry"
		}
		t.Run(name, func(t *testing.T) {
			s := newSetup(t)
			job := s.complete(t, "succeeded", "inbox", true)
			env, err := s.ledger.NextDelivery(ctx, s.scope, job.TaskID)
			must(t, err)
			if target != "" {
				must(t, s.db.Write(ctx, func(tx *store.Tx) error {
					_, err := tx.Exec("INSERT INTO a4_entries(notice,target,task) VALUES(?,?,?)", env.NotificationID, target, job.TaskID)
					return err
				}))
			}
			p := evidence(s.scope.Device, env, "displayed", 1)
			if n, err := s.adapter.RecordDisplay(ctx, s.scope, p); n != (actions.Notification{}) || !errors.Is(err, actions.ErrDenied) {
				t.Fatalf("display from unregistered recipient = %+v, %v", n, err)
			}
			s.state(t, job, "unknown", 1)
		})
	}
}

func TestT036LookupBeforeBoundedRetry(t *testing.T) {
	s := newSetup(t)
	job := s.complete(t, "succeeded", "inbox", true)
	s.channel.send = ""
	s.channel.lookup = "unknown"
	_, err := s.adapter.Deliver(ctx, s.scope, job.TaskID)
	if !errors.Is(err, actions.ErrUnknown) {
		t.Fatalf("lost ACK = %v", err)
	}
	_, err = s.adapter.Deliver(ctx, s.scope, job.TaskID)
	must(t, err)
	s.state(t, job, "unknown", 1)
	if len(s.channel.sends) != 1 || len(s.channel.lookups) != 1 {
		t.Fatal("unknown lookup retried delivery")
	}

	s.channel.lookup = "not_sent"
	for attempt, want := range []string{"pending", "pending", "unreachable"} {
		if attempt > 0 {
			_, err := s.adapter.Deliver(ctx, s.scope, job.TaskID)
			if !errors.Is(err, actions.ErrUnknown) {
				t.Fatalf("lost ACK = %v", err)
			}
		}
		_, err := s.adapter.Deliver(ctx, s.scope, job.TaskID)
		must(t, err)
		s.state(t, job, want, int64(attempt+1))
	}
	_, err = s.adapter.Deliver(ctx, s.scope, job.TaskID)
	must(t, err)
	if len(s.channel.sends) != 3 || len(s.channel.lookups) != 4 {
		t.Fatalf("sends = %d, lookups = %d", len(s.channel.sends), len(s.channel.lookups))
	}
	for _, a := range append(s.channel.sends, s.channel.lookups...) {
		if a != s.channel.sends[0] {
			t.Fatalf("changed original delivery key: %+v", a)
		}
	}
}

func TestT016UnusableReceiptsStayUnknown(t *testing.T) {
	for _, tc := range []struct {
		name, send string
		alter      func(actions.Proof) actions.Proof
	}{
		{"missing_evidence", "submitted", func(p actions.Proof) actions.Proof {
			p.ProofRef = ""
			return p
		}},
		{"conflicting_evidence", "unknown", func(p actions.Proof) actions.Proof {
			if p.Status == "not_sent" {
				p.ProofRef = "unknown-1"
			}
			return p
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSetup(t)
			job := s.complete(t, "succeeded", "inbox", true)
			s.channel.send, s.channel.lookup = tc.send, "not_sent"
			s.channel.alterProof = tc.alter
			_, err := s.adapter.Deliver(ctx, s.scope, job.TaskID)
			if tc.send == "unknown" {
				must(t, err)
			} else if !errors.Is(err, actions.ErrUnknown) {
				t.Errorf("unusable send receipt = %v, want result unknown", err)
			}
			s.state(t, job, "unknown", 1)
			must(t, s.db.Close())
			s.open(t, false)
			for range 2 {
				if _, err := s.adapter.Deliver(ctx, s.scope, job.TaskID); !errors.Is(err, actions.ErrUnknown) {
					t.Errorf("unusable lookup receipt = %v, want result unknown", err)
				}
				s.state(t, job, "unknown", 1)
			}
			if len(s.channel.sends) != 1 || !reflect.DeepEqual(s.channel.lookups, []address{s.channel.sends[0], s.channel.sends[0]}) {
				t.Fatalf("sends = %v, lookups = %v", s.channel.sends, s.channel.lookups)
			}
		})
	}
}

func TestT036ClickRevalidatesOriginal(t *testing.T) {
	s := newSetup(t)
	job := s.complete(t, "succeeded", "inbox", true)
	n, err := s.adapter.Deliver(ctx, s.scope, job.TaskID)
	must(t, err)
	sent := s.channel.sends[0]
	p := evidence(sent.target, sent.env, "displayed", 2)
	wrong := p
	wrong.TaskVersion++
	if _, err := s.adapter.RecordDisplay(ctx, s.scope, wrong); !errors.Is(err, actions.ErrDenied) {
		t.Fatalf("display for a different version = %v", err)
	}
	first, err := s.adapter.RecordDisplay(ctx, s.scope, p)
	must(t, err)
	replay, err := s.adapter.RecordDisplay(ctx, s.scope, evidence(sent.target, sent.env, "displayed", 3))
	must(t, err)
	if first != replay {
		t.Fatalf("replayed display changed evidence: %+v -> %+v", first, replay)
	}
	must(t, s.db.Close())
	s.open(t, false)

	path := filepath.Join(s.dir, job.Report.Location)
	original, err := os.ReadFile(path)
	must(t, err)
	// Reaching original verification would return ErrEvidence for these bytes.
	must(t, os.WriteFile(path, []byte("{}"), 0600))
	for _, c := range []struct {
		name  string
		alter func(*access.Scope)
	}{
		{"other_owner", func(x *access.Scope) { x.Subject = "other" }},
		{"other_domain", func(x *access.Scope) { x.Workspace = "other" }},
		{"other_device", func(x *access.Scope) { x.Device = "other"; x.Destinations = []string{"reports", "other"} }},
		{"shared", func(x *access.Scope) { x.Private = false }},
		{"unbound", func(x *access.Scope) { x.Destinations = []string{"reports"} }},
		{"source_revoked", func(x *access.Scope) { x.Sources = nil }},
		{"scope_expired", func(x *access.Scope) { x.ExpiresAt = time.Now() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			current := s.scope
			c.alter(&current)
			got, err := s.adapter.Reopen(ctx, current, n.NotificationID)
			if !errors.Is(err, actions.ErrDenied) || got.ID != "" {
				t.Fatalf("reopen = %+v, %v", got, err)
			}
		})
	}
	must(t, s.db.Read(ctx, func(tx *store.Tx) error {
		rows, err := tx.Query("SELECT clicked_at, reopened_at FROM a4_entries WHERE notice=?", n.NotificationID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(rows, [][]string{{"0", "0"}}) {
			t.Fatalf("denied clicks changed timestamps: %+v", rows)
		}
		return nil
	}))
	must(t, os.WriteFile(path, original, 0600))

	current := s.scope
	current.Version++
	report, err := s.adapter.Reopen(ctx, current, n.NotificationID)
	must(t, err)
	if report.ID != job.Report.ReportID || report.Version != job.Report.Version || report.OperationID != job.OperationID {
		t.Fatalf("reopened wrong original: %+v", report)
	}
	must(t, s.db.Read(ctx, func(tx *store.Tx) error {
		rows, err := tx.Query("SELECT clicked_at>0, reopened_at>=clicked_at FROM a4_entries WHERE notice=?", n.NotificationID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(rows, [][]string{{"1", "1"}}) {
			t.Fatalf("missing click or reopen timestamp: %+v", rows)
		}
		return nil
	}))
	must(t, os.WriteFile(path, nil, 0600))
	got, err := s.adapter.Reopen(ctx, current, n.NotificationID)
	if !errors.Is(err, tools.ErrEvidence) || got.ID != "" {
		t.Fatalf("reopen served a cached or changed original: %+v, %v", got, err)
	}
	s.state(t, job, "displayed", 1)
	if len(s.channel.sends) != 1 {
		t.Fatal("opening a notification triggered another send")
	}
}
