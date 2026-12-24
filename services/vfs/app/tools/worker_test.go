//go:build cgo

package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/model"
	"vfs.local/server/app/server"
	"vfs.local/server/app/session"
	"vfs.local/server/app/store"
)

// Hold the tool's actual Fetch after the source read, not a pre-dispatch queue.
type heldFile struct {
	Files
	started, release chan struct{}
	reads            atomic.Int32
}

func (f *heldFile) Fetch(ctx context.Context, ref, quarter string) (Document, error) {
	doc, err := f.Files.Fetch(ctx, ref, quarter)
	if err != nil {
		return Document{}, err
	}
	if f.reads.Add(1) == 1 {
		close(f.started)
	}
	select {
	case <-ctx.Done():
		return Document{}, ctx.Err()
	case <-f.release:
		return doc, nil
	}
}

// Only inference is replaced. The WSS session still validates PCM, commits
// independent turns and processes device playback and hangup controls.
type twoTurnVoice struct{}

func (twoTurnVoice) BeforeCall(context.Context) error { return nil }
func (twoTurnVoice) Generate(_ context.Context, in model.Request, emit model.Publish) (model.Result, error) {
	question, answer := "整理一季度报告", "请确认"
	if len(in.History) == 2 {
		question, answer = "七加八是多少", "十五"
	}
	if err := emit("conversation.item.input_audio_transcription.completed", map[string]any{"text": question}); err != nil {
		return model.Result{}, err
	}
	if err := emit("response.output_audio_transcript.delta", map[string]any{"delta": answer}); err != nil {
		return model.Result{}, err
	}
	return model.Result{Text: question, Answer: answer, Audio: bytes.Repeat([]byte{0, 12}, 480)}, nil
}

func TestWorkerAcrossVoiceTurnAndHangup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "ledger.db"), true)
	must(err)
	defer db.Close()
	ledger, err := actions.New(db)
	must(err)
	fixture := newMCPFixture()
	fixture.ref = "alpha@1"
	fixture.document = strings.Replace(fixture.document, "alpha", fixture.ref, 1)
	const doc = `{"ref":"beta@1","quarter":"2026-Q1","title":"验证数据","text":"合成资料乙"}`
	must(os.WriteFile(filepath.Join(dir, "beta.json"), []byte(doc), 0600))
	file := &heldFile{Files: Files{FS: os.DirFS(dir), Paths: map[string]string{"beta@1": "beta.json"}}, started: make(chan struct{}), release: make(chan struct{})}
	cat, err := NewCatalog(map[string]Binding{
		"alpha@1": {ToolSpec{"lookup", "1", "mcp", 4000}, fixture.client(t)},
		"beta@1":  {ToolSpec{"file", "1", "custom", 5000}, file},
	})
	must(err)
	reports, err := NewReports(cat, dir, "reports", time.Hour)
	must(err)

	events := make(chan session.Event, 16)
	tickets := filepath.Join(dir, "admit")
	vfs := httptest.NewTLSServer(server.NewWithObserver([]string{"127.0.0.1"}, tickets, twoTurnVoice{}, func(e session.Event) { events <- e }))
	defer vfs.Close()
	token, err := server.Issue("voice-fixture", tickets)
	must(err)
	dial := websocket.Dialer{TLSClientConfig: vfs.Client().Transport.(*http.Transport).TLSClientConfig, Subprotocols: []string{"vfs.v1"}}
	ws, _, err := dial.DialContext(ctx, "wss"+strings.TrimPrefix(vfs.URL, "https")+"/vfs", http.Header{"Device-Id": {"voice-fixture"}, "Authorization": {"Bearer " + token}})
	must(err)
	defer ws.Close()
	deadline, _ := ctx.Deadline()
	must(ws.SetReadDeadline(deadline))
	must(ws.SetWriteDeadline(deadline))
	type fields = map[string]any
	next := func(kind string) fields {
		t.Helper()
		var v fields
		must(ws.ReadJSON(&v))
		if v["type"] != kind {
			t.Fatalf("expected %s, got %v", kind, v["type"])
		}
		return v
	}
	sid := next("session.created")["session_id"].(string)
	call := sid + "/test"
	cmd := 0
	send := func(kind string, m fields) {
		t.Helper()
		cmd++
		m["type"], m["session_id"], m["conversation_id"], m["event_id"] = kind, sid, "test", fmt.Sprintf("c-%d", cmd)
		must(ws.WriteJSON(m))
	}
	observe := func(kind string) session.Event {
		t.Helper()
		select {
		case e := <-events:
			if e.Kind != kind || !e.Final || e.OriginalCallKey != call {
				t.Fatalf("wrong observer event %s", e.Kind)
			}
			return e
		case <-ctx.Done():
			t.Fatal("observer timeout", kind)
		}
		return session.Event{}
	}
	turn := func(epoch byte, want string) session.Event {
		t.Helper()
		send("input_audio.started", fields{"epoch": epoch, "first_ts": 0})
		next("control.ack")
		frame := make([]byte, 656)
		frame[0], frame[2], frame[4] = 0x11, 1, epoch
		for i := 17; i < len(frame); i += 2 {
			frame[i] = 11
		}
		must(ws.WriteMessage(websocket.BinaryMessage, frame))
		send("input_audio_buffer.commit", fields{})
		id := next("turn.committed")["turn_id"]
		response := next("response.created")
		next("control.ack")
		next("conversation.item.input_audio_transcription.completed")
		next("response.output_audio_transcript.delta")
		kind, b, err := ws.ReadMessage()
		must(err)
		if kind != websocket.BinaryMessage || len(b) != 976 || b[17] != 12 {
			t.Fatal("missing downlink")
		}
		next("response.output_audio.done")
		next("metrics.turn")
		if next("response.done")["status"] != "completed" {
			t.Fatal("unfinished turn")
		}
		send("playback.stopped", fields{"epoch": response["epoch"], "response_id": response["response_id"], "item_id": response["item_id"], "ack_seq": 1, "played_ms": 20, "position_ms": 20, "reason": "done", "alignment": "sentence", "method": "fixture"})
		next("control.ack")
		final, played := observe("FinalEvent"), observe("PlaybackPrefix")
		if final.TurnID != id || played.TurnID != id || played.Text != want || played.PlayedMS != 20 {
			t.Fatal("mismatched final or playback evidence")
		}
		return final
	}
	send("conversation.start", fields{"trigger": "call"})
	next("conversation.started")
	next("control.ack")
	registry := access.NewRegistry()
	grant := access.Scope{Subject: "alice", Workspace: "demo", Purpose: "report", Device: "inbox", Private: true, Verified: true, Version: 1, ExpiresAt: time.Now().Add(time.Hour),
		Actions: []string{"task.propose", "task.approve", "task.execute", "task.read", "notify.send"}, Sources: []string{"alpha@1", "beta@1"}, Destinations: []string{"reports", "inbox"}}
	must(registry.Bind(call, grant))
	first := turn(1, "请确认")
	if first.Text != "整理一季度报告" {
		t.Fatal("first turn")
	}
	s, err := registry.Resolve(call, "task.propose")
	must(err)
	contract, err := cat.Contract(s.Sources)
	must(err)
	p, err := ledger.Propose(ctx, s, actions.Draft{CallID: first.OriginalCallKey, IntentID: "one", TurnID: first.TurnID, Revision: int64(first.Revision), ToolRef: "report@1", Contract: contract, Args: map[string]string{"quarter": "2026-Q1"}, Sources: s.Sources, Destination: "reports", Target: "inbox"})
	must(err)
	job, err := ledger.Submit(ctx, s, actions.Approval{ProposalID: p.ProposalID, IntentRevision: p.IntentRevision, Revision: p.Revision, Contract: contract, ArgsDigest: p.ArgsDigest, ScopeVersion: s.Version, Device: s.Device, ExpiresAt: s.ExpiresAt.UnixMilli(), ContinueAfterCall: true})
	must(err)
	var invokes, lookups, sends atomic.Int32
	handlers := actions.Handlers{
		Resolve: registry.Resolve,
		Invoke: func(ctx context.Context, s access.Scope, q actions.Task) (actions.Receipt, error) {
			invokes.Add(1)
			if _, err := reports.Invoke(ctx, s, q); err != nil {
				t.Errorf("invoke: %v", err)
				return actions.Receipt{}, err
			}
			// Lose the response after the durable file is verified.
			return actions.Receipt{}, context.DeadlineExceeded
		},
		Lookup: func(ctx context.Context, s access.Scope, q actions.Task) (actions.Receipt, error) {
			lookups.Add(1)
			if q.OperationID != job.OperationID || q.IdempotencyKey != job.IdempotencyKey {
				t.Error("reconciliation key changed")
			}
			return reports.Lookup(ctx, s, q)
		},
		Send: func(_ context.Context, s access.Scope, target string, e actions.Envelope) (actions.Proof, error) {
			sends.Add(1)
			if target != "inbox" || s.Device != target || e.Message != "有一条新消息" {
				t.Error("unexpected notification")
			}
			return actions.Proof{NotificationID: e.NotificationID, TaskVersion: e.TaskVersion, Target: target, Status: "displayed", ProofRef: "fixture-display", ObservedAt: time.Now().UnixMilli()}, nil
		},
	}
	service, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- ledger.Run(service, handlers) }()
	defer func() {
		stop()
		if e := <-done; !errors.Is(e, context.Canceled) {
			t.Errorf("worker exited: %v", e)
		}
	}()
	select {
	case <-file.started:
	case <-ctx.Done():
		t.Fatal("read never started")
	}
	second := turn(2, "十五")
	if first.TurnID == second.TurnID || second.Text != "七加八是多少" {
		t.Fatal("missing independent voice turn")
	}
	send("conversation.end", fields{"reason": "hangup"})
	next("conversation.ended")
	next("control.ack")
	end := observe("CallEnded")
	if !end.EndConfirmed || end.Reason != "hangup" {
		t.Fatal("unconfirmed call end")
	}
	must(ledger.EndCall(ctx, end.OriginalCallKey))
	before, err := ledger.Get(ctx, s, job.TaskID)
	must(err)
	if before.State != "dispatched" || before.DispatchCount != 1 || sends.Load() != 0 {
		t.Fatal("tool did not span call end")
	}
	close(file.release)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		notice, err := ledger.Delivery(ctx, s, job.TaskID)
		if err == nil && notice.State == "displayed" && notice.Attempts == 1 {
			break
		}
		if err != nil && !errors.Is(err, actions.ErrPending) {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("missing notification")
		case <-ticker.C:
		}
	}
	grant.Device = "another-private"
	grant.Version++
	must(registry.Bind("next-call", grant))
	later, err := registry.Resolve("next-call", "task.read")
	must(err)
	reopened, err := reports.Reopen(ctx, ledger, later, job.TaskID)
	must(err)
	result, err := ledger.Get(ctx, later, job.TaskID)
	must(err)
	if result.State != "succeeded" || result.DispatchCount != 1 || reopened.OperationID != job.OperationID || len(reopened.Sources) != 2 || reopened.Sources[1].Text != "合成资料乙" {
		t.Fatal("report recovery mismatch")
	}
	files, err := filepath.Glob(filepath.Join(dir, "report-*.json"))
	must(err)
	if invokes.Load() != 1 || lookups.Load() != 1 || file.reads.Load() != 1 || fixture.calls.Load() != 1 || sends.Load() != 1 || len(files) != 1 {
		t.Fatal("duplicate work or delivery")
	}
	t.Log("held source read -> second WSS turn + synthetic 20 ms playback ACK -> confirmed CallEnded -> file published -> ACK lost -> 1 lookup, 1 report, 1 fixture display -> authorized reopen")
}
