package session

import (
	"context"
	"maps"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"vfs.local/memory"
	"vfs.local/server/app/harness/tasks"
	"vfs.local/server/app/model"
)

type planner interface {
	speaker
	Read(context.Context, string, string) (string, error)
	Plan(context.Context, model.Request, model.Transcript, model.Scope, model.Publish) (model.Plan, error)
}

type offer struct {
	id       string
	turn     string
	epoch    uint16
	deadline time.Time
	draft    tasks.Draft
}

func (s *session) dropOffer() {
	if p := s.offer; p != nil {
		s.offer = nil
		_ = s.emit("task.dismissed", fields{"proposal_id": p.id})
	}
}

func (s *session) mayWrite(r *reply) bool {
	return s.workspace && s.desk != nil && !s.desk.strict && s.policy == "normal" && !s.muted && !s.closed &&
		s.speech == nil && int64(r.inputEpoch) == s.origin && !r.invited && r.scope != nil && r.scope.Tasks
}

func (s *session) handleDraft(r *reply, d tasks.Draft, noteResult chan bool) error {
	if !s.mayWrite(r) {
		return s.cancel()
	}
	if d.Kind == "save_note" {
		if noteResult == nil || !d.AfterHangup {
			return s.cancel()
		}
		ok, err := s.acceptTask(r.ids["turn_id"].(string), d)
		noteResult <- ok
		return err
	}
	p := &offer{id: randomID(12), turn: r.ids["turn_id"].(string), epoch: r.inputEpoch, deadline: time.Now().Add(time.Minute), draft: d}
	s.offer = p
	return s.emit("task.proposed", r.with(fields{"proposal_id": p.id, "draft": d, "ttl_ms": 60000}))
}

// Timers still require confirmation of the exact displayed proposal.
func (s *session) confirmTask(m fields) error {
	p := s.offer
	if p == nil || p.id != m["proposal_id"] || p.turn != m["turn_id"] {
		return nil
	}
	s.dropOffer()
	if m["accept"] != true {
		return nil
	}
	if !time.Now().Before(p.deadline) {
		return s.emit("task.rejected", fields{"reason": "expired"})
	}
	// A new utterance may revise the draft. Playing the confirmation prompt
	// (s.reply) never prevents acceptance on the Mac.
	if !s.workspace || s.desk == nil || s.desk.strict || s.policy != "normal" || s.muted || s.closed ||
		int64(p.epoch) != s.origin || s.speech != nil {
		return s.emit("task.rejected", fields{"reason": "superseded"})
	}
	_, err := s.acceptTask(p.turn, p.draft)
	return err
}

func (s *session) acceptTask(turn string, d tasks.Draft) (bool, error) {
	job, err := s.jobs.Accept(s.sid, turn, d)
	if err != nil {
		return false, s.emit("task.rejected", fields{"reason": "storage"})
	}
	s.observe(Event{Kind: "DesktopTaskAccepted"})
	return true, s.emit("task.accepted", fields{"task": job})
}

func (s *session) scopeFor(r *reply, t *model.Transcript) *model.Scope {
	if s.desk == nil || t == nil {
		return nil
	}
	if _, ok := s.split.(planner); !ok {
		return nil
	}
	state, _ := t.Metrics["asr_correction"].(string)
	scope := &model.Scope{Disputed: state == "conflict"}
	if !s.workspace || s.policy != "normal" || s.desk.strict || r.invited || state != "accepted" {
		return scope
	}
	if t.Alternative != "" || t.Metrics["asr_speech_only"] == true {
		scope.RepairOnly = true
		return scope
	}
	scope.Allow, scope.Tasks = true, t.Metrics["asr_read_only"] != true
	if r.personal != nil && scope.Tasks {
		scope.AutoMemory = true
		scope.Memories = r.personal.Recall(t.Text)
	}
	scope.Reading = s.desk.reading != nil
	scope.Read = func(ctx context.Context, id, name, args string) (string, error) {
		pending := &lookup{id: id, name: name, args: args, done: make(chan readResult, 1)}
		if err := s.sender(r)(ctx, update{lookup: pending}); err != nil {
			return "", err
		}
		select {
		case result := <-pending.done:
			return result.text, result.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	scope.Evidence = append([]string(nil), s.desk.evidence...)
	scope.Recent = s.jobs.List
	return scope
}

// Only a started read may outlive its reply, and only within this call.
// A late result updates the evidence, never the current playback queue.
type lookup struct {
	id, name, args string
	started        time.Time
	cancel         context.CancelFunc
	done           chan readResult
}
type readResult struct {
	text string
	err  error
}

func (d *discussion) cancelRead() {
	if d.reading != nil {
		d.reading.cancel()
		d.reading.done <- readResult{err: context.Canceled}
		d.reading = nil
	}
}

func (s *session) startRead(u update) error {
	a := u.lookup
	if !s.workspace || s.desk == nil || s.muted || s.policy != "normal" || s.desk.strict || u.owner.scope == nil || !u.owner.scope.Allow ||
		int64(u.owner.inputEpoch) != s.origin || s.desk.reading != nil {
		a.done <- readResult{err: context.Canceled}
		return nil
	}
	if err := s.emit("tool.started", u.owner.with(fields{"name": a.name, "call_id": a.id})); err != nil {
		return err
	}
	a.started = time.Now()
	timeout := 13 * time.Second
	if a.name == "browser_navigate" || a.name == "browser_search" {
		timeout = 16 * time.Second
	}
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	a.cancel = cancel
	s.desk.reading = a
	reader := s.split.(planner)
	go func() {
		text, err := reader.Read(ctx, a.name, a.args)
		cancel()
		_ = s.sender(u.owner)(s.ctx, update{lookup: a, result: &readResult{text, err}})
	}()
	return nil
}
func (s *session) finishRead(u update) error {
	a, v := u.lookup, u.result
	if s.desk == nil || s.desk.reading != a {
		return nil
	}
	s.desk.reading = nil
	if v.err == nil {
		facts := append(s.desk.evidence, a.name+":"+a.args+" → "+v.text)
		size := 0
		for i := len(facts) - 1; i >= 0; i-- {
			size += len(facts[i])
			if i < len(facts)-5 || size > 32000 {
				facts = facts[i+1:]
				break
			}
		}
		s.desk.evidence = facts
	}
	a.done <- *v
	status := fields{"name": a.name, "call_id": a.id, "ok": v.err == nil, "duration_ms": time.Since(a.started).Milliseconds()}
	outcome := "ok"
	if v.err != nil {
		_, outcome = model.Failure(v.err)
		status["code"] = outcome
	}
	s.observe(Event{Kind: "DesktopTool", Method: a.name, Reason: outcome, Epoch: u.owner.epoch})
	if s.reply != u.owner {
		status["turn_id"] = u.owner.ids["turn_id"]
		status["background"] = true
		return s.emit("tool.finished", status)
	}
	return s.emit("tool.finished", u.owner.with(status))
}

func (s *session) converse(ctx context.Context, r *reply, req model.Request, t model.Transcript) {
	send := s.sender(r)
	client := s.split.(planner)
	if t.Metrics == nil {
		t.Metrics = fields{}
	}
	gen, cancel := context.WithTimeout(ctx, 24*time.Second)
	emit := func(k string, m fields) error { return send(gen, update{kind: k, fields: maps.Clone(m)}) }
	plan, err := client.Plan(gen, req, t, *r.scope, emit)
	cancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		stage, code := model.Failure(err)
		t.Metrics["failure"] = stage + "." + code
		plan = model.Plan{Answer: "这次没能生成回答，能再问一次吗？"}
		if t.Metrics["tool_calls"] != nil {
			plan.Answer = "资料查到了，但我还没整理好回答。"
		}
	}
	if plan.Quiet {
		send(ctx, update{kind: "quiet"})
		return
	}
	// Save only a suggestion from the final answer, before acknowledging it.
	// The generation goroutine, not the audio loop, waits for the disk receipt.
	if plan.Memory != nil && plan.Draft == nil && r.scope.AutoMemory {
		allowed := make(chan bool, 1)
		if send(ctx, update{memoryCheck: allowed}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case ok := <-allowed:
			// The session rechecks the accepted final and current policy.
			// The member grant independently rechecks opt-in at commit.
			revision, _ := r.ids["revision"].(int)
			ev := memory.Event{TurnID: req.ID, Revision: int64(revision), Text: t.Text, Confirmed: ok, Final: true}
			if !ok || r.personal.Commit(ctx, ev, *plan.Memory) != nil {
				t.Metrics["memory_result"] = "not_saved"
				plan.NoMemoryReceipt()
			} else {
				t.Metrics["memory_result"] = plan.Memory.Kind
			}
		}
	}
	if d := plan.Draft; d != nil {
		if d.Kind == "save_note" {
			plan.Answer = "这条笔记已安排，挂断后保存。"
			if !s.jobs.WaitingNote(s.sid, d.Text) {
				// Only the session loop may accept work. Hangup and this receipt
				// must be ordered before we tell the user the note is scheduled.
				accepted := make(chan bool, 1)
				if send(ctx, update{draft: d, noteResult: accepted}) != nil {
					return
				}
				select {
				case <-ctx.Done():
					return
				case ok := <-accepted:
					if !ok {
						plan.Answer = "这次没能安排笔记。"
					}
				}
			}
		} else if send(ctx, update{draft: d}) != nil {
			return
		}
	}
	if err := s.speakPlan(ctx, client, r, req, t, plan.Answer); err != nil && ctx.Err() == nil {
		stage, code := model.Failure(err)
		send(ctx, update{kind: "error", fields: failure(stage, code)})
	}
}

// Give the first sentence to the speaker early. A long story needs the
// same bounded synthesis units after it. Keep decimal numbers and URLs intact.
func spokenParts(text string) []string {
	const target = 96
	var parts []string
	left := []rune(text)
	for len(left) > 0 {
		cut := len(left)
		if len(parts) == 0 || cut > target {
			var sentence, pause, word int
			for i, c := range left[:min(target, len(left))] {
				if i >= 6 && strings.ContainsRune("。！？", c) {
					sentence = i + 1
					if len(parts) == 0 {
						break
					}
				}
				if strings.ContainsRune("，、；：", c) || unicode.IsSpace(c) {
					pause = i + 1
				}
				if unicode.Is(unicode.Han, c) {
					word = i + 1
				}
			}
			switch {
			case sentence > 0:
				cut = sentence
			case cut > target && pause > 0:
				cut = pause
			case cut > target && word > 0:
				cut = word
			}
			for cut < len(left) && (strings.ContainsRune("。！？…’”」』）", left[cut]) || unicode.IsSpace(left[cut])) {
				cut++
			}
		}
		parts = append(parts, string(left[:cut]))
		left = left[cut:]
	}
	return parts
}

func (s *session) speakPlan(ctx context.Context, client speaker, r *reply, req model.Request, t model.Transcript, answer string) error {
	send := s.sender(r)
	parts := spokenParts(answer)
	if len(parts) == 0 {
		return invalid("invalid_audio")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type segmentAudio struct {
		v   model.Result
		err error
	}
	// An unbuffered handoff permits exactly one synthesis ahead of playout.
	// The synthesizer never receives history, evidence or the session metrics map.
	ready := make(chan segmentAudio)
	go func() {
		for _, part := range parts {
			if ctx.Err() != nil {
				return
			}
			v, err := client.Speak(ctx, model.Request{ID: req.ID, Voice: req.Voice}, model.Transcript{Text: t.Text}, part, func(string, fields) error { return nil })
			select {
			case <-ctx.Done():
				return
			case ready <- segmentAudio{v, err}:
			}
			if err != nil {
				return
			}
		}
	}()
	result := model.Result{Answer: answer, Text: t.Text, Metrics: t.Metrics}
	var start time.Time
	offset := 0
	for i, part := range parts {
		var current segmentAudio
		select {
		case <-ctx.Done():
			return ctx.Err()
		case current = <-ready:
		}
		if current.err != nil {
			return current.err
		}
		v := current.v
		// Retain the original total ceiling of two decoded 24 MiB chunks.
		if len(v.Audio) == 0 || len(v.Audio)%2 != 0 || len(result.Audio)+len(v.Audio) > 48<<20 {
			return invalid("invalid_audio")
		}
		position := int64(len(result.Audio) / 2)
		var boundary int64
		if i == 0 {
			maps.Copy(result.Metrics, v.Metrics)
			result.Audio = v.Audio
			// Do not commit an unfinished phrase when playback is interrupted.
			last, _ := utf8.DecodeLastRuneInString(strings.TrimRight(part, " \t\n\r’”」』）"))
			if len(parts) > 1 && strings.ContainsRune("。！？", last) {
				boundary = int64(len(v.Audio) / 2)
			}
		} else {
			result.Audio = append(result.Audio, v.Audio...)
			tail, _ := result.Metrics["tail_tts_ms"].(float64)
			ms, _ := v.Metrics["tts_ms"].(float64)
			result.Metrics["tail_tts_ms"] = tail + ms
		}
		if err := send(ctx, update{kind: "response.output_audio_transcript.delta", fields: fields{"delta": part, "audio_offset_ms": position / 24}, boundary: boundary}); err != nil {
			return err
		}
		if resume := time.Now().Add(-s.audioSchedule(offset / downlinkBytes)); resume.After(start) {
			start = resume
		}
		if i == len(parts)-1 {
			result.Metrics["samples"] = len(result.Audio) / 2
			s.streamFrom(ctx, r, result, offset, start)
			return nil
		}
		// Only the last packet of the entire reply may have a short frame.
		until := len(result.Audio) / downlinkBytes * downlinkBytes
		if !s.streamRange(ctx, r, result, offset, until, start) {
			return nil
		}
		offset = until
	}
	return nil
}
