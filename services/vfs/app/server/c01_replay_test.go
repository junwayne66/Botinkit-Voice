package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/model"
	"vfs.local/server/app/session"
)

type c01Fields = map[string]any

const c01Root = "../../../.."

type c01RecoveryCase struct {
	Name            string
	DetectedMS      int64 `json:"detected_ms"`
	ReachableMS     int64 `json:"reachable_ms"`
	AuthenticatedMS int64 `json:"authenticated_ms"`
	ReadyMS         int64 `json:"ready_ms"`
	Ticket          string
	SameSubject     bool `json:"same_subject"`
	HasSnapshot     bool `json:"has_snapshot"`
	BadResumeToken  bool `json:"bad_resume_token"`
	HungUp          bool `json:"hung_up"`
	Want            string
}

type c01Replay struct {
	GoldenControls string `json:"golden_controls"`
	Frames         map[string]string
	Server, Device map[string]c01Fields
	Recovery       []c01RecoveryCase
}

func c01Read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(c01Root, path))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func c01Cases(t *testing.T) c01Replay {
	t.Helper()
	var cases struct{ Replay c01Replay }
	if err := json.Unmarshal(c01Read(t, "contracts/v1/cases/C01.json"), &cases); err != nil {
		t.Fatal(err)
	}
	return cases.Replay
}

type c01Model struct {
	before, asr, replies atomic.Int32
	audio                []byte
	requests             chan model.Request
	late                 chan error
}

func (m *c01Model) BeforeCall(context.Context) error {
	m.before.Add(1)
	return nil
}

func (m *c01Model) RollingMS() int { return 0 }

func (m *c01Model) Transcribe(_ context.Context, req model.Request) (model.Transcript, error) {
	m.asr.Add(1)
	m.requests <- req
	return model.Transcript{Text: "合成输入"}, nil
}

func (*c01Model) Generate(context.Context, model.Request, model.Publish) (model.Result, error) {
	return model.Result{}, errors.New("unexpected legacy generation")
}

func (m *c01Model) Respond(ctx context.Context, _ model.Request, _ model.Transcript, publish model.Publish) (model.Result, error) {
	if m.replies.Add(1) == 2 {
		<-ctx.Done()
		m.late <- publish("response.output_audio_transcript.delta", c01Fields{"delta": "synthetic late"})
	}
	return model.Result{Answer: "合成输出", Audio: m.audio}, nil
}

type c01DevicePeer struct {
	*websocket.Conn
	t       *testing.T
	sid     any
	command int
}

func (p *c01DevicePeer) next(kind string) c01Fields {
	p.t.Helper()
	var e c01Fields
	if err := p.ReadJSON(&e); err != nil {
		p.t.Fatalf("read %s: %v", kind, err)
	}
	if e["type"] != kind {
		p.t.Fatalf("want %s, got %v", kind, e)
	}
	return e
}

func (p *c01DevicePeer) send(m c01Fields) {
	p.t.Helper()
	if err := p.WriteJSON(m); err != nil {
		p.t.Fatal(err)
	}
}

func (p *c01DevicePeer) cmd(kind string, sample c01Fields) c01Fields {
	p.t.Helper()
	p.command++
	m := c01Fields{"type": kind, "session_id": p.sid, "conversation_id": "gold", "event_id": fmt.Sprintf("c-%d", p.command)}
	maps.Copy(m, sample)
	p.send(m)
	return m
}

func (p *c01DevicePeer) ack(cmd c01Fields, want string) {
	p.t.Helper()
	m := p.next("control.ack")
	if m["ack_event_id"] != cmd["event_id"] || m["result"] != want || m["server_event_seq"] != nil {
		p.t.Fatalf("want %s for %v, got %v", want, cmd["event_id"], m)
	}
}

func (p *c01DevicePeer) frame(b []byte) {
	p.t.Helper()
	if err := p.WriteMessage(websocket.BinaryMessage, b); err != nil {
		p.t.Fatal(err)
	}
}

// The in-memory transport exercises the genuine HTTP upgrade, ticket and session handlers.
type c01HTTPUpgrade struct {
	*httptest.ResponseRecorder
	conn     net.Conn
	rw       *bufio.ReadWriter
	hijacked bool
}

func (w *c01HTTPUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.hijacked = true
	return w.conn, w.rw, nil
}

func c01Dial(t *testing.T, handler http.Handler, device, ticket string, want int) *c01DevicePeer {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	deadline := time.Now().Add(5 * time.Second)
	_ = client.SetDeadline(deadline)
	_ = server.SetDeadline(deadline)
	go func() {
		defer server.Close()
		rw := bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))
		req, err := http.ReadRequest(rw.Reader)
		if err != nil {
			return
		}
		// Inject the connection metadata consumed by the real admission handler.
		req.RemoteAddr = "127.0.0.1:1234"
		req.TLS = &tls.ConnectionState{}
		res := &c01HTTPUpgrade{ResponseRecorder: httptest.NewRecorder(), conn: server, rw: rw}
		handler.ServeHTTP(res, req)
		if !res.hijacked {
			_ = res.Result().Write(server)
		}
	}()
	dial := websocket.Dialer{Subprotocols: []string{protocol}, HandshakeTimeout: 3 * time.Second,
		NetDialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
	p, resp, err := dial.Dial("ws://c01-test.invalid/vfs", http.Header{"Device-Id": {device}, "Authorization": {"Bearer " + ticket}})
	if resp != nil {
		_ = resp.Body.Close()
	}
	if want != http.StatusSwitchingProtocols {
		if err == nil || resp == nil || resp.StatusCode != want {
			t.Fatalf("want admission HTTP %d, got %v (%v)", want, resp, err)
		}
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = p.SetReadDeadline(deadline)
	_ = p.SetWriteDeadline(deadline)
	return &c01DevicePeer{Conn: p, t: t}
}

func TestC01VFSMediaReplay(t *testing.T) {
	replay := c01Cases(t)
	up := c01Read(t, replay.Frames["uplink"])
	down, tail := c01Read(t, replay.Frames["downlink"]), c01Read(t, replay.Frames["tail"])
	m := &c01Model{audio: append(bytes.Clone(down[16:]), tail[16:]...), requests: make(chan model.Request, 4), late: make(chan error, 1)}
	events := make(chan session.Event, 16)
	dir := ticketFixtureDir(t)
	srv := NewWithObserver([]string{"127.0.0.1"}, dir, m, func(e session.Event) { events <- e })
	p := c01Dial(t, srv, "c01-device", issued(t, "c01-device", dir), http.StatusSwitchingProtocols)
	hello := p.next("session.created")
	p.sid = hello["session_id"]
	if hello["capabilities"].(map[string]any)["supports"].(map[string]any)["session_resume"] != false {
		t.Fatal("production advertised resume")
	}
	var controls []c01Fields
	if err := json.Unmarshal(c01Read(t, replay.GoldenControls), &controls); err != nil {
		t.Fatal(err)
	}
	start := c01Fields{"trigger": controls[0]["trigger"], "input_snapshots_v1": true}
	cmd := p.cmd("conversation.start", start)
	if started := p.next("conversation.started"); started["conversation_id"] != "gold" || started["input_snapshots_v1"] != true {
		t.Fatalf("snapshot input negotiation: %v", started)
	}
	p.ack(cmd, "ok")
	cmd = p.cmd("input_audio_mute.commit", nil)
	p.ack(cmd, "ok")
	p.send(cmd)
	p.ack(cmd, "ok")
	conflict := maps.Clone(cmd)
	conflict["type"] = "input_audio_unmute.commit"
	p.send(conflict)
	p.ack(conflict, "conflict")
	p.frame(up)
	p.ack(p.cmd("input_audio_buffer.commit", nil), "ok")
	// Heartbeat is a barrier for the prior controls and media.
	for _, sample := range controls {
		if sample["type"] == "session.heartbeat" {
			p.send(sample)
			if ack := p.next("session.heartbeat_ack"); ack["t"] != sample["t"] || ack["server_event_seq"] != nil {
				t.Fatalf("bad heartbeat echo: %v", ack)
			}
		}
	}
	if m.asr.Load() != 0 || m.replies.Load() != 0 || len(events) != 0 {
		t.Fatal("muted input produced work or evidence")
	}
	for i := 0; i < 64; i++ {
		p.ack(p.cmd("input_audio_buffer.clear", nil), "ok")
	}
	p.send(cmd)
	p.ack(cmd, "reconcile_required")
	p.ack(p.cmd("input_audio_unmute.commit", nil), "ok")

	// Preserve the frame format and derive voiced samples from the golden PCM.
	voice := func(epoch, seq uint16) []byte {
		b := bytes.Clone(up)
		binary.LittleEndian.PutUint16(b[4:], epoch)
		binary.LittleEndian.PutUint16(b[6:], seq)
		binary.LittleEndian.PutUint32(b[8:], uint32(seq)*320)
		if seq != 0 {
			b[2] = 0
		}
		for i := 16; i < len(b); i += 2 {
			s := int16(binary.LittleEndian.Uint16(b[i:]))
			binary.LittleEndian.PutUint16(b[i:], uint16(16*s))
		}
		return b
	}
	begin := func(epoch uint16) {
		p.ack(p.cmd("input_audio.started", c01Fields{"epoch": epoch, "first_ts": 0}), "ok")
	}
	begin(0)
	p.frame(voice(0, 0))
	p.frame(voice(0, 2))
	if e := p.next("error"); e["code"] != "input_gap" || e["fatal"] != false || e["input_epoch"] != float64(0) {
		t.Fatalf("gap looked like a final: %v", e)
	}
	p.ack(p.cmd("input_audio_buffer.commit", nil), "ok")
	begin(1)
	startReply := func(epoch uint16) c01Fields {
		p.frame(voice(epoch-1, 0))
		p.frame(voice(epoch, 0))
		p.ack(p.cmd("input_audio_buffer.commit", nil), "ok")
		p.next("conversation.item.input_audio_transcription.completed")
		p.next("turn.committed")
		reply := p.next("response.created")
		if req := <-m.requests; !bytes.Equal(req.PCM, voice(epoch, 0)[16:]) {
			t.Fatal("ASR received missing, muted or old-generation samples")
		}
		final := <-events
		if final.Kind != "FinalEvent" || final.InputEpoch != epoch {
			t.Fatalf("unexpected final: %+v", final)
		}
		return reply
	}
	bind := func(sample, reply c01Fields) c01Fields {
		b := maps.Clone(sample)
		for _, key := range []string{"response_id", "item_id", "epoch"} {
			b[key] = reply[key]
		}
		b["session_id"] = p.sid
		delete(b, "event_id")
		return b
	}
	reply := startReply(1)
	for _, want := range [][]byte{down, tail} {
		kind, b, err := p.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || len(b) != len(want) ||
			!bytes.Equal(b[:12], want[:12]) || !bytes.Equal(b[16:], want[16:]) {
			t.Fatalf("downlink vector mismatch: %d/%d bytes, %v", len(b), len(want), err)
		}
	}
	p.next("response.output_audio.done")
	p.next("metrics.turn")
	p.next("response.done")

	progress := bind(replay.Device["progress"], reply)
	p.send(progress)
	stale := maps.Clone(progress)
	stale["ack_seq"], stale["played_ms"] = float64(1), float64(0)
	p.send(stale)
	p.send(progress)
	altered := maps.Clone(progress)
	altered["played_ms"] = float64(19)
	p.send(altered)
	if e := p.next("error"); e["code"] != "ack_conflict" {
		t.Fatalf("same ACK with different cursor: %v", e)
	}
	early := bind(replay.Device["stopped"], reply)
	early["reason"] = "done"
	p.ack(p.cmd("playback.stopped", early), "ok")
	stop := p.cmd("playback.stopped", bind(replay.Device["drained"], reply))
	p.ack(stop, "ok")
	p.send(stop)
	p.ack(stop, "ok")
	p.send(progress)
	for _, want := range []struct {
		final  bool
		played int64
	}{{false, 20}, {true, 22}} {
		select {
		case e := <-events:
			if e.Kind != "PlaybackPrefix" || e.Final != want.final || e.PlayedMS != want.played || want.final && e.Alignment != "estimated" {
				t.Fatalf("unexpected playback evidence: %+v", e)
			}
		default:
			t.Fatal("missing playback evidence")
		}
	}
	if len(events) != 0 {
		t.Fatal("stale or duplicate progress rewrote playback evidence")
	}

	begin(2)
	reply = startReply(2)
	cancel := bind(replay.Device["cancel"], reply)
	wrong := maps.Clone(cancel)
	wrong["response_id"] = "r-stale"
	p.ack(p.cmd("response.cancel", wrong), "ok")
	wrong = maps.Clone(cancel)
	wrong["epoch"] = float64(1)
	p.ack(p.cmd("response.cancel", wrong), "ok")
	cmd = p.cmd("response.cancel", cancel)
	if e := p.next("output_audio_buffer.clear"); e["response_id"] != reply["response_id"] || e["epoch"] != reply["epoch"] {
		t.Fatalf("wrong cancellation binding: %v", e)
	}
	if e := p.next("response.done"); e["status"] != "cancelled" {
		t.Fatalf("wrong cancellation result: %v", e)
	}
	p.ack(cmd, "ok")
	p.send(cmd)
	p.ack(cmd, "ok")
	select {
	case err := <-m.late:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("late publish: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("generation was not cancelled")
	}
	// A frame gap followed by disconnect must not synthesize final speech or hangup.
	p.frame(voice(2, 2))
	p.next("error")
	_ = p.Close()
	select {
	case e := <-events:
		if e.Kind != "CallEnded" || e.EndConfirmed || e.Reason != "disconnect" {
			t.Fatalf("unexpected disconnect evidence: %+v", e)
		}
	case <-time.After(time.Second):
		t.Fatal("missing disconnect observation")
	}
	if m.before.Load() != 1 || m.asr.Load() != 2 || m.replies.Load() != 2 || len(events) != 0 {
		t.Fatalf("calls before/ASR/reply/events = %d/%d/%d/%d", m.before.Load(), m.asr.Load(), m.replies.Load(), len(events))
	}
}

func TestC01VFSRecoveryAdmissionAndFixture(t *testing.T) {
	replay := c01Cases(t)
	dir := ticketFixtureDir(t)
	m := &c01Model{}
	handler := New([]string{"127.0.0.1"}, dir, m)
	const caller = "c01-caller"

	original := c01Dial(t, handler, caller, issued(t, caller, dir), http.StatusSwitchingProtocols)
	hello := original.next("session.created")
	_ = original.Close()

	// A fresh consumed ticket creates a distinct session on the real endpoint.
	fresh := c01Dial(t, handler, caller, issued(t, caller, dir), http.StatusSwitchingProtocols)
	newHello := fresh.next("session.created")
	if newHello["session_id"] == hello["session_id"] || newHello["resumed"] != false ||
		newHello["capabilities"].(map[string]any)["supports"].(map[string]any)["session_resume"] != false {
		t.Fatalf("admission appeared to restore the old session: %v", newHello)
	}
	request := maps.Clone(replay.Device["resume"])
	request["session_id"] = hello["session_id"]
	fresh.send(request)
	if e := fresh.next("error"); e["code"] != "wrong_session" || e["fatal"] != true {
		t.Fatalf("old session attached to a new ticket: %v", e)
	}
	probe := c01Dial(t, handler, caller, issued(t, caller, dir), http.StatusSwitchingProtocols)
	request["session_id"] = probe.next("session.created")["session_id"]
	request["event_id"] = "c-1"
	probe.send(request)
	if e := probe.next("error"); e["code"] != "start_required" || e["fatal"] != true {
		t.Fatalf("unexpected resume reply from production: %v", e)
	}

	for _, sample := range replay.Recovery {
		t.Run(sample.Name, func(t *testing.T) {
			ticket := issued(t, caller, dir)
			device := caller
			status := http.StatusSwitchingProtocols
			switch sample.Ticket {
			case "expired":
				status = http.StatusUnauthorized
				stamp := time.Now().Add(-ticketTTL - time.Second)
				if err := os.Chtimes(ticketPath(caller, ticket, dir), stamp, stamp); err != nil {
					t.Fatal(err)
				}
			case "used":
				status = http.StatusUnauthorized
				first := c01Dial(t, handler, caller, ticket, http.StatusSwitchingProtocols)
				first.next("session.created")
				_ = first.Close()
			case "fresh":
				if !sample.SameSubject {
					device = "c01-other"
					c01Dial(t, handler, device, ticket, http.StatusUnauthorized)
					ticket = issued(t, device, dir)
				}
			default:
				t.Fatalf("unknown fixture ticket type %q", sample.Ticket)
			}
			admitted := c01Dial(t, handler, device, ticket, status)
			authenticated := admitted != nil
			if authenticated {
				admitted.next("session.created")
				_ = admitted.Close()
			}

			request := maps.Clone(replay.Device["resume"])
			request["outage_ms"] = sample.ReachableMS - sample.DetectedMS
			if sample.BadResumeToken {
				request["resume_token"] = "synthetic-mismatch"
			}
			result, events := c01SimulateRecovery(replay.Server, request, sample, authenticated, device == caller)
			if result != sample.Want {
				t.Fatalf("recovery decision = %s, want %s", result, sample.Want)
			}
			if result != "ready" && result != "ready_late" {
				if len(events) != 0 {
					t.Fatalf("rejected recovery sent resumable state: %v", events)
				}
				return
			}
			if len(events) != 3 || events[0]["resumed"] != true ||
				events[0]["session_id"] != request["session_id"] || events[0]["resume_token"] != request["resume_token"] ||
				events[1]["type"] != "session.snapshot" || events[2]["type"] != "session.ready" ||
				events[1]["conversation_id"] != request["conversation_id"] || events[2]["conversation_id"] != request["conversation_id"] ||
				events[1]["server_event_seq"] != nil || events[2]["server_event_seq"] != nil ||
				events[1]["base_server_event_seq"] != events[2]["base_server_event_seq"] || events[1]["base_server_event_seq"].(float64) != 815 ||
				events[1]["policy"] != "listen_only" || events[1]["muted"] != true || events[2]["muted"] != true {
				t.Fatalf("unexpected recovery barrier: %v", events)
			}
			terminated := events[1]["terminated_responses"].([]any)
			if len(terminated) != 1 || terminated[0].(map[string]any)["played_ms"] != float64(20) {
				t.Fatalf("missing sealed playback boundary: %v", terminated)
			}
		})
	}
	if m.before.Load()+m.asr.Load()+m.replies.Load() != 0 {
		t.Fatal("admission or recovery replay invoked a model")
	}
}

// This fixture drives the proposed recovery handshake from a synthetic monotonic
// clock after real ticket admission. The production handler advertises no resume.
func c01SimulateRecovery(events map[string]c01Fields, request c01Fields, clock c01RecoveryCase, authenticated, sameSubject bool) (string, []c01Fields) {
	switch {
	case !authenticated || clock.AuthenticatedMS < clock.ReachableMS:
		return "unauthorized", nil
	case !sameSubject:
		return "wrong_subject", nil
	case request["resume_token"] != events["resumed"]["resume_token"]:
		return "invalid_resume_token", nil
	case clock.HungUp:
		return "ended", nil
	case request["outage_ms"].(int64) > 30_000:
		return "resume_expired", nil
	case !clock.HasSnapshot || clock.ReadyMS < clock.AuthenticatedMS:
		return "resume_unavailable", nil
	}
	out := []c01Fields{events["resumed"], events["snapshot"], events["ready"]}
	if clock.ReadyMS-clock.ReachableMS > 5_000 {
		return "ready_late", out
	}
	return "ready", out
}
