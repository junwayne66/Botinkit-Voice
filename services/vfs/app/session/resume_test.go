package session

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/model"
)

type recoveryClock struct{ ms atomic.Int64 }

func (c *recoveryClock) now() time.Time { return time.UnixMilli(c.ms.Load()) }

func syntheticRecovery() (*recoveryClock, PolicyOptions) {
	clock := &recoveryClock{}
	store := NewResumeStore(2)
	store.now = clock.now
	return clock, PolicyOptions{OriginalCallKey: "synthetic-call", ConnectionGeneration: 4, Recovery: &ResumeBinding{
		Store: store, Owner: "synthetic-subject/scope-v1", Device: "synthetic-device", Active: func() bool { return true },
	}}
}

func openRecovery(t *testing.T, p model.Provider, options PolicyOptions, previous *harness, failWrite string) *harness {
	t.Helper()
	h := runCallHarness(t, p, "", func(s *session) {
		s.setPolicy(options)
		s.live = nil
		if failWrite != "" {
			write := s.write
			s.write = func(kind int, data []byte) error {
				if bytes.Contains(data, []byte(`"type":"`+failWrite+`"`)) {
					return errors.New("synthetic transport write failure")
				}
				return write(kind, data)
			}
		}
	})
	if previous != nil {
		h.serial, h.seq, h.id = previous.serial, previous.seq, previous.id
	} else if options.Recovery == nil || !options.Recovery.Resume {
		h.hello = h.next("session.created")
	}
	return h
}

func recoveryAttempt(options PolicyOptions) PolicyOptions {
	b := *options.Recovery
	b.Resume = true
	options.Recovery = &b
	return options
}

func recoveryRequest(h *harness, outage int) fields {
	return fields{"resume_token": h.hello["resume_token"], "last_server_event_seq": h.seq, "muted": false,
		"outage_ms": outage, "outage_source": "socket_error", "outage_error_ms": 0}
}

func suspendRecovery(t *testing.T, h *harness) Event {
	t.Helper()
	close(h.in)
	h.wait()
	e := nextEvidence(t, h)
	if e.Kind != "CallSuspended" || e.Reason != "disconnect" || e.EndConfirmed {
		t.Fatal(e)
	}
	return e
}

func nextEvidence(t *testing.T, h *harness) Event {
	t.Helper()
	select {
	case e := <-h.evidence:
		return e
	case <-time.After(time.Second):
		t.Fatal("missing call evidence")
		return Event{}
	}
}

func reachRecovery(options PolicyOptions, h *harness, token string) bool {
	b := options.Recovery
	return b.Store.Reach(b.Device, h.hello["session_id"].(string), "gold", token)
}

func recoveryHello(t *testing.T, h *harness, old any, muted bool) {
	t.Helper()
	h.hello = h.next("session.created")
	token, _ := h.hello["resume_token"].(string)
	if h.hello["resumed"] != true || token == "" || token == old || h.hello["muted"] != muted {
		t.Fatal(h.hello)
	}
}

func recoveryReady(t *testing.T, h *harness, muted bool, policy string) fields {
	t.Helper()
	snapshot := h.next("session.snapshot")
	ready := h.next("session.ready")
	for _, m := range []fields{snapshot, ready} {
		if m["base_server_event_seq"] != float64(h.seq) || m["conversation_id"] != "gold" ||
			m["muted"] != muted || m["policy"] != policy || m["resume_token"] != nil {
			t.Fatal(m)
		}
	}
	if snapshot["mode"] != "call" {
		t.Fatal(snapshot)
	}
	return snapshot
}

func TestOfflineRecoveryRequiresHostBinding(t *testing.T) {
	_, options := syntheticRecovery()
	p := scripted()
	for _, recovery := range []*ResumeBinding{nil, {Store: options.Recovery.Store, Device: options.Recovery.Device, Active: options.Recovery.Active}} {
		h := openRecovery(t, p, PolicyOptions{Recovery: recovery}, nil, "")
		if h.hello["resume_token"] != nil || h.hello["capabilities"].(fields)["supports"].(fields)["session_resume"] != false {
			t.Fatal(h.hello)
		}
		h.start()
		h.command("session.resume", fields{"owner": options.Recovery.Owner, "device": options.Recovery.Device, "resume_token": "self-report"})
		if m := h.next("error"); m["code"] != "unsupported" {
			t.Fatal(m)
		}
		h.wait()
		if e := nextEvidence(t, h); e.Kind != "CallEnded" {
			t.Fatal(e)
		}
	}
}

func TestOfflineRecoveryWindow(t *testing.T) {
	for _, tc := range []struct {
		name                string
		reach, auth, outage int
		recorded, eligible  bool
	}{
		{"29 seconds plus authentication", 29000, 33000, 29000, true, true},
		{"last millisecond plus authentication", 30000, 34000, 30000, true, true},
		{"one millisecond late despite self report", 30001, 34000, 29000, true, false},
		{"first authenticated request at threshold", 0, 30000, 30000, false, true},
		{"self report without an early trusted anchor", 0, 30001, 29000, false, false},
		{"client reports over window", 29000, 33000, 30001, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock, options := syntheticRecovery()
			p := scripted()
			h := openRecovery(t, p, options, nil, "")
			h.start()
			old := suspendRecovery(t, h)
			token := h.hello["resume_token"].(string)
			if tc.recorded {
				clock.ms.Store(int64(tc.reach))
				if reachRecovery(options, h, "wrong") || reachRecovery(options, h, token) != (tc.reach <= 30000) {
					t.Fatal("reach accepted a wrong proof or misread the threshold")
				}
			}
			clock.ms.Store(int64(tc.auth))
			n := openRecovery(t, p, recoveryAttempt(options), h, "")
			n.command("session.resume", recoveryRequest(h, tc.outage))
			if !tc.eligible {
				if m := n.next("conversation.ended"); m["reason"] != "resume_expired" {
					t.Fatal(m)
				}
				n.wait()
				e := nextEvidence(t, h)
				if !e.EndConfirmed || e.OriginalCallKey != old.OriginalCallKey || e.Reason != "resume_expired" {
					t.Fatal(e)
				}
				return
			}
			recoveryHello(t, n, token, false)
			recoveryReady(t, n, false, "normal")
			n.end()
			if e := nextEvidence(t, n); e.OriginalCallKey != old.OriginalCallKey || e.ConnectionID == old.ConnectionID || e.EventID == old.EventID {
				t.Fatal(old, e)
			}
		})
	}
}

func TestOfflineRecoveryRejectedRequestDoesNotAnchorWindow(t *testing.T) {
	for _, name := range []string{"future server sequence", "different subject"} {
		t.Run(name, func(t *testing.T) {
			clock, options := syntheticRecovery()
			p := scripted()
			h := openRecovery(t, p, options, nil, "")
			h.start()
			suspendRecovery(t, h)

			clock.ms.Store(30000)
			candidate := recoveryAttempt(options)
			req := recoveryRequest(h, 30000)
			if name == "future server sequence" {
				req["last_server_event_seq"] = h.seq + 1
			} else {
				candidate.Recovery.Owner = "replacement-person/scope-v1"
			}
			rejected := openRecovery(t, p, candidate, nil, "")
			rejected.command("session.resume", req)
			if m := rejected.next("error"); m["code"] != "resume_unavailable" || m["retryable"] != false || m["conversation_id"] != nil {
				t.Fatal(m)
			}
			rejected.wait()

			clock.ms.Store(30001)
			late := openRecovery(t, p, recoveryAttempt(options), h, "")
			late.command("session.resume", recoveryRequest(h, 30000))
			if m := late.next("conversation.ended"); m["reason"] != "resume_expired" || m["new_call_required"] != true {
				t.Fatal(m)
			}
			late.wait()
			if e := nextEvidence(t, h); !e.EndConfirmed || e.Reason != "resume_expired" {
				t.Fatal(e)
			}
		})
	}
}

func TestOfflineRecoveryRejectsWrongOwnerDeviceCallAndRevocation(t *testing.T) {
	clock, options := syntheticRecovery()
	var revoked atomic.Bool
	options.Recovery.Active = func() bool { return !revoked.Load() }
	p := scripted()
	h := openRecovery(t, p, options, nil, "")
	h.start()
	suspendRecovery(t, h)

	deny := func(candidate PolicyOptions, req fields) {
		t.Helper()
		n := openRecovery(t, p, candidate, nil, "")
		n.command("session.resume", req)
		if m := n.next("error"); m["code"] != "resume_unavailable" || m["resume_token"] != nil {
			t.Fatal(m)
		}
		n.wait()
		if len(n.out) != 0 || len(n.evidence) != 0 {
			t.Fatal("denied socket exposed original call state")
		}
	}
	wrong := recoveryAttempt(options)
	wrong.Recovery.Owner = "replacement-person/scope-v1"
	deny(wrong, recoveryRequest(h, 20000))
	wrong = recoveryAttempt(options)
	wrong.Recovery.Device = "replacement-device"
	deny(wrong, recoveryRequest(h, 20000))
	wrong = recoveryAttempt(options)
	wrong.OriginalCallKey = "other-call"
	deny(wrong, recoveryRequest(h, 20000))
	wrong = recoveryAttempt(options)
	wrong.Recovery.Active = func() bool { return false }
	deny(wrong, recoveryRequest(h, 20000))
	req := recoveryRequest(h, 20000)
	req["resume_token"] = "arbitrary"
	deny(recoveryAttempt(options), req)
	// A new valid synthetic ticket cannot reinstate the revoked old scope.
	newTicket := recoveryAttempt(options)
	newTicket.Recovery.Active = func() bool { return true }
	n := openRecovery(t, p, newTicket, h, "")
	req = recoveryRequest(h, 20000)
	req["playback_pending"] = true
	n.command("session.resume", req)
	recoveryHello(t, n, h.hello["resume_token"], false)
	revoked.Store(true)
	clock.ms.Store(20000)
	n.command("conversation.end", nil)
	if m := n.next("error"); m["code"] != "resume_unavailable" || m["retryable"] != false {
		t.Fatal(m)
	}
	n.wait()
	if reachRecovery(options, h, h.hello["resume_token"].(string)) || len(n.out) != 0 || len(h.evidence) != 0 {
		t.Fatal("revoked handshake accepted reach or changed the old call")
	}
	deny(newTicket, recoveryRequest(h, 20000))
}

func TestOfflineRecoveryRetriesKeepAnchorAndRotateAfterReady(t *testing.T) {
	clock, options := syntheticRecovery()
	p := scripted()
	h := openRecovery(t, p, options, nil, "")
	h.start()
	old := suspendRecovery(t, h)
	token := h.hello["resume_token"].(string)
	clock.ms.Store(29000)
	if !reachRecovery(options, h, token) {
		t.Fatal("trusted arrival was lost")
	}
	missing := openRecovery(t, p, recoveryAttempt(options), h, "")
	close(missing.in)
	missing.wait()

	clock.ms.Store(33000)
	n := openRecovery(t, p, recoveryAttempt(options), h, "")
	req := recoveryRequest(h, 29000)
	req["playback_pending"] = true
	n.command("session.resume", req)
	recoveryHello(t, n, token, false)
	competing := openRecovery(t, p, recoveryAttempt(options), nil, "")
	competing.command("session.resume", recoveryRequest(h, 29000))
	if reject := competing.next("error"); reject["code"] != "resume_unavailable" {
		t.Fatal(reject)
	}
	competing.wait()
	n.send(websocket.BinaryMessage, uplink(1, 0, 0, 900))
	if reject := n.next("error"); reject["code"] != "resume_unavailable" || reject["retryable"] != true {
		t.Fatal(reject)
	}
	n.wait()

	failed := openRecovery(t, p, recoveryAttempt(options), n, "session.ready")
	failed.command("session.resume", recoveryRequest(h, 29000))
	recoveryHello(t, failed, token, false)
	failed.next("session.snapshot")
	failed.wait()
	failed.serial++ // The failing transport received the next serial at its writer.
	if len(failed.out) != 0 || len(h.evidence) != 0 {
		t.Fatal("failed handoff became live or ended the original call")
	}

	clock.ms.Store(36000)
	if !reachRecovery(options, h, token) || reachRecovery(options, h, failed.hello["resume_token"].(string)) {
		t.Fatal("retry refreshed first reach or committed a provisional proof")
	}
	resumed := openRecovery(t, p, recoveryAttempt(options), failed, "")
	resumed.command("session.resume", recoveryRequest(h, 29000))
	recoveryHello(t, resumed, token, false)
	recoveryReady(t, resumed, false, "normal")
	pauseAgain := suspendRecovery(t, resumed)
	if pauseAgain.OriginalCallKey != old.OriginalCallKey || pauseAgain.ConnectionID == old.ConnectionID {
		t.Fatal(old, pauseAgain)
	}
	clock.ms.Store(65000)
	stale := openRecovery(t, p, recoveryAttempt(options), nil, "")
	stale.command("session.resume", recoveryRequest(h, 29000))
	if m := stale.next("error"); m["code"] != "resume_unavailable" || m["retryable"] != false || m["conversation_id"] != nil {
		t.Fatal(m)
	}
	stale.wait()
	if reachRecovery(options, h, token) || !reachRecovery(options, resumed, resumed.hello["resume_token"].(string)) {
		t.Fatal("a successful reconnect did not replace the proof for the next outage")
	}
	last := openRecovery(t, p, recoveryAttempt(options), resumed, "")
	last.command("session.resume", recoveryRequest(resumed, 29000))
	recoveryHello(t, last, resumed.hello["resume_token"], false)
	recoveryReady(t, last, false, "normal")
	last.end()
}

func TestOfflineRecoveryOfflineEnd(t *testing.T) {
	for _, pending := range []bool{false, true} {
		_, options := syntheticRecovery()
		p := scripted()
		h := openRecovery(t, p, options, nil, "")
		h.start()
		old := suspendRecovery(t, h)
		n := openRecovery(t, p, recoveryAttempt(options), h, "")
		end := fields{"resume_token": h.hello["resume_token"]}
		if pending {
			req := recoveryRequest(h, 10)
			req["playback_pending"] = true
			n.command("session.resume", req)
			recoveryHello(t, n, end["resume_token"], false)
			end = nil
		}
		n.endWithProof(end)
		e := nextEvidence(t, h)
		if e.Reason != "hangup" || !e.EndConfirmed || e.OriginalCallKey != old.OriginalCallKey ||
			reachRecovery(options, h, h.hello["resume_token"].(string)) {
			t.Fatal(e)
		}
	}
}

func (h *harness) endWithProof(m fields) {
	h.Helper()
	h.command("conversation.end", m)
	h.next("conversation.ended")
	h.ack()
	h.wait()
	if len(h.out) != 0 {
		h.Fatal("offline hangup restarted media")
	}
}

func recoveryPolicy(t *testing.T, options PolicyOptions, lines ...string) (PolicyOptions, *policyFixture) {
	t.Helper()
	fixture, p, _, _ := policyTestSession(t, lines...)
	options.Access = fixture.intent.options.Access
	options.OriginalCallKey = fixture.callKey()
	options.Attribute = fixture.intent.options.Attribute
	options.Intent, options.Answer = p, p
	options.ParseDestination, options.AnswerDestination = "fixture", "fixture"
	return options, p
}

func TestOfflineRecoveryKeepsR3ListenAndDropsOldWork(t *testing.T) {
	clock, options := syntheticRecovery()
	options, p := recoveryPolicy(t, options, "合成问题？", "等口令再回答", "恢复正常对话", "你怎么看？", "开始对话", "合成问题？")
	p.inspect = func(in IntentInput) IntentRestrictions {
		if in.Text == "等口令再回答" {
			return IntentRestrictions{Control: ControlListen, ListenCondition: ListenUntilResumed, ResumeText: "开始对话"}
		}
		return IntentRestrictions{}
	}
	cancelled, release := make(chan struct{}), make(chan struct{})
	releaseOld := sync.OnceFunc(func() { close(release) })
	defer releaseOld()
	p.respond = func(ctx context.Context, req AnswerRequest) (AnswerCandidate, error) {
		if req.Key.ConnectionGeneration == 4 {
			<-ctx.Done()
			close(cancelled)
			<-release
			return AnswerCandidate{Key: req.Key, DecisionID: req.DecisionID, Text: "旧候选"}, nil
		}
		return AnswerCandidate{Key: req.Key, DecisionID: req.DecisionID, Text: "新候选"}, nil
	}
	h := openRecovery(t, p, options, nil, "")
	h.snapshots("final_only")
	h.submit(1)
	h.final(1, "合成问题？", 1)
	select {
	case <-p.answer:
	case <-time.After(time.Second):
		t.Fatal("first candidate never started")
	}
	h.submit(2)
	h.final(2, "等口令再回答", 1)
	h.next("conversation.response_policy")
	for range 2 {
		nextEvidence(t, h)
	}
	h.command("input_audio_mute.commit", nil)
	h.ack()
	old := suspendRecovery(t, h)
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("old work did not cancel")
	}
	clock.ms.Store(10)
	n := openRecovery(t, p, recoveryAttempt(options), h, "")
	n.command("session.resume", recoveryRequest(h, 10))
	recoveryHello(t, n, h.hello["resume_token"], true)
	snap := recoveryReady(t, n, true, "listen_only")
	if snap["input_epoch"] != float64(2) || snap["output_epoch"] != float64(0) || len(snap["terminated_responses"].([]any)) != 0 {
		t.Fatal(snap)
	}
	releaseOld()
	n.samples(2, 0, 4)
	n.command("input_audio_unmute.commit", nil)
	n.ack()
	for i, line := range []string{"恢复正常对话", "你怎么看？", "开始对话"} {
		ep := uint16(i + 3)
		n.submit(ep)
		n.final(ep, line, 1)
		policy := "listen_only"
		if i == 2 {
			policy = "normal"
			if m := n.next("conversation.response_policy"); m["policy"] != policy {
				t.Fatal(m)
			}
		}
		if e := nextEvidence(t, n); e.Kind != "FinalEvent" || e.InputEpoch != ep || e.Policy != policy {
			t.Fatal(e)
		}
	}
	if len(p.answer) != 0 || len(p.spoken) != 0 {
		t.Fatal("reconnect or release started an automatic answer")
	}
	n.submit(6)
	n.final(6, "合成问题？", 1)
	r := n.output()
	select {
	case req := <-p.answer:
		if req.Key.OriginalCallKey != old.OriginalCallKey || req.Key.ConnectionGeneration != 5 || req.Key.InputEpoch != 6 || req.ListenContext != "" {
			t.Fatal(req)
		}
	case <-time.After(time.Second):
		t.Fatal("new candidate never started")
	}
	if spoken := <-p.spoken; spoken != "新候选" || len(p.spoken) != 0 {
		t.Fatal(spoken)
	}
	n.stopPlayback(r, "done", 1, 20, 20)
	n.end()
}

func TestOfflineRecoveryDisconnectCancelsAndReconcilesOnlyPlaybackCursor(t *testing.T) {
	_, options := syntheticRecovery()
	options, p := recoveryPolicy(t, options, "合成问题？", "合成问题？", "合成问题？")
	cancelled, release := make(chan struct{}), make(chan struct{})
	releaseOld := sync.OnceFunc(func() { close(release) })
	defer releaseOld()
	p.respond = func(ctx context.Context, req AnswerRequest) (AnswerCandidate, error) {
		if req.Key.ConnectionGeneration == 4 {
			<-ctx.Done()
			close(cancelled)
			<-release
		}
		return AnswerCandidate{Key: req.Key, DecisionID: req.DecisionID, Text: "合成答复。"}, nil
	}
	h := openRecovery(t, p, options, nil, "")
	h.snapshots("final_only")
	h.submit(1)
	h.final(1, "合成问题？", 1)
	select {
	case <-p.answer:
	case <-time.After(time.Second):
		t.Fatal("answer did not start")
	}
	nextEvidence(t, h)
	suspendRecovery(t, h)
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("disconnect did not cancel the active model context")
	}
	n := openRecovery(t, p, recoveryAttempt(options), h, "")
	n.command("session.resume", recoveryRequest(h, 1))
	recoveryHello(t, n, h.hello["resume_token"], false)
	recoveryReady(t, n, false, "normal")
	releaseOld()
	n.submit(2)
	n.final(2, "合成问题？", 1)
	r := n.output()
	nextEvidence(t, n)
	old := suspendRecovery(t, n)

	failed := openRecovery(t, p, recoveryAttempt(options), n, "session.snapshot")
	req := recoveryRequest(n, 1)
	req["playback_pending"] = true
	failed.command("session.resume", req)
	recoveryHello(t, failed, n.hello["resume_token"], false)
	failed.stopPlayback(r, "disconnect", 1, 12, 8)
	failed.wait()
	failed.serial++
	if len(n.evidence) != 0 {
		t.Fatal("a failed snapshot committed a stop receipt")
	}

	last := openRecovery(t, p, recoveryAttempt(options), failed, "")
	last.id = n.id
	last.command("session.resume", req)
	recoveryHello(t, last, n.hello["resume_token"], false)
	last.stopPlayback(r, "disconnect", 1, 12, 8)
	snapshot := recoveryReady(t, last, false, "normal")
	boundaries := snapshot["terminated_responses"].([]any)
	if len(boundaries) != 1 || boundaries[0].(fields)["played_ms"] != float64(8) ||
		boundaries[0].(fields)["position_ms"] != float64(12) || boundaries[0].(fields)["response_id"] != r["response_id"] ||
		snapshot["output_epoch"] != r["epoch"] {
		t.Fatal(snapshot)
	}
	e := nextEvidence(t, n)
	if e.Kind != "PlaybackPrefix" || e.Text != "" || !e.Final || e.ConnectionID != old.ConnectionID ||
		e.OriginalCallKey != old.OriginalCallKey || e.PlayedMS != 8 || len(n.evidence) != 0 {
		t.Fatal(e)
	}
	last.samples(2, 0, 12)
	last.submit(3)
	last.final(3, "合成问题？", 1)
	after := nextEvidence(t, last)
	if after.EventID == e.EventID || after.Kind != "FinalEvent" {
		t.Fatal("duplicate post-resume evidence ID", e.EventID, after.EventID, after.Kind)
	}
	fresh := last.output()
	if fresh["response_id"] == r["response_id"] || fresh["epoch"] != float64(2) || len(p.spoken) != 2 {
		t.Fatal(fresh)
	}
	last.command("response.cancel", fields{"epoch": r["epoch"], "response_id": r["response_id"]})
	last.ack()
	last.stopPlayback(fresh, "done", 1, 20, 20)
	last.end()
}

func TestOfflineRecoveryRetryDoesNotExtendRetention(t *testing.T) {
	clock, options := syntheticRecovery()
	p := scripted()
	h := openRecovery(t, p, options, nil, "")
	h.start()
	suspendRecovery(t, h)
	token := h.hello["resume_token"].(string)
	clock.ms.Store(29000)
	if !reachRecovery(options, h, token) {
		t.Fatal("missing trusted arrival")
	}
	clock.ms.Store(59000)
	n := openRecovery(t, p, recoveryAttempt(options), h, "")
	req := recoveryRequest(h, 29000)
	req["playback_pending"] = true
	n.command("session.resume", req)
	recoveryHello(t, n, token, false)
	clock.ms.Store(60000)
	close(n.in)
	n.wait()
	e := nextEvidence(t, h)
	if !e.EndConfirmed || e.Reason != "resume_expired" || e.OriginalCallKey != options.OriginalCallKey {
		t.Fatal(e)
	}
	if reachRecovery(options, h, token) || len(h.evidence) != 0 {
		t.Fatal("failed attempt extended retention or duplicated expiry")
	}
}
