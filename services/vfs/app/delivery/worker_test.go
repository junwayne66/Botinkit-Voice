//go:build cgo

package delivery

import (
	"context"
	"errors"
	"testing"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
)

func startWorker(t *testing.T, s *setup, resolve func(string, string) (access.Scope, error)) func() {
	t.Helper()
	service, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = s.adapter.Run(service, resolve)
		close(done)
	}()
	stop := func() {
		t.Helper()
		cancel()
		select {
		case <-done:
			if !errors.Is(runErr, context.Canceled) {
				t.Fatalf("delivery worker stopped with %v", runErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("delivery worker did not stop")
		}
	}
	t.Cleanup(stop)
	return stop
}

func waitNotice(t *testing.T, s *setup, job actions.Task, state string, attempts int64) actions.Notification {
	t.Helper()
	wait, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		n, err := s.ledger.Delivery(wait, s.scope, job.TaskID)
		must(t, err)
		if n.State == state {
			return s.state(t, job, state, attempts)
		}
		select {
		case <-wait.Done():
			t.Fatalf("delivery = %+v, want %s", n, state)
		case <-tick.C:
		}
	}
}

func TestT016WorkerAfterHangup(t *testing.T) {
	s := newSetup(t)
	job := s.complete(t, "succeeded", "inbox", false)
	registry := access.NewRegistry()
	must(t, registry.Bind(job.CallID, s.scope))
	call, hangup := context.WithCancel(context.Background())
	defer hangup()
	received := make(chan error, 1)
	s.channel.beforeSend = func() { received <- call.Err() }
	stop := startWorker(t, s, registry.Resolve)
	s.state(t, job, "pending_decision", 0)
	hangup()
	must(t, s.ledger.EndCall(context.Background(), job.CallID))
	select {
	case err := <-received:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("receiver called before the call context ended: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("receiver did not get the pending notification")
	}
	n := waitNotice(t, s, job, "submitted", 1)
	must(t, s.ledger.EndCall(context.Background(), job.CallID))
	stop()

	if len(s.channel.sends) != 1 || len(s.channel.lookups) != 0 {
		t.Fatalf("sends = %v, lookups = %v", s.channel.sends, s.channel.lookups)
	}
	sent := s.channel.sends[0]
	if sent.target != "inbox" || sent.env.NotificationID != n.NotificationID ||
		sent.env.TaskVersion != job.TaskVersion || sent.env.Message != "有一条新消息" ||
		n.SubmittedAt == 0 || n.DisplayedAt != 0 {
		t.Fatalf("receipt = %+v, outbox = %+v", sent, n)
	}
	display := evidence(sent.target, sent.env, "displayed", 2)
	for range 2 {
		_, err := s.adapter.RecordDisplay(context.Background(), s.scope, display)
		must(t, err)
	}
	if got := s.state(t, job, "displayed", 1); got.DisplayedAt != display.ObservedAt {
		t.Fatalf("display evidence = %+v", got)
	}
}

func TestT016WorkerLooksUpAfterRestart(t *testing.T) {
	s := newSetup(t)
	job := s.complete(t, "succeeded", "inbox", true)
	registry := access.NewRegistry()
	must(t, registry.Bind(job.CallID, s.scope))
	s.channel.send = ""
	received := make(chan struct{})
	s.channel.beforeSend = func() { close(received) }
	stop := startWorker(t, s, registry.Resolve)
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("receiver did not get the pending notification")
	}
	stop()
	n := s.state(t, job, "unknown", 1)
	if n.SubmittedAt != 0 || n.DisplayedAt != 0 {
		t.Fatalf("lost ACK counted as delivery: %+v", n)
	}

	// A temporary loss of source permission cannot expose the state of
	// an unknown delivery or turn its first attempt into a fresh send.
	denied := s.scope
	denied.Sources = nil
	if _, err := s.adapter.Deliver(context.Background(), denied, job.TaskID); !errors.Is(err, actions.ErrDenied) {
		t.Fatalf("unavailable scope got outbox state: %v", err)
	}
	s.state(t, job, "unknown", 1)
	must(t, s.db.Close())
	s.open(t, false)
	s.channel.beforeSend = nil
	s.channel.lookup = "displayed"
	stop = startWorker(t, s, registry.Resolve)
	n = waitNotice(t, s, job, "displayed", 1)
	stop()
	if n.DisplayedAt == 0 || len(s.channel.sends) != 1 || len(s.channel.lookups) != 1 ||
		s.channel.sends[0] != s.channel.lookups[0] {
		t.Fatalf("outbox = %+v, sends = %v, lookups = %v", n, s.channel.sends, s.channel.lookups)
	}
}

func TestT016WorkerRefusalAndRevocation(t *testing.T) {
	for _, c := range []struct {
		name, state string
		attempts    int64
	}{
		{"receiver_refused", "unreachable", 1},
		{"source_revoked", "suppressed", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSetup(t)
			job := s.complete(t, "succeeded", "inbox", false)
			registry := access.NewRegistry()
			must(t, registry.Bind(job.CallID, s.scope))
			s.channel.send = "unreachable"
			if c.state == "suppressed" {
				revoked := s.scope
				revoked.Version++
				revoked.Sources = nil
				must(t, registry.Bind(job.CallID, revoked))
			}
			stop := startWorker(t, s, registry.Resolve)
			must(t, s.ledger.EndCall(context.Background(), job.CallID))
			n := waitNotice(t, s, job, c.state, c.attempts)
			stop()
			if n.SubmittedAt != 0 || n.DisplayedAt != 0 || int64(len(s.channel.sends)) != c.attempts || len(s.channel.lookups) != 0 {
				t.Fatalf("outbox = %+v, sends = %v, lookups = %v", n, s.channel.sends, s.channel.lookups)
			}
		})
	}
}

func TestT016WorkerRejectsMixedDelivery(t *testing.T) {
	s := newSetup(t)
	service, cancel := context.WithCancel(context.Background())
	cancel()
	legacy := func(context.Context, access.Scope, string, actions.Envelope) (actions.Proof, error) {
		return actions.Proof{}, actions.ErrUnknown
	}
	registry := access.NewRegistry()
	for _, h := range []actions.Handlers{{Send: legacy}, {LookupDelivery: legacy}} {
		h.Deliver, h.Resolve = s.adapter.Deliver, registry.Resolve
		if err := s.ledger.Run(service, h); !errors.Is(err, actions.ErrInvalid) {
			t.Fatalf("mixed registration returned %v, want ErrInvalid", err)
		}
	}
}
