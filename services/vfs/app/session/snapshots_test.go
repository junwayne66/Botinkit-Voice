package session

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/model"
)

type splitFixture struct {
	fake
	asr     func(context.Context, model.Request) (model.Transcript, error)
	replies chan model.Request
	rolling int
}

func (p splitFixture) Transcribe(ctx context.Context, req model.Request) (model.Transcript, error) {
	return p.asr(ctx, req)
}

func (p splitFixture) RollingMS() int { return p.rolling }

func (p splitFixture) Respond(ctx context.Context, req model.Request, input model.Transcript, pub model.Publish) (model.Result, error) {
	p.replies <- req
	if err := pub("response.output_audio_transcript.delta", fields{"delta": "收到。"}); err != nil {
		return model.Result{}, err
	}
	return model.Result{Text: input.Text, Answer: "收到。", Audio: make([]byte, 960)}, nil
}

func scripted(lines ...string) splitFixture {
	var index atomic.Int32
	return splitFixture{replies: make(chan model.Request, 8), asr: func(ctx context.Context, req model.Request) (model.Transcript, error) {
		i := int(index.Add(1)) - 1
		if i >= len(lines) || lines[i] == "" {
			return model.Transcript{}, errors.New("private failure")
		}
		return model.Transcript{Text: lines[i]}, nil
	}}
}

func (h *harness) snapshots(mode string) {
	h.Helper()
	caps := h.hello["capabilities"].(fields)
	if caps["supports"].(fields)["input_snapshots_v1"] != true || caps["input_audio"].(fields)["transcription"] != mode {
		h.Fatal(caps)
	}
	h.command("conversation.start", fields{"trigger": "call", "input_snapshots_v1": true})
	h.next("conversation.started")
	h.ack()
}

func (h *harness) samples(epoch uint16, from, frames int) {
	h.Helper()
	for i := from; i < from+frames; i++ {
		h.send(websocket.BinaryMessage, uplink(epoch, uint16(i), uint32(320*i), 900))
	}
}

func (h *harness) submit(epoch uint16) {
	h.Helper()
	h.begin(epoch)
	h.samples(epoch, 0, 12)
	h.command("input_audio_buffer.commit", nil)
	h.ack()
}

func (h *harness) final(epoch uint16, text string, revision int) fields {
	h.Helper()
	final := h.next("conversation.item.input_audio_transcription.completed")
	if final["epoch"] != nil || final["response_id"] != nil || final["input_epoch"] != float64(epoch) || final["revision"] != float64(revision) || final["text"] != text || final["segment_id"] == nil {
		h.Fatal(final)
	}
	commit := h.next("turn.committed")
	for _, k := range []string{"turn_id", "revision", "input_epoch", "segment_id"} {
		if commit[k] != final[k] {
			h.Fatal(k, commit, final)
		}
	}
	return final
}

func (h *harness) output() fields {
	h.Helper()
	reply := h.next("response.created")
	h.next("response.output_audio_transcript.delta")
	h.audio(reply, 0, 960)
	h.next("response.output_audio.done")
	h.next("metrics.turn")
	h.doneStatus("completed")
	return reply
}

func (h *harness) stopPlayback(r fields, reason string, ack, position, played int) {
	h.Helper()
	h.command("playback.stopped", fields{"epoch": r["epoch"], "response_id": r["response_id"], "item_id": r["item_id"],
		"reason": reason, "ack_seq": ack, "position_ms": position, "played_ms": played, "alignment": "sentence"})
	h.ack()
}

func TestNegotiatedFinalOnlyAndRecovery(t *testing.T) {
	p := scripted("", "小刺猬", "刚才说了什么")
	h := openCall(t, p, "")
	h.snapshots("final_only")
	h.submit(42)
	if m := h.next("error"); m["fatal"] != false || m["response_id"] != nil {
		t.Fatal(m)
	}
	h.submit(43)
	final := h.final(43, "小刺猬", 1)
	r := h.output()
	if r["epoch"] != float64(1) || r["turn_id"] != final["turn_id"] || len((<-p.replies).History) != 0 {
		t.Fatal(r)
	}
	h.stopPlayback(r, "done", 0, 20, 20)
	h.submit(44)
	h.final(44, "刚才说了什么", 1)
	r = h.output()
	if req := <-p.replies; len(req.History) != 2 || req.History[1].Content != "收到。" {
		t.Fatal(req.History)
	}
	h.stopPlayback(r, "done", 1, 20, 20)
	h.end()
}

func TestSnapshotsWithdrawAndSeal(t *testing.T) {
	p := scripted("这个项目叫小刺位", "这个项目叫小刺猬", "这个项目叫小刺猬")
	p.rolling = 800
	h := openCall(t, p, "")
	h.snapshots("rolling")
	h.begin(31)
	h.samples(31, 0, 40)
	d := h.next("conversation.item.input_audio_transcription.delta")
	if d["stable_chars"] != float64(0) || d["revision"] != float64(1) || d["text"] != "这个项目叫小刺位" || d["input_epoch"] != float64(31) {
		t.Fatal(d)
	}
	h.samples(31, 40, 40)
	d2 := h.next("conversation.item.input_audio_transcription.delta")
	if d2["stable_chars"] != float64(4) || d2["turn_id"] != d["turn_id"] || d2["revision"] != float64(2) || d2["text"] != "这个项目叫小刺猬" {
		t.Fatal(d2)
	}
	h.command("input_audio_buffer.commit", nil)
	h.ack()
	if final := h.final(31, "这个项目叫小刺猬", 3); final["turn_id"] != d["turn_id"] || final["segment_id"] != d["segment_id"] {
		t.Fatal(final)
	}
	r := h.output()
	h.stopPlayback(r, "done", 1, 20, 20)
	if len(p.replies) != 1 {
		t.Fatal("draft triggered reply")
	}
	h.end()
}

func TestGapCancelsPendingASR(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	p := scripted()
	p.asr = func(ctx context.Context, req model.Request) (model.Transcript, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return model.Transcript{Text: "迟到不能提交"}, nil
	}
	h := openCall(t, p, "")
	h.snapshots("final_only")
	h.submit(18)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("ASR never started")
	}
	h.command("input_audio.gap", fields{"epoch": 18})
	h.ack()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("ASR not cancelled")
	}
	h.end()
}

func TestListenOnlyNoBackfill(t *testing.T) {
	p := scripted("先听我讲完。", "给我写报告", "可以说了", "现在说什么")
	h := openCall(t, p, "")
	h.snapshots("final_only")
	for i, tc := range []struct{ text, policy string }{
		{"先听我讲完。", "listen_only"}, {"给我写报告", ""}, {"可以说了", "normal"},
	} {
		h.submit(uint16(i))
		f := h.final(uint16(i), tc.text, 1)
		if tc.policy != "" {
			if m := h.next("conversation.response_policy"); m["policy"] != tc.policy || m["turn_id"] != f["turn_id"] {
				h.Fatal(m)
			}
		}
		if e := <-h.evidence; e.Kind != "FinalEvent" || e.Text != tc.text || i < 2 && e.Policy != "listen_only" {
			t.Fatal(e)
		}
	}
	h.submit(3)
	h.final(3, "现在说什么", 1)
	r := h.output()
	if r["epoch"] != float64(1) || len(p.replies) != 1 {
		t.Fatal("listen-only generated work or was backfilled")
	}
	if req := <-p.replies; len(req.History) != 1 || req.History[0] != (model.Message{Role: "user", Content: "给我写报告"}) {
		t.Fatal("lost listen-only context", req.History)
	}
	h.stopPlayback(r, "done", 1, 20, 20)
	h.end()
}

func (h *harness) decision(r fields, want string) {
	h.Helper()
	m := h.next("barge_in.decision")
	if m["action"] != want || m["response_id"] != r["response_id"] || m["epoch"] != r["epoch"] {
		h.Fatal(m, want)
	}
}

func TestBargeRequiresEvidence(t *testing.T) {
	p := scripted("测试", "嗯。", "[咳嗽声]", "收到。", "旁人说话", "楼下有人", "不，改成大火")
	h := openCall(t, p, "")
	h.snapshots("final_only")
	h.submit(1)
	h.final(1, "测试", 1)
	old := h.output()
	for i := 2; i <= 7; i++ {
		ep := uint16(i)
		h.begin(ep)
		h.samples(ep, 0, 12)
		h.decision(old, "duck")
		h.command("input_audio_buffer.commit", nil)
		h.ack()
		if i < 7 {
			h.decision(old, "resume")
		}
	}
	h.final(7, "不，改成大火", 1)
	h.decision(old, "stop")
	h.next("output_audio_buffer.clear")
	r := h.output()
	if len(p.replies) != 2 {
		t.Fatal("unconfirmed barge generated a reply")
	}
	<-p.replies
	if req := <-p.replies; len(req.History) != 1 || req.History[0] != (model.Message{Role: "user", Content: "测试"}) {
		t.Fatal("interrupted turn must retain only the user transcript", req.History)
	}
	h.stopPlayback(old, "interrupt", 1, 9, 9)
	h.stopPlayback(r, "done", 1, 20, 20)
	h.end()
	if len(h.evidence) != 5 {
		t.Fatal(len(h.evidence))
	}
	first, second, stopped, played, end := <-h.evidence, <-h.evidence, <-h.evidence, <-h.evidence, <-h.evidence
	if first.Text != "测试" || second.Text != "不，改成大火" || !stopped.Final || stopped.Text != "" || stopped.PositionMS != 9 || stopped.ResponseID != old["response_id"] || played.Text != "收到。" || !end.EndConfirmed {
		t.Fatal("wrong observer sequence")
	}
}

func TestDisconnectDoesNotCommit(t *testing.T) {
	p := scripted("没说完")
	h := openCall(t, p, "")
	h.snapshots("final_only")
	h.begin(0)
	h.samples(0, 0, 12)
	close(h.in)
	h.wait()
	if len(h.evidence) != 1 || len(p.replies) != 0 {
		t.Fatal("half speech committed")
	}
	if e := <-h.evidence; e.Kind != "CallEnded" || e.EndConfirmed || e.Reason != "disconnect" {
		t.Fatal(e)
	}
}

func TestUnstableASRAndOversize(t *testing.T) {
	p := scripted("开发代号叫小刺位", "开发代号叫小刺位", strings.Repeat("好", 1500), "你好")
	p.rolling = 800
	h := openCall(t, p, "")
	h.snapshots("rolling")
	h.begin(0)
	h.samples(0, 0, 40)
	m := h.next(inputDelta)
	h.command("input_audio_mute.commit", nil)
	if gone := h.next(inputDelta); gone["text"] != "" || gone["turn_id"] != m["turn_id"] || gone["revision"] != float64(2) {
		t.Fatal(gone)
	}
	h.ack()
	h.command("input_audio_unmute.commit", nil)
	h.ack()
	h.begin(1)
	h.samples(1, 0, 40)
	h.next(inputDelta)
	h.command("input_audio_buffer.commit", nil)
	h.ack()
	h.next(inputDelta)
	if err := h.next("error"); err["failure"] != "control_too_large" || err["fatal"] != false {
		t.Fatal(err)
	}
	h.submit(2)
	h.final(2, "你好", 1)
	r := h.output()
	h.stopPlayback(r, "done", 1, 20, 20)
	h.end()
	if len(p.replies) != 1 || len(h.evidence) != 3 {
		t.Fatal("draft or oversize committed")
	}
}

func TestCursorRollbackAndEstimatedOutput(t *testing.T) {
	p := scripted("我的上句", "下一句")
	h := openCall(t, p, "")
	h.snapshots("final_only")
	h.submit(0)
	h.final(0, "我的上句", 1)
	r := h.output()
	progress := func(kind string, ack, pos, played int) {
		h.command(kind, fields{"ack_seq": ack, "position_ms": pos, "played_ms": played, "alignment": "estimated", "method": "dma_lower_bound", "reason": "done",
			"epoch": r["epoch"], "response_id": r["response_id"], "item_id": r["item_id"]})
	}
	progress("playback.ack", 1, 14, 14)
	progress("playback.ack", 2, 9, 14)
	progress("playback.ack", 3, 10, 10)
	progress("playback.ack", 4, 40, 40)
	progress("playback.stopped", 5, 20, 20)
	h.ack()
	if len(h.evidence) != 4 {
		t.Fatal("stale or invalid progress accepted", len(h.evidence))
	}
	<-h.evidence
	<-h.evidence
	e := <-h.evidence
	if e.PositionMS != 9 || e.PlayedMS != 14 || e.Final {
		t.Fatal(e)
	}
	if e := <-h.evidence; e.Text != "" || !e.Final || e.Alignment != "estimated" || e.Method != "dma_lower_bound" {
		t.Fatal(e)
	}
	h.submit(1)
	h.final(1, "下一句", 1)
	r = h.output()
	<-p.replies
	if req := <-p.replies; len(req.History) != 1 || req.History[0] != (model.Message{Role: "user", Content: "我的上句"}) {
		t.Fatal("estimated playback must preserve only the user transcript", req.History)
	}
	h.stopPlayback(r, "done", 1, 20, 20)
	h.end()
}

func TestStablePrefixConservativeForComplexText(t *testing.T) {
	if stablePrefix("项目代号甲乙1", "项目代号甲乙2") != 3 || stablePrefix("e\u0301项目代号甲乙1", "e\u0301项目代号甲乙2") != 0 || stablePrefix("👩‍🚀项目代号甲乙1", "👩‍🚀项目代号甲乙2") != 0 {
		t.Fatal("incorrect stable count")
	}
}

func TestQueuedSpeechSurvivesEmptyOrFailedASR(t *testing.T) {
	for _, name := range []string{"empty", "failed", "rotate"} {
		t.Run(name, func(t *testing.T) {
			p := scripted()
			release := make(chan struct{})
			started := make(chan struct{})
			var calls atomic.Int32
			p.asr = func(ctx context.Context, req model.Request) (model.Transcript, error) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-ctx.Done():
						return model.Transcript{}, ctx.Err()
					case <-release:
					}
					if name == "failed" {
						return model.Transcript{}, errors.New("first segment failed")
					}
					return model.Transcript{}, nil
				}
				if len(req.PCM) != 640*10 {
					return model.Transcript{}, errors.New("unexpected audio")
				}
				return model.Transcript{Text: "下一句"}, nil
			}
			h := openCall(t, p, "")
			h.snapshots("final_only")
			h.submit(3)
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("first segment not dispatched")
			}
			h.samples(3, 12, 10)
			h.command("input_audio_buffer.commit", nil)
			h.ack()
			if name == "rotate" {
				h.begin(4)
				close(release)
				h.end()
				if calls.Load() != 1 || len(p.replies) != 0 {
					t.Fatal("retired input was replayed")
				}
				return
			}
			close(release)
			var old any
			if name == "failed" {
				e := h.next("error")
				if e["fatal"] != false {
					t.Fatal(e)
				}
				old = e["turn_id"]
			}
			f := h.final(3, "下一句", 1)
			if f["turn_id"] == old || calls.Load() != 2 {
				t.Fatal("lost queued segment or reused failed turn")
			}
			r := h.output()
			h.stopPlayback(r, "done", 1, 20, 20)
			h.end()
		})
	}
}

func TestMarkedCorrectionDuringReply(t *testing.T) {
	p := scripted("测试", "不大火", "不，", "不，大火", "中火，不，大火")
	h := openCall(t, p, "")
	h.snapshots("final_only")
	h.submit(0)
	h.final(0, "测试", 1)
	reply := h.output()
	for i, spoken := range []string{"", "", "不，大火", "中火，不，大火"} {
		ep := uint16(i + 1)
		h.begin(ep)
		h.samples(ep, 0, 12)
		h.decision(reply, "duck")
		h.command("input_audio_buffer.commit", nil)
		h.ack()
		if spoken == "" {
			h.decision(reply, "resume")
			continue
		}
		h.final(ep, spoken, 1)
		h.decision(reply, "stop")
		h.next("output_audio_buffer.clear")
		reply = h.output()
	}
	h.stopPlayback(reply, "done", 1, 20, 20)
	h.end()
}

func TestGapIdentifiesOnlyFailedInput(t *testing.T) {
	p := scripted("重开")
	h := openCall(t, p, "")
	h.snapshots("final_only")
	h.begin(3)
	h.samples(3, 0, 1)
	h.samples(3, 2, 1)
	m := h.next("error")
	if m["code"] != "input_gap" || m["input_epoch"] != float64(3) || m["fatal"] != false {
		t.Fatal(m)
	}
	h.begin(4)
	h.samples(3, 1, 1)
	h.samples(4, 0, 12)
	h.command("input_audio_buffer.commit", nil)
	h.ack()
	h.final(4, "重开", 1)
	r := h.output()
	h.stopPlayback(r, "done", 1, 20, 20)
	h.end()
}
