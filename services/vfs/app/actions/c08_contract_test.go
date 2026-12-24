//go:build cgo

package actions

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"vfs.local/server/app/access"
)

type c08Scenario struct {
	Name, Terminal, State string
	HangupFirst           bool `json:"hangup_first"`
	Proofs                []Proof
	Calls                 int64
	Lookups               int
}

func c08Cases(t *testing.T) (Envelope, ReportRef, []c08Scenario) {
	t.Helper()
	var cases struct {
		Valid  []json.RawMessage
		Replay []c08Scenario
	}
	actionContract(t, "C08", &cases)
	var envelope Envelope
	var report ReportRef
	check(t, json.Unmarshal(cases.Valid[0], &report))
	check(t, json.Unmarshal(cases.Valid[5], &envelope))
	return envelope, report, cases.Replay
}

func c08Terminal(t *testing.T, f *fixture, c c08Scenario, ref ReportRef) Task {
	t.Helper()
	job := f.claimed(t)
	if c.HangupFirst {
		check(t, f.EndCall(ctx, job.CallID))
	}
	r := receipt(job)
	r.Status = c.Terminal
	if r.Status == "succeeded" {
		ref.OperationID = job.OperationID
		r.Report = &ref
	} else {
		r.Report = nil
	}
	done, err := f.Record(ctx, f.s, r)
	check(t, err)
	if !c.HangupFirst {
		if done.State == "succeeded" {
			n, err := f.Delivery(ctx, f.s, done.TaskID)
			check(t, err)
			if n.State != "pending_decision" || n.Attempts != 0 {
				t.Fatal("notification released before hangup", n)
			}
		}
		check(t, f.EndCall(ctx, job.CallID))
	}
	f.restart(t)
	return done
}

func TestC08Producer(t *testing.T) {
	example, ref, cases := c08Cases(t)
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			f := setup(t)
			done := c08Terminal(t, f, c, ref)
			n, err := f.Delivery(ctx, f.s, done.TaskID)
			if c.Calls == 0 {
				if !errors.Is(err, ErrPending) {
					t.Fatal("non-success has an outbox item", n, err)
				}
				f.count(t, "a2_outbox", "0")
				return
			}
			check(t, err)
			calls, lookups := int64(0), 0
			respond := func(target string, e Envelope) Proof {
				if target != f.draft.Target || e.Message != example.Message || e.TaskVersion != done.TaskVersion || e.NotificationID != n.NotificationID {
					t.Fatal("incorrect public delivery", target, e)
				}
				p := c.Proofs[0]
				p.NotificationID, p.TaskVersion, p.Target = e.NotificationID, e.TaskVersion, target
				return p
			}
			h := Handlers{
				Send: func(_ context.Context, _ access.Scope, target string, e Envelope) (Proof, error) {
					calls++
					p := respond(target, e)
					if c.Lookups > 0 {
						return Proof{}, context.DeadlineExceeded
					}
					return p, nil
				},
				LookupDelivery: func(_ context.Context, _ access.Scope, target string, e Envelope) (Proof, error) {
					lookups++
					return respond(target, e), nil
				},
			}
			w := work{id: done.TaskID, state: n.State}
			err = f.send(ctx, h, w, f.s)
			if c.Lookups > 0 {
				if !errors.Is(err, ErrUnknown) {
					t.Fatal("lost channel ACK", err)
				}
				check(t, f.send(ctx, h, work{id: done.TaskID, state: "unknown"}, f.s))
			} else {
				check(t, err)
			}
			if err := f.send(ctx, h, w, f.s); !errors.Is(err, ErrPending) {
				t.Fatal("send replay", err)
			}
			got, err := f.Delivery(ctx, f.s, done.TaskID)
			check(t, err)
			if calls != c.Calls || lookups != c.Lookups || got.Attempts != calls || got.State != c.Proofs[0].Status {
				t.Fatal("unexpected send result", calls, got)
			}
			f.count(t, "a2_outbox", "1")
		})
	}
}

func TestC08Consumer(t *testing.T) {
	_, ref, cases := c08Cases(t)
	for _, c := range cases {
		if c.Calls == 0 {
			continue
		}
		t.Run(c.Name, func(t *testing.T) {
			f := setup(t)
			done := c08Terminal(t, f, c, ref)
			e, err := f.NextDelivery(ctx, f.s, done.TaskID)
			check(t, err)
			var n Notification
			for _, p := range c.Proofs {
				p.NotificationID, p.TaskVersion, p.Target = e.NotificationID, e.TaskVersion, f.draft.Target
				wrong := p
				wrong.TaskVersion++
				if _, err := f.Confirm(ctx, f.s, wrong); !errors.Is(err, ErrDenied) {
					t.Fatal("proof for another completion", err)
				}
				wrong = p
				wrong.Target = "unbound-target"
				if _, err := f.Confirm(ctx, f.s, wrong); !errors.Is(err, ErrDenied) {
					t.Fatal("proof for unbound target", err)
				}
				n, err = f.Confirm(ctx, f.s, p)
				check(t, err)
				if n.State == "displayed" || n.State == "submitted" {
					invalid := p
					invalid.ProofRef += "-unknown"
					invalid.Status = "clicked"
					if _, err := f.Confirm(ctx, f.s, invalid); !errors.Is(err, ErrInvalid) {
						t.Fatalf("unsupported status after %s: %v", n.State, err)
					}
				}
				conflict := p
				conflict.ObservedAt++
				if _, err := f.Confirm(ctx, f.s, conflict); !errors.Is(err, ErrConflict) {
					t.Fatal("same proof identity with changed content", err)
				}
				if p.Status == "submitted" && n.State == "submitted" && n.DisplayedAt != 0 {
					t.Fatal("channel ACK counted as display", n)
				}
			}
			if n.State != c.State || n.Attempts != c.Calls || (n.DisplayedAt > 0) != (c.State == "displayed") {
				t.Fatal("wrong delivery outcome", n)
			}
			if _, err := f.NextDelivery(ctx, f.s, done.TaskID); err == nil {
				t.Fatal("receipt caused another send")
			}
			after, err := f.Get(ctx, f.s, done.TaskID)
			check(t, err)
			if after.State != c.Terminal || after.TaskVersion != done.TaskVersion {
				t.Fatal("delivery affected business terminal", after)
			}
		})
	}
}
