package session

import (
	"context"
	"crypto/sha256"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// ResumeBinding is constructed by the host after authenticating this connection.
// Owner identifies the verified subject and versioned authorization scope. A
// device ticket alone cannot supply it. Active must be safe to call concurrently
// and stay valid across disconnect while that authorization remains in force.
// The host cancels the connection context when authorization is revoked.
type ResumeBinding struct {
	Store         *ResumeStore
	Owner, Device string
	Active        func() bool
	Resume        bool // The host expects recovery as the first control after fresh authentication.
}

func (b ResumeBinding) enabled() bool {
	return b.Store != nil && b.Store.limit > 0 && b.Owner != "" && b.Device != "" && b.Active != nil
}

func (b ResumeBinding) active() bool { return !b.enabled() || b.Active() }

const (
	resumeWindow    = 30 * time.Second
	resumeRetention = 60 * time.Second
)

// ResumeStore holds disconnected calls for one host instance.
type ResumeStore struct {
	mu    sync.Mutex
	saved map[string]*checkpoint
	limit int
	now   func() time.Time
}

func NewResumeStore(limit int) *ResumeStore {
	return &ResumeStore{saved: make(map[string]*checkpoint), limit: limit, now: time.Now}
}

// Keep only control state and playback cursors across the socket boundary.
type checkpoint struct {
	sid, cid, key, owner, device, policy string
	serial, seq, observed, generation    int
	muted, snapshots                     bool
	high, origin                         int64
	epoch                                uint16
	recent                               map[string]fields
	ids                                  []string
	version                              int
	waiting, finishedUsed, retainDenied  bool
	listen                               ListenCondition
	resumeText                           string
	cursor                               *reply
	awaitingStop                         bool
	active                               func() bool
	proof                                [32]byte
	parked, expires, reachable           time.Time
	claimed                              bool
	timer                                *time.Timer
	notify                               Observer
	expired                              Event
}

// Reach records the first server-observed arrival with the old proof and
// device binding. It grants no admission and exposes no call state.
func (store *ResumeStore) Reach(device, sid, cid, token string) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	cp := store.saved[sid]
	now := store.now()
	if cp == nil || device != cp.device || !cp.validProof(cid, token, now) {
		return false
	}
	return cp.markReach(now)
}

func (cp *checkpoint) validProof(cid, token string, now time.Time) bool {
	return cid == cp.cid && token != "" && cp.proof == sha256.Sum256([]byte(token)) && now.Before(cp.expires) && cp.active()
}

func (cp *checkpoint) markReach(now time.Time) bool {
	if cp.reachable.IsZero() {
		cp.reachable = now
	}
	return !cp.reachable.Before(cp.parked) && cp.reachable.Sub(cp.parked) <= resumeWindow
}

func (s *session) finish(err error) {
	if s.workspace {
		_ = s.jobs.End(s.sid, false)
	}
	if s.desk != nil {
		s.closeDiscussion(s.desk.lastSeen)
		s.desk.temporary = false
		s.desk.notes, s.desk.notesClipped = nil, false
	}
	cancelled := s.ctx.Err() != nil
	s.stop()
	if s.closed || s.cid == "" {
		return
	}
	_, rejected := err.(invalid)
	if !cancelled && !rejected && s.recovery.enabled() && s.recovery.active() && s.recovery.Store.park(s) {
		return
	}
	s.observe(Event{Kind: "CallEnded", Reason: "disconnect"})
}

func (store *ResumeStore) park(s *session) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.saved) >= store.limit || store.saved[s.sid] != nil {
		return false
	}
	now := store.now()
	p := s.intent
	cp := &checkpoint{
		sid: s.sid, cid: s.cid, key: s.callKey(), owner: s.recovery.Owner, device: s.recovery.Device, policy: s.policy,
		serial: s.serial, seq: s.seq, generation: max(1, p.options.ConnectionGeneration),
		muted: s.muted, snapshots: s.snapshots, high: s.high, origin: s.origin, epoch: s.epoch, recent: s.recent, ids: s.ids,
		version: p.version, waiting: p.waiting, finishedUsed: p.finishedUsed, retainDenied: p.retainDenied,
		listen: p.listen, resumeText: p.resumeText, active: s.recovery.Active, proof: s.resumeProof,
		parked: now, expires: now.Add(resumeRetention), notify: s.observer,
	}
	r := s.reply
	if r == nil {
		r = s.retired
	}
	if r != nil && r.epoch == s.epoch && r.sentSamples > 0 && (r.grant == nil || r.grant.allowed()) {
		cp.cursor = &reply{ids: r.ids, epoch: r.epoch, inputEpoch: r.inputEpoch, segmentID: r.segmentID,
			lastAck: r.lastAck, position: r.position, played: r.played, sentSamples: r.sentSamples,
			qualityInfo: r.qualityInfo, grant: r.grant}
		if r.pending != nil {
			cp.cursor.pending = &playback{samples: r.pending.samples}
		}
		cp.awaitingStop = true
	} else if s.resumeCursor != nil && s.resumeCursor.epoch == s.epoch {
		cp.cursor = s.resumeCursor
	}
	s.observe(Event{Kind: "CallSuspended", Reason: "disconnect"})
	cp.observed = s.observed
	cp.expired = s.stamp(Event{Kind: "CallEnded", Reason: "resume_expired", EndConfirmed: true, Final: true})
	store.saved[s.sid] = cp
	cp.timer = time.AfterFunc(resumeRetention, func() { store.expire(cp) })
	return true
}

func (store *ResumeStore) expire(cp *checkpoint) {
	store.mu.Lock()
	if store.saved[cp.sid] != cp || cp.claimed {
		store.mu.Unlock()
		return
	}
	delete(store.saved, cp.sid)
	store.mu.Unlock()
	cp.notifyExpired(store.now())
}

func (cp *checkpoint) notifyExpired(now time.Time) {
	if cp.notify != nil {
		event := cp.expired
		event.OccurredAt = now
		cp.notify(event)
	}
}

func (store *ResumeStore) claim(s *session, m fields) (*checkpoint, bool) {
	sid, _ := m["session_id"].(string)
	cid, _ := m["conversation_id"].(string)
	token, _ := m["resume_token"].(string)
	b := s.recovery
	store.mu.Lock()
	defer store.mu.Unlock()
	cp := store.saved[sid]
	now := store.now()
	hostKey := s.intent.options.OriginalCallKey
	if cp == nil || cp.claimed || cp.owner != b.Owner || cp.device != b.Device ||
		hostKey != "" && hostKey != cp.key || !cp.validProof(cid, token, now) {
		return nil, false
	}
	var withinWindow bool
	if m["type"] == "conversation.end" {
		_, number := controlNumber(m)
		if number <= cp.high {
			return nil, false
		}
	} else {
		last := integer(m["last_server_event_seq"])
		if last < 0 || last > int64(cp.seq) {
			return nil, false
		}
		withinWindow = cp.markReach(now)
	}
	cp.claimed = true
	return cp, withinWindow
}

func (store *ResumeStore) release(cp *checkpoint, serial int, committed bool) {
	store.mu.Lock()
	now := store.now()
	expired := !now.Before(cp.expires)
	if committed || expired {
		delete(store.saved, cp.sid)
		cp.timer.Stop()
	} else {
		cp.serial = serial
		cp.claimed = false
	}
	store.mu.Unlock()
	if expired && !committed {
		cp.notifyExpired(now)
	}
}

func (s *session) restore(cp *checkpoint) {
	s.sid, s.cid, s.policy = cp.sid, cp.cid, cp.policy
	s.serial, s.seq, s.observed = cp.serial, cp.seq, cp.observed
	s.muted, s.snapshots, s.origin, s.epoch = cp.muted, cp.snapshots, cp.origin, cp.epoch
	s.high, s.recent, s.ids = cp.high, maps.Clone(cp.recent), slices.Clone(cp.ids)
	p := s.intent
	p.options.OriginalCallKey, p.options.ConnectionGeneration = cp.key, cp.generation+1
	p.version, p.waiting, p.listen, p.resumeText = cp.version, cp.waiting, cp.listen, cp.resumeText
	p.finishedUsed, p.retainDenied = cp.finishedUsed, cp.retainDenied
	if r := cp.cursor; r != nil && (r.grant == nil || r.grant.allowed()) {
		cursor := *r
		s.resumeCursor = &cursor
	}
}

func (s *session) handshake(in <-chan packet) error {
	if s.recovery.Resume {
		return s.resumeCall(in)
	}
	if !s.recovery.active() {
		return invalid("access_changed")
	}
	return s.hello()
}

func (s *session) resumeCall(in <-chan packet) (err error) {
	var cp *checkpoint
	var withinWindow, committed bool
	defer func() {
		if code, ok := err.(invalid); ok {
			retryable := cp != nil && withinWindow && !committed && s.canResume(s.ctx, cp)
			_ = s.emit("error", fields{"code": code, "message": "connection rejected", "fatal": true, "retryable": retryable})
		}
		if cp != nil {
			s.recovery.Store.release(cp, s.serial, committed)
			if !committed {
				s.cid = ""
			}
		}
	}()
	if !s.recovery.enabled() || !s.recovery.active() {
		return invalid("resume_unavailable")
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	defer cancel()
	m, err := readRecovery(ctx, in)
	if err != nil {
		return err
	}
	if !validResumeControl(m) || !s.recovery.active() || ctx.Err() != nil {
		return invalid("resume_unavailable")
	}
	cp, withinWindow = s.recovery.Store.claim(s, m)
	if cp == nil {
		return invalid("resume_unavailable")
	}
	if !s.canResume(ctx, cp) {
		s.serial = cp.serial
		return invalid("access_changed")
	}
	s.restore(cp)
	current, connection := s.observer, s.connectionID
	s.observer, s.connectionID = cp.notify, cp.expired.ConnectionID
	if m["type"] == "conversation.end" {
		committed = true
		delete(m, "resume_token")
		return s.acceptControl(m)
	}
	if integer(m["outage_ms"]) > resumeWindow.Milliseconds() || !withinWindow {
		committed, s.closed = true, true
		s.observe(Event{Kind: "CallEnded", Reason: "resume_expired", EndConfirmed: true, Final: true})
		return s.emit("conversation.ended", fields{"reason": "resume_expired", "new_call_required": true})
	}
	if s.split == nil || s.live != nil && !s.snapshots {
		return invalid("resume_unavailable")
	}
	s.muted = s.muted || m["muted"] == true
	if err := s.hello(); err != nil {
		return err
	}
	var receipt Event
	if m["playback_pending"] == true {
		stop, err := readRecovery(ctx, in)
		if err != nil {
			return err
		}
		if !s.canResume(ctx, cp) {
			return invalid("resume_unavailable")
		}
		if stop["type"] == "conversation.end" {
			_, number := controlNumber(stop)
			if number <= s.high || stop["session_id"] != s.sid || stop["conversation_id"] != s.cid {
				return invalid("resume_unavailable")
			}
			committed = true
			delete(stop, "resume_token")
			return s.acceptControl(stop)
		}
		receipt, err = s.reconcileStop(cp, stop)
		if err != nil {
			return err
		}
	}
	if !s.canResume(ctx, cp) {
		return invalid("resume_unavailable")
	}
	if err := s.snapshotForResume(); err != nil {
		return err
	}
	if !s.canResume(ctx, cp) {
		return invalid("resume_unavailable")
	}
	if err := s.emit("session.ready", fields{"muted": s.muted, "policy": s.policy, "base_server_event_seq": s.seq}); err != nil {
		return err
	}
	committed = true
	if receipt.Kind != "" && cp.notify != nil {
		cp.notify(receipt)
	}
	s.observer, s.connectionID = current, connection
	return nil
}

func (s *session) reconcileStop(cp *checkpoint, m fields) (Event, error) {
	if m["type"] != "playback.stopped" {
		return Event{}, invalid("resume_unavailable")
	}
	if cp.awaitingStop {
		s.retired = s.resumeCursor
	}
	// The old observer sees reconciliation only once the handoff commits.
	var receipt Event
	s.observer = func(e Event) { receipt = e }
	delete(m, "resume_token")
	if err := s.acceptControl(m); err != nil {
		return Event{}, err
	}
	if s.retired != nil {
		return Event{}, invalid("resume_unavailable")
	}
	return receipt, nil
}

func (s *session) canResume(ctx context.Context, cp *checkpoint) bool {
	return ctx.Err() == nil && s.recovery.active() && cp.active() && s.recovery.Store.now().Before(cp.expires)
}

func readRecovery(ctx context.Context, in <-chan packet) (fields, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case p, ok := <-in:
		if !ok {
			return nil, context.Canceled
		}
		if p.kind != websocket.TextMessage {
			return nil, invalid("resume_unavailable")
		}
		return decodeControl(p.data)
	}
}

func validResumeControl(m fields) bool {
	if m["type"] == "conversation.end" {
		_, number := controlNumber(m)
		return number >= 0
	}
	_, muted := m["muted"].(bool)
	if m["type"] != "session.resume" || !muted || integer(m["outage_ms"]) < 0 || integer(m["outage_error_ms"]) < 0 {
		return false
	}
	if m["playback_pending"] != nil {
		if _, ok := m["playback_pending"].(bool); !ok {
			return false
		}
	}
	switch m["outage_source"] {
	case "socket_error", "heartbeat", "estimated", "rotation":
		return true
	}
	return false
}

func (s *session) snapshotForResume() error {
	terminated := []fields{}
	if r := s.resumeCursor; r != nil && r.lastAck >= 0 && (r.grant == nil || r.grant.allowed()) {
		terminated = append(terminated, fields{"response_id": r.ids["response_id"], "item_id": r.ids["item_id"],
			"epoch": r.epoch, "ack_seq": r.lastAck, "position_ms": r.position, "played_ms": r.played})
	}
	return s.emit("session.snapshot", fields{"mode": "call", "policy": s.policy, "config_version": 1, "muted": s.muted,
		"remaining_ms": 0, "base_server_event_seq": s.seq, "input_epoch": s.origin, "output_epoch": s.epoch,
		"input_snapshots_v1": s.snapshots, "terminated_responses": terminated})
}
