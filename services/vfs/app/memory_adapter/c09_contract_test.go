//go:build cgo

package memoryadapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vfs.local/memory"
	"vfs.local/server/app/access"
	"vfs.local/server/app/session"
	"vfs.local/server/app/store"
)

type c09SyncBatch struct {
	TargetID     string `json:"target_id"`
	GrantVersion int64  `json:"grant_version"`
	BatchID      string `json:"batch_id"`
	AfterSeq     int64  `json:"after_seq"`
	ThroughSeq   int64  `json:"through_seq"`
}

type c09SyncRequest struct {
	RequestID  string `json:"request_id"`
	InstanceID string `json:"instance_id"`
	Scope      memory.Scope
	Sync       c09SyncBatch
}

type c09SyncReply struct {
	Operation  string
	RequestID  string `json:"request_id"`
	InstanceID string `json:"instance_id"`
	Status     string
	Sync       struct {
		TargetID     string `json:"target_id"`
		GrantVersion int64  `json:"grant_version"`
		BatchID      string `json:"batch_id"`
		AckThrough   int64  `json:"ack_through"`
		State        string
		Cleanup      []struct {
			CleanupID string `json:"cleanup_id"`
			Watermark int64
			State     string
		}
	}
}

type c09ConsumerReplay struct {
	Exchanges map[string]struct {
		Request struct {
			RequestID  string `json:"request_id"`
			InstanceID string `json:"instance_id"`
			Scope      memory.Scope
			Event      memory.Event
			Query      memory.Query
			Sync       c09SyncBatch
			Turn       struct {
				OriginalCallKey string `json:"original_call_key"`
				TurnID          string `json:"turn_id"`
				Revision        int
			}
		}
		Response struct {
			InstanceID string `json:"instance_id"`
			Status     string
			Slice      struct{ Snapshot memory.Snapshot }
		}
	}
	Cancel struct {
		RequestID  string `json:"request_id"`
		InstanceID string `json:"instance_id"`
	}
	AccessChanges []struct {
		Change       string
		ScopeVersion int64  `json:"scope_version"`
		TargetID     string `json:"target_id"`
	} `json:"access_changes"`
	SyncAuthorized c09SyncRequest          `json:"sync_authorized_request"`
	SyncExamples   map[string]c09SyncReply `json:"sync_examples"`
	Outcomes       map[string]string
	Consumer       struct {
		Queued, Processed, Dropped int
		EndConfirmed               bool `json:"end_confirmed"`
	}
}

func c09ConsumerLoad(t *testing.T) c09ConsumerReplay {
	t.Helper()
	raw, err := os.ReadFile("../../../../contracts/v1/cases/C09.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct{ Replay c09ConsumerReplay }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	return cases.Replay
}

// Adapter.Bind accepts a concrete Engine. The peer uses its real transaction
// callbacks and intercepts the database boundary to count and delay calls.
type c09Peer struct {
	*store.DB
	reads, writes atomic.Int32
	afterRead     func(context.Context) error
	failWrite     bool
}

func (p *c09Peer) Read(ctx context.Context, fn func(*store.Tx) error) error {
	p.reads.Add(1)
	if err := p.DB.Read(ctx, fn); err != nil {
		return err
	}
	if p.afterRead != nil {
		return p.afterRead(ctx)
	}
	return nil
}

func (p *c09Peer) Write(ctx context.Context, fn func(*store.Tx) error) error {
	p.writes.Add(1)
	if p.failWrite {
		return errors.New("synthetic peer write failure")
	}
	return p.DB.Write(ctx, fn)
}

func c09NewPeer(t *testing.T, r c09ConsumerReplay) (*fixture, *c09Peer) {
	t.Helper()
	f := setup(t)
	p := &c09Peer{DB: f.db}
	var err error
	f.engine, err = memory.New(p, f.key)
	if err != nil {
		t.Fatal(err)
	}
	p.writes.Store(0) // Construction provisions the store before replay starts.
	s := r.Exchanges["ingest"].Request.Scope
	ev := r.Exchanges["ingest"].Request.Event
	f.scope.Subject, f.scope.Workspace, f.scope.Purpose = s.Subject, s.Workspace, s.Purpose
	f.scope.Version, f.scope.ExpiresAt = s.Version, s.ExpiresAt
	f.scope.Verified, f.scope.Private, f.scope.Actions, f.scope.Sources = s.Verified, s.Private, s.Actions, s.Sources
	f.binding.AuthorityEpoch, f.binding.Consent = s.AuthorityEpoch, s.Consent
	f.binding.SourceID, f.binding.RetainUntil = ev.SourceID, ev.RetainUntil
	f.reg = access.NewRegistry()
	if err := f.reg.Bind(f.binding.OriginalCallKey, f.scope); err != nil {
		t.Fatal(err)
	}
	return f, p
}

func c09Final(r c09ConsumerReplay) session.Event {
	ev := r.Exchanges["ingest"].Request.Event
	turn := r.Exchanges["recall"].Request.Turn
	e := final(ev.EventID, ev.Text)
	e.OriginalCallKey, e.TurnID, e.Revision = turn.OriginalCallKey, ev.TurnID, int(ev.Revision)
	return e
}

func c09ConsumerStatus(t *testing.T, err error, want string) {
	t.Helper()
	status := map[error]string{
		nil: "ok", access.ErrDenied: "denied", memory.ErrDenied: "denied", memory.ErrStorage: "failed",
		context.Canceled: "canceled", context.DeadlineExceeded: "expired", memory.ErrNoSync: "unsupported",
	}[err]
	if status == "" || status != want {
		t.Fatalf("got %q (%v), want %q", status, err, want)
	}
}

func TestC09ConsumerC04TaskScope(t *testing.T) {
	r := c09ConsumerLoad(t)
	f, p := c09NewPeer(t, r)
	raw, err := os.ReadFile("../../../../contracts/v1/cases/C04.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Replay struct {
			Call  string
			Scope access.Scope
		}
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	call, scope := cases.Replay.Call, cases.Replay.Scope
	if err := f.reg.Bind(call, scope); err != nil {
		t.Fatal(err)
	}
	taskGrant, err := f.reg.Resolve(call, "task.read")
	if err != nil {
		t.Fatalf("C04 task grant could not be resolved: %v", err)
	}
	if len(scope.Sources) == 0 || !taskGrant.AllowsSource(scope.Sources[0]) {
		t.Fatal("C04 task grant lacks the replay source")
	}
	for _, action := range []string{"memory.read", "memory.write", "memory.manage"} {
		if _, err := f.reg.Resolve(call, action); err != access.ErrDenied {
			t.Fatalf("C04 task scope resolved %s: %v", action, err)
		}
	}
	binding := f.binding
	binding.OriginalCallKey, binding.SourceID, binding.Consent = call, scope.Sources[0], true
	a, err := Bind(f.engine, f.reg, binding)
	if a != nil {
		a.Close()
		t.Fatal("task grant with consent created a memory adapter")
	}
	c09ConsumerStatus(t, err, r.Outcomes["denied"])
	if p.reads.Load() != 0 || p.writes.Load() != 0 {
		t.Fatal("task grant reached the memory store")
	}
}

func TestC09ConsumerMemoryConsentAndVersion(t *testing.T) {
	r := c09ConsumerLoad(t)
	f, p := c09NewPeer(t, r)
	withoutConsent := f.binding
	withoutConsent.Consent = false
	if a, err := Bind(f.engine, f.reg, withoutConsent); a != nil || err != access.ErrDenied {
		if a != nil {
			a.Close()
		}
		t.Fatalf("memory grant without consent created an adapter or returned the wrong error: %v", err)
	}
	if p.reads.Load() != 0 || p.writes.Load() != 0 {
		t.Fatal("memory grant without consent reached the store")
	}
	old := f.attach(t)

	enabled := r.AccessChanges[3]
	if enabled.Change != "consent_enabled" || enabled.ScopeVersion <= f.scope.Version {
		t.Fatalf("invalid consent-enabled fixture: %+v", enabled)
	}
	newScope := f.scope
	newScope.Version = enabled.ScopeVersion
	f.binding.OriginalCallKey = "renewed/c"
	if err := f.reg.Bind(f.binding.OriginalCallKey, newScope); err != nil {
		t.Fatal(err)
	}
	approved := f.attach(t)
	e := c09Final(r)
	e.SessionID, e.OriginalCallKey = "renewed", f.binding.OriginalCallKey
	approved.Observe(e)
	approved.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := approved.Wait(ctx)
	if err != nil || out != (Outcome{Queued: 1, Processed: 1}) || p.writes.Load() != 1 {
		t.Fatal("current grant failed to ingest the final", out, err, p.writes.Load())
	}

	query := r.Exchanges["recall"].Request.Query
	current := f.attach(t)
	snap, err := current.Recall(ctx, query)
	if err != nil || len(snap.Facts) != 1 || snap.Facts[0].EventID != e.EventID {
		t.Fatal("current grant could not recall the final", snap, err)
	}
	// The other call still resolves at the registry. Only M1 has observed the newer partition version.
	if _, err := f.reg.Resolve(old.binding.OriginalCallKey, "memory.read"); err != nil {
		t.Fatal(err)
	}
	snap, err = old.Recall(ctx, query)
	if err != memory.ErrDenied || len(snap.Facts) != 0 || snap.RequestID != "" || p.reads.Load() != 2 || p.writes.Load() != 1 {
		t.Fatal("stale registry grant was not rejected by memory", snap, err, p.reads.Load(), p.writes.Load())
	}
}

func TestC09ConsumerSelectedHandoffAndRecall(t *testing.T) {
	r := c09ConsumerLoad(t)
	f, selected := c09NewPeer(t, r)
	other, unselected := c09NewPeer(t, r)
	recall := r.Exchanges["recall"]
	if recall.Request.InstanceID != recall.Response.InstanceID ||
		recall.Request.InstanceID != r.Exchanges["ingest"].Request.InstanceID {
		t.Fatal("replay did not pin a single instance")
	}
	a := f.attach(t)
	e := c09Final(r)
	guest := e
	guest.EventID = "guest"
	a.Observe(guest)
	partial := e
	partial.Final = false
	a.Observe(partial)
	foreign := e
	foreign.OriginalCallKey = "foreign/c"
	a.Observe(foreign)
	a.Observe(e)
	a.Observe(e)
	p := e
	p.Kind, p.EventID, p.Text, p.Reason = "PlaybackPrefix", "playback", "我喜欢苹果", "done"
	p.PlayedMS, p.Alignment, p.Method, p.ClockSegment = 100, "word", "loopback", "clock-1"
	bound := int64(1)
	p.ErrorBoundMS = &bound
	a.Observe(p)
	window, err := a.Recent("苹果")
	if err != nil || len(window.Recent) != 1 || window.Recent[0].Played != p.Text {
		t.Fatal("calibrated playback did not reach short-lived window", window, err)
	}
	end := e
	end.Kind, end.EndConfirmed, end.Reason = "CallEnded", true, "hangup"
	a.Observe(end)
	late := e
	late.EventID, late.Text = "late-final", "我喜欢香蕉"
	a.Observe(late)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, err := a.Wait(ctx)
	want := r.Consumer
	if err != nil || got != (Outcome{Queued: want.Queued, Processed: want.Processed, Dropped: want.Dropped, EndConfirmed: want.EndConfirmed}) ||
		selected.writes.Load() != int32(want.Processed) {
		t.Fatal("incorrect tail handoff or write count", got, err, selected.writes.Load())
	}
	_, err = a.Recent("苹果")
	c09ConsumerStatus(t, err, r.Outcomes["denied"])
	_, err = a.Recall(ctx, recall.Request.Query)
	c09ConsumerStatus(t, err, r.Outcomes["denied"])
	if selected.reads.Load() != 0 {
		t.Fatal("ended call reached memory")
	}

	f.binding.OriginalCallKey = "second/c"
	if err := f.reg.Bind(f.binding.OriginalCallKey, f.scope); err != nil {
		t.Fatal(err)
	}
	b := f.attach(t)
	window, err = b.Recent("苹果")
	if err != nil || len(window.Recent) != 0 {
		t.Fatal("ephemeral playback carried to next binding", window, err)
	}
	snap, err := b.Recall(ctx, recall.Request.Query)
	c09ConsumerStatus(t, err, recall.Response.Status)
	expected := recall.Response.Slice.Snapshot
	if snap.RequestID != expected.RequestID || snap.Clarify != expected.Clarify || snap.Watermark != expected.Watermark ||
		len(snap.Facts) != 1 || len(expected.Facts) != 1 || snap.Facts[0].ID == "" {
		t.Fatal("incorrect snapshot", snap)
	}
	fact := snap.Facts[0]
	fact.ID = expected.Facts[0].ID
	if fact != expected.Facts[0] {
		t.Fatal("incorrect or overbroad evidence", fact)
	}

	for _, text := range []string{"苹果", "香蕉"} {
		snap, err = b.Recall(ctx, memory.Query{Text: text})
		if err != nil || len(snap.Facts) != 0 || !snap.Clarify {
			t.Fatal("unapproved evidence persisted", text, snap, err)
		}
	}
	c09ConsumerStatus(t, f.engine.Sync(ctx, b.scope), r.Exchanges["sync"].Response.Status)
	if selected.reads.Load() != 3 || selected.writes.Load() != 1 ||
		unselected.reads.Load() != 0 || unselected.writes.Load() != 0 {
		t.Fatal("read/write ownership changed", selected.reads.Load(), selected.writes.Load(), unselected.reads.Load(), unselected.writes.Load())
	}
	empty := other.attach(t)
	snap, err = empty.Recall(ctx, recall.Request.Query)
	if err != nil || len(snap.Facts) != 0 || snap.Watermark != 0 {
		t.Fatal("unselected instance received evidence", snap, err)
	}
}

func TestC09ConsumerPeerFailure(t *testing.T) {
	r := c09ConsumerLoad(t)
	f, p := c09NewPeer(t, r)
	p.failWrite = true
	p.afterRead = func(context.Context) error { return errors.New("synthetic peer read failure") }
	bad := f.binding
	bad.Consent = false
	_, err := Bind(f.engine, f.reg, bad)
	c09ConsumerStatus(t, err, r.Outcomes["denied"])
	bad = f.binding
	bad.RetainUntil = time.Now().Add(-time.Second)
	_, err = Bind(f.engine, f.reg, bad)
	c09ConsumerStatus(t, err, r.Outcomes["denied"])
	if p.reads.Load() != 0 || p.writes.Load() != 0 {
		t.Fatal("denied bind reached peer")
	}
	a := f.attach(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	snap, err := a.Recall(ctx, r.Exchanges["recall"].Request.Query)
	c09ConsumerStatus(t, err, r.Outcomes["unavailable"])
	if len(snap.Facts) != 0 || p.reads.Load() != 1 {
		t.Fatal("failure returned evidence or retried", snap, p.reads.Load())
	}
	a.Observe(c09Final(r))
	a.Close()
	out, err := a.Wait(ctx)
	c09ConsumerStatus(t, err, r.Outcomes["unavailable"])
	if out.Queued != 1 || out.Processed != 0 || out.Dropped != 1 || p.writes.Load() != 1 {
		t.Fatal("failed handoff claimed success or retried", out, p.writes.Load())
	}
}

func TestC09ConsumerRejectsLatePeer(t *testing.T) {
	r := c09ConsumerLoad(t)
	recall := r.Exchanges["recall"]
	for _, reason := range []string{"canceled", "deadline", "revoked", "hangup", "revision"} {
		t.Run(reason, func(t *testing.T) {
			f, p := c09NewPeer(t, r)
			a := f.attach(t)
			facts, err := f.engine.Ingest(context.Background(), a.scope, r.Exchanges["ingest"].Request.Event)
			if err != nil || len(facts) != 2 {
				t.Fatal("peer seed", facts, err)
			}
			started, release := make(chan struct{}), make(chan struct{})
			p.afterRead = func(context.Context) error {
				close(started)
				<-release
				return nil
			}
			releaseReply := sync.OnceFunc(func() { close(release) })
			defer releaseReply()
			var ctx context.Context
			var cancel context.CancelFunc
			if reason == "deadline" {
				ctx, cancel = context.WithTimeout(context.Background(), 500*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			result := make(chan struct {
				snapshot memory.Snapshot
				err      error
			}, 1)
			go func() {
				snap, err := a.Recall(ctx, recall.Request.Query)
				result <- struct {
					snapshot memory.Snapshot
					err      error
				}{snap, err}
			}()
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("peer never completed the read")
			}
			want := r.Outcomes["denied"]
			switch reason {
			case "canceled":
				if r.Cancel.RequestID != recall.Request.Query.RequestID || r.Cancel.InstanceID != recall.Request.InstanceID {
					t.Fatal("cancel targeted the wrong request")
				}
				cancel()
				want = r.Outcomes["canceled"]
			case "deadline":
				<-ctx.Done()
				want = r.Outcomes["deadline"]
			case "revoked":
				change := r.AccessChanges[0]
				if change.Change != "consent_revoked" || !f.reg.Revoke(f.binding.OriginalCallKey, change.ScopeVersion) {
					t.Fatal("fixture did not revoke the captured grant")
				}
			case "hangup":
				end := c09Final(r)
				end.Kind, end.EndConfirmed, end.Reason = "CallEnded", true, "hangup"
				a.Observe(end)
			case "revision":
				revised := c09Final(r)
				revised.EventID += "-revised"
				revised.Revision++
				// The host owns revision-based cancellation. A newer C02
				// event alone does not cancel the Adapter.Recall context.
				cancel()
				a.Observe(revised)
				want = r.Outcomes["canceled"]
			}
			// Unblock the reply only after invalidating the request.
			releaseReply()
			select {
			case got := <-result:
				c09ConsumerStatus(t, got.err, want)
				if len(got.snapshot.Facts) != 0 || got.snapshot.RequestID != "" || p.reads.Load() != 1 {
					t.Fatal("late evidence leaked or caused another transaction", got, p.reads.Load(), p.writes.Load())
				}
				a.Close()
				out, err := a.Wait(context.Background())
				wantWrites := int32(1)
				if reason == "revision" {
					wantWrites++
				}
				if err != nil || p.writes.Load() != wantWrites {
					t.Fatal("unexpected write count after late reply", out, err, p.writes.Load())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("consumer did not finish after late reply")
			}
		})
	}
}

func TestC09ConsumerSyncDeletionFixtures(t *testing.T) {
	r := c09ConsumerLoad(t)
	call := r.Exchanges["sync"]
	f, p := c09NewPeer(t, r)
	a := f.attach(t)
	c09ConsumerStatus(t, f.engine.Sync(context.Background(), a.scope), call.Response.Status)
	authorized := r.SyncAuthorized
	c09ConsumerStatus(t, f.engine.Sync(context.Background(), authorized.Scope), call.Response.Status)
	if p.reads.Load() != 0 || p.writes.Load() != 0 {
		t.Fatal("unsupported sync touched the selected instance")
	}

	s := authorized.Sync
	change := r.AccessChanges[2]
	if change.Change != "sync_revoked" || change.TargetID != s.TargetID || change.ScopeVersion <= s.GrantVersion ||
		authorized.Scope.Version != s.GrantVersion || authorized.InstanceID != call.Request.InstanceID ||
		authorized.RequestID == call.Request.RequestID || s != call.Request.Sync ||
		!slices.Contains(authorized.Scope.Actions, "memory.sync") || slices.Contains(a.scope.Actions, "memory.sync") {
		t.Fatal("invalid sync revocation fixture", change)
	}
	var cleanupID string
	for _, state := range []string{"gap", "revoked", "applied"} {
		reply, ok := c09ReplaySync(authorized, func() c09SyncReply { return r.SyncExamples[state] })
		receipt := reply.Sync
		if !ok || receipt.State != state || len(receipt.Cleanup) != 1 {
			t.Fatalf("unexpected %s sync receipt: %+v", state, reply)
		}
		clean := receipt.Cleanup[0]
		if cleanupID == "" {
			cleanupID = clean.CleanupID
		}
		ack, clearance := s.AfterSeq, "pending"
		if state == "applied" {
			ack, clearance = s.ThroughSeq, "complete"
		}
		if cleanupID == "" || clean.CleanupID != cleanupID || clean.Watermark != s.ThroughSeq ||
			receipt.AckThrough != ack || clean.State != clearance {
			t.Fatalf("wrong cursor or cleanup state for %s: %+v", state, receipt)
		}
	}

	t.Run("after_seq_above_through_seq", func(t *testing.T) {
		request := authorized
		request.Sync.AfterSeq = request.Sync.ThroughSeq + 1
		reply, ok := c09ReplaySync(request, func() c09SyncReply {
			t.Fatal("inverted cursor reached the sync peer")
			return c09SyncReply{}
		})
		if ok || reply.Status != "" || len(reply.Sync.Cleanup) != 0 {
			t.Fatalf("inverted cursor returned a receipt: %+v", reply)
		}
	})
	t.Run("ack_through_above_through_seq", func(t *testing.T) {
		peerReply := r.SyncExamples["applied"]
		peerReply.Sync.AckThrough = s.ThroughSeq + 1
		reply, ok := c09ReplaySync(authorized, func() c09SyncReply { return peerReply })
		if ok || reply.Sync.AckThrough != 0 || len(reply.Sync.Cleanup) != 0 {
			t.Fatalf("out-of-range acknowledgment returned a cursor or cleanup: %+v", reply)
		}
	})
}

// c09ReplaySync drives the wire exchange with a stub peer because Engine.Sync is disabled.
func c09ReplaySync(request c09SyncRequest, peer func() c09SyncReply) (c09SyncReply, bool) {
	s := request.Sync
	if s.AfterSeq > s.ThroughSeq {
		return c09SyncReply{}, false
	}
	reply := peer()
	if reply.Operation != "Sync" || reply.InstanceID != request.InstanceID || reply.RequestID != request.RequestID ||
		reply.Status != "ok" || reply.Sync.TargetID != s.TargetID || reply.Sync.GrantVersion != s.GrantVersion ||
		reply.Sync.BatchID != s.BatchID || reply.Sync.AckThrough > s.ThroughSeq {
		return c09SyncReply{}, false
	}
	return reply, true
}
