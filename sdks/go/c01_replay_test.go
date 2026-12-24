package vfs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type c01SDKReplay struct {
	Valid   []fields
	Invalid []json.RawMessage
	Replay  struct {
		Server map[string]fields
		Frames map[string]string
	}
}

func c01SDKCases(t *testing.T) c01SDKReplay {
	t.Helper()
	var cases c01SDKReplay
	b, err := os.ReadFile("../../contracts/v1/cases/C01.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

type c01SDKOutput struct {
	events chan []byte
	pipe   *os.File
}

func (o c01SDKOutput) WritePCM(pcm []byte) error {
	if o.pipe != nil {
		if _, err := o.pipe.Write(pcm); err != nil {
			return err
		}
	}
	o.events <- bytes.Clone(pcm)
	return nil
}

func (o c01SDKOutput) Stop() { o.events <- nil }

type c01VFSPeer struct {
	*websocket.Conn
	t        *testing.T
	commands chan Command
	mic      *io.PipeWriter
	output   chan []byte
	result   chan error
	state    chan func(*call)
	cancel   context.CancelFunc
}

type c01SDKUpgrade struct {
	*httptest.ResponseRecorder
	conn net.Conn
	rw   *bufio.ReadWriter
}

func (w c01SDKUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, w.rw, nil
}

func c01SDKSocket(t *testing.T, limit time.Duration) (*c01VFSPeer, context.Context, *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	t.Cleanup(cancel)
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	deadline, _ := ctx.Deadline()
	_ = client.SetDeadline(deadline)
	_ = server.SetDeadline(deadline)
	type upgraded struct {
		conn *websocket.Conn
		err  error
	}
	sockets := make(chan upgraded, 1)
	go func() {
		rw := bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))
		req, err := http.ReadRequest(rw.Reader)
		if err != nil {
			sockets <- upgraded{err: err}
			return
		}
		u := websocket.Upgrader{Subprotocols: []string{"vfs.v1"}}
		conn, err := u.Upgrade(c01SDKUpgrade{httptest.NewRecorder(), server, rw}, req, nil)
		sockets <- upgraded{conn, err}
	}()
	d := websocket.Dialer{Subprotocols: []string{"vfs.v1"}, HandshakeTimeout: limit,
		NetDialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
	conn, _, err := d.DialContext(ctx, "ws://c01-test.invalid/vfs", nil)
	if err != nil {
		t.Fatal(err)
	}
	upgrade := <-sockets
	if upgrade.err != nil {
		t.Fatal(upgrade.err)
	}
	p := &c01VFSPeer{Conn: upgrade.conn, t: t, commands: make(chan Command), output: make(chan []byte, 16), result: make(chan error, 1), cancel: cancel}
	_ = p.SetReadDeadline(deadline)
	_ = p.SetWriteDeadline(deadline)
	return p, ctx, conn
}

// Tests that need to set the heartbeat or capture clock drive the call state directly.
func c01SDKPeer(t *testing.T, limit time.Duration) *c01VFSPeer {
	t.Helper()
	p, ctx, conn := c01SDKSocket(t, limit)
	p.state = make(chan func(*call))
	mic, writer := io.Pipe()
	p.mic = writer
	t.Cleanup(func() { _ = writer.Close(); _ = mic.Close() })
	w, err := newWire()
	if err != nil {
		t.Fatal(err)
	}
	w.conn = conn
	s := &call{wire: w, out: c01SDKOutput{events: p.output}}
	s.gate.Store(1)
	incoming := make(chan message, 5)
	go read(ctx, conn, incoming)
	frames := s.capture(ctx, mic, nil)
	go func() {
		defer conn.Close()
		for {
			var err error
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case visit := <-p.state:
				visit(s)
			case cmd := <-p.commands:
				err = s.command(cmd)
			case part, ok := <-frames:
				if !ok {
					err = io.EOF
				} else {
					err = s.upload(part)
				}
			case m, ok := <-incoming:
				switch {
				case !ok:
					err = ErrDisconnected
				case m.err != nil:
					err = m.err
				case m.frame != nil:
					err = s.audio(*m.frame)
				default:
					err = s.control(m.event)
				}
			}
			if err != nil {
				p.result <- err
				return
			}
		}
	}()
	return p
}

func (p *c01VFSPeer) control(kind string) fields {
	p.t.Helper()
	var got fields
	if err := p.ReadJSON(&got); err != nil {
		p.t.Fatalf("read %s: %v", kind, err)
	}
	if got["type"] != kind {
		p.t.Fatalf("want %s, got %v", kind, got)
	}
	return got
}

func (p *c01VFSPeer) send(kind int, data []byte) {
	p.t.Helper()
	if err := p.WriteMessage(kind, data); err != nil {
		p.t.Fatal(err)
	}
}

func (p *c01VFSPeer) event(sample fields, conversation any) {
	p.t.Helper()
	bound := make(fields, len(sample))
	for k, v := range sample {
		bound[k] = v
	}
	if bound["conversation_id"] != nil {
		bound["conversation_id"] = conversation
	}
	b, err := json.Marshal(bound)
	if err != nil {
		p.t.Fatal(err)
	}
	p.send(websocket.TextMessage, b)
}

func (p *c01VFSPeer) wantOutput(want []byte) {
	p.t.Helper()
	select {
	case got := <-p.output:
		if !bytes.Equal(got, want) {
			p.t.Fatalf("output bytes = %d, want %d", len(got), len(want))
		}
	case <-time.After(2 * time.Second):
		p.t.Fatal("output callback missing")
	}
}

func (p *c01VFSPeer) command(cmd Command) {
	p.t.Helper()
	select {
	case p.commands <- cmd:
	case <-time.After(2 * time.Second):
		p.t.Fatal("client did not accept the command")
	}
}

func (p *c01VFSPeer) wantExit(want error) {
	p.t.Helper()
	select {
	case got := <-p.result:
		if !errors.Is(got, want) {
			p.t.Fatalf("client replay returned %v, want %v", got, want)
		}
	case <-time.After(2 * time.Second):
		p.t.Fatal("client replay did not exit")
	}
}

func (p *c01VFSPeer) wantClose() {
	p.t.Helper()
	kind, raw, err := p.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		p.t.Fatalf("want normal WebSocket close, got kind=%d payload=%s error=%v", kind, raw, err)
	}
}

func c01SDKPipeCall(t *testing.T, onInputSnapshot func(InputSnapshot)) (*c01VFSPeer, *os.File) {
	t.Helper()
	p, ctx, conn := c01SDKSocket(t, 4*time.Second)
	mic, writer := io.Pipe()
	p.mic = writer
	t.Cleanup(func() { _ = writer.Close(); _ = mic.Close() })
	speaker, sink, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = speaker.Close(); _ = sink.Close() })
	go func() {
		dial := func(context.Context) (*websocket.Conn, error) { return conn, nil }
		p.result <- run(ctx, dial, mic, nil, c01SDKOutput{events: p.output, pipe: sink}, p.commands, onInputSnapshot)
	}()
	return p, speaker
}

func TestC01SDKInputSnapshots(t *testing.T) {
	cases := c01SDKCases(t)
	got := make(chan InputSnapshot, 32)
	p, _ := c01SDKPipeCall(t, func(s InputSnapshot) { got <- s })
	hello := cases.Replay.Server["hello"]
	hello["capabilities"].(map[string]any)["input_audio"].(map[string]any)["transcription"] = "streaming"
	p.event(hello, nil)
	start := p.control("conversation.start")
	if start["input_snapshots_v1"] != true {
		t.Fatal("snapshot opt-in missing from conversation.start")
	}
	cv := start["conversation_id"].(string)
	draft := maps.Clone(cases.Valid[1])
	draft["input_epoch"] = 0
	p.event(draft, cv)
	p.event(cases.Replay.Server["started"], cv)
	p.control("input_audio.started")
	p.event(draft, "old-call")
	noEpoch := maps.Clone(draft)
	delete(noEpoch, "input_epoch")
	p.event(noEpoch, cv)
	p.event(draft, cv)
	p.event(draft, cv)
	conflict := maps.Clone(draft)
	conflict["text"] = "same revision, different text"
	p.event(conflict, cv)

	update := maps.Clone(draft)
	update["revision"], update["text"], update["stable_chars"] = 2, "", 0
	p.event(update, cv)
	update["revision"], update["segment_id"], update["text"] = 3, "next-segment", "小刺"
	p.event(update, cv)
	p.event(draft, cv)

	final := maps.Clone(cases.Valid[2])
	final["input_epoch"], final["segment_id"], final["revision"] = 0, "next-segment", 3
	p.event(final, cv)
	final["server_event_seq"], final["revision"] = 3, 4
	p.event(final, cv)
	otherTurn := maps.Clone(draft)
	otherTurn["turn_id"], otherTurn["text"], otherTurn["stable_chars"] = "other-turn", "停止", 0
	p.event(otherTurn, cv)
	update["revision"], update["text"] = 5, "late draft"
	p.event(update, cv)
	final["server_event_seq"], final["revision"] = 4, 5
	p.event(final, cv)
	p.event(final, cv)
	p.control("control.ack")

	p.command(Mute)
	p.control("input_audio_mute.commit")
	draft["turn_id"] = "next-turn"
	p.event(draft, cv)
	final["server_event_seq"], final["turn_id"] = 5, "next-turn"
	p.event(final, cv)
	p.event(final, cv)
	p.control("control.ack")
	p.command(Unmute)
	p.control("input_audio_unmute.commit")
	if start := p.control("input_audio.started"); start["epoch"] != float64(1) {
		t.Fatalf("unexpected uplink epoch: %v", start)
	}
	p.event(draft, cv)
	draft["input_epoch"] = 2
	p.event(draft, cv)
	delete(draft, "input_epoch")
	p.event(draft, cv)
	draft["input_epoch"] = 1
	p.event(draft, cv)
	final["server_event_seq"] = 6
	p.event(final, cv)
	final["server_event_seq"], final["input_epoch"], final["revision"] = 7, 1, 2
	p.event(final, cv)
	p.event(final, cv)
	p.control("control.ack")

	want := []InputSnapshot{
		{TurnID: "t2", SegmentID: "i2", Revision: 1, Text: "小刺尾", StableChars: 2},
		{TurnID: "t2", SegmentID: "i2", Revision: 2, Text: ""},
		{TurnID: "t2", SegmentID: "next-segment", Revision: 3, Text: "小刺"},
		{TurnID: "t2", SegmentID: "next-segment", Revision: 4, Text: "小刺猬", Final: true},
		{TurnID: "other-turn", SegmentID: "i2", Revision: 1, Text: "停止"},
		{TurnID: "next-turn", SegmentID: "i2", InputEpoch: 1, Revision: 1, Text: "小刺尾", StableChars: 2},
		{TurnID: "next-turn", SegmentID: "next-segment", InputEpoch: 1, Revision: 2, Text: "小刺猬", Final: true},
	}
	for i := range want {
		want[i].SessionID, want[i].ConversationID = "s-1", cv
	}
	var snapshots []InputSnapshot
	for range len(got) {
		snapshots = append(snapshots, <-got)
	}
	if !slices.Equal(snapshots, want) {
		t.Fatalf("snapshots = %+v, want %+v", snapshots, want)
	}
}

func TestC01SDKInputSnapshotsRequireNegotiation(t *testing.T) {
	cases := c01SDKCases(t)
	for _, tt := range []struct {
		name                          string
		optIn, support, accept, offer bool
	}{
		{name: "no_callback", support: true, accept: true},
		{name: "unsupported", optIn: true, accept: true},
		{name: "declined", optIn: true, support: true, offer: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := make(chan InputSnapshot, 2)
			var callback func(InputSnapshot)
			if tt.optIn {
				callback = func(s InputSnapshot) { got <- s }
			}
			p, _ := c01SDKPipeCall(t, callback)
			hello := maps.Clone(cases.Replay.Server["hello"])
			capabilities := maps.Clone(hello["capabilities"].(map[string]any))
			if !tt.support {
				delete(capabilities, "supports")
			}
			hello["capabilities"] = capabilities
			p.event(hello, nil)
			start := p.control("conversation.start")
			flag, present := start["input_snapshots_v1"]
			if present != tt.offer || (present && flag != true) {
				t.Fatalf("unexpected opt-in: %v (present=%v)", flag, present)
			}
			cv := start["conversation_id"]
			started := maps.Clone(cases.Replay.Server["started"])
			started["input_snapshots_v1"] = tt.accept
			p.event(started, cv)
			p.control("input_audio.started")
			draft, final := maps.Clone(cases.Valid[1]), maps.Clone(cases.Valid[2])
			draft["input_epoch"], final["input_epoch"] = 0, 0
			p.event(draft, cv)
			p.event(final, cv)
			p.event(final, cv)
			p.control("control.ack")
			select {
			case s := <-got:
				t.Fatalf("snapshot without negotiation: %+v", s)
			default:
			}
		})
	}
}

func TestC01SDKPlaybackAndGapReplay(t *testing.T) {
	replay := c01SDKCases(t).Replay
	frame := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("../..", replay.Frames[name]))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	p, speaker := c01SDKPipeCall(t, nil)
	p.command(Mute)
	p.event(replay.Server["hello"], nil)
	cv := p.control("conversation.start")["conversation_id"]
	if cv == nil || cv == "" {
		t.Fatal("client failed to assign a conversation")
	}
	// An unsolicited recovery sequence cannot open input.
	for _, name := range []string{"snapshot", "ready", "started"} {
		p.event(replay.Server[name], cv)
	}
	p.control("input_audio_mute.commit")
	up := frame("uplink")
	if _, err := p.mic.Write(bytes.Repeat([]byte{0x11}, UplinkBytes+UplinkBytes/2)); err != nil {
		t.Fatal(err)
	}
	p.command(Unmute)
	p.control("input_audio_unmute.commit")
	if got := p.control("input_audio.started"); got["epoch"] != float64(1) || got["first_ts"] != float64(0) {
		t.Fatalf("first capture after unmute: %v", got)
	}
	p.event(replay.Server["started"], cv)
	p.control("control.ack")
	if _, err := p.mic.Write(append(bytes.Repeat([]byte{0x11}, UplinkBytes/2), up[16:]...)); err != nil {
		t.Fatal(err)
	}
	kind, raw, err := p.ReadMessage()
	f, parseErr := ParseFrame(raw)
	if err != nil || parseErr != nil || kind != websocket.BinaryMessage || f.Epoch != 1 || f.Seq != 0 ||
		f.TS != 0 || !bytes.Equal(f.PCM, up[16:]) {
		t.Fatalf("first captured frame after unmute: kind=%d frame=%+v errors=%v/%v", kind, f, err, parseErr)
	}

	p.event(replay.Server["reply"], cv)
	down := frame("downlink")
	p.send(websocket.BinaryMessage, down)
	p.wantOutput(down[16:])
	for _, name := range []string{"wrong_reply", "old_epoch"} {
		p.event(replay.Server[name], cv)
	}
	unbound := maps.Clone(replay.Server["old_epoch"])
	unbound["type"] = "response.cancel"
	delete(unbound, "server_event_seq")
	delete(unbound, "epoch")
	p.event(unbound, cv)
	tail := frame("tail")
	p.send(websocket.BinaryMessage, tail)
	p.wantOutput(tail[16:])
	p.event(replay.Server["generation_done"], cv)
	p.event(replay.Server["reply"], cv)
	// No downstream consumer has read from the pipe yet.
	if ack := p.control("control.ack"); ack["last_server_event_seq"] != float64(5) {
		t.Fatalf("duplicate state changed cumulative ACK: %v", ack)
	}
	select {
	case <-p.output:
		t.Fatal("generation completion or replay invoked Stop before clear")
	default:
	}
	written := make([]byte, len(down)+len(tail)-32)
	want := append(bytes.Clone(down[16:]), tail[16:]...)
	if _, err := io.ReadFull(speaker, written); err != nil || !bytes.Equal(written, want) {
		t.Fatalf("pipe did not receive the expected PCM: %v", err)
	}
	p.event(replay.Server["clear"], cv)
	p.wantOutput(nil)
	p.event(replay.Server["next_reply"], cv)
	p.send(websocket.BinaryMessage, down)
	p.event(replay.Server["failed"], cv)
	p.wantOutput(nil)
	p.event(replay.Server["seq_gap"], cv)
	if ack := p.control("control.ack"); ack["gap"] != true || ack["last_server_event_seq"] != float64(8) {
		t.Fatalf("missing sequence was applied: %v", ack)
	}
	p.wantClose()
	p.wantExit(ErrGap)
}

func TestC01SDKPipeHangup(t *testing.T) {
	replay := c01SDKCases(t).Replay
	p, _ := c01SDKPipeCall(t, nil)
	p.event(replay.Server["hello"], nil)
	cv := p.control("conversation.start")["conversation_id"]
	p.event(replay.Server["started"], cv)
	p.control("input_audio.started")

	reply := replay.Server["reply"]
	p.event(reply, cv)
	down := vector(t, "downlink")
	p.send(websocket.BinaryMessage, down)
	p.wantOutput(down[16:])
	p.command(Interrupt)
	p.wantOutput(nil)
	if cancel := p.control("response.cancel"); cancel["response_id"] != reply["response_id"] || cancel["epoch"] != reply["epoch"] {
		t.Fatalf("local interrupt targeted the wrong reply: %v", cancel)
	}
	p.command(Interrupt)
	p.send(websocket.BinaryMessage, down)
	p.event(reply, cv)
	p.control("control.ack")
	select {
	case <-p.output:
		t.Fatal("late media restarted the canceled reply")
	default:
	}

	p.cancel()
	if end := p.control("conversation.end"); end["reason"] != "hangup" || end["conversation_id"] != cv {
		t.Fatalf("unexpected hangup: %v", end)
	}
	p.wantClose()
	p.wantExit(context.Canceled)
	if _, err := p.mic.Write(make([]byte, UplinkBytes)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("capture still open after hangup: %v", err)
	}
}

func TestC01SDKFileCapturePlayback(t *testing.T) {
	replay := c01SDKCases(t).Replay
	up, down, tail := vector(t, "uplink"), vector(t, "downlink"), vector(t, "tail")
	pcm := append(bytes.Clone(up[16:]), up[16:28]...)
	for _, status := range []string{"completed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			p, ctx, conn := c01SDKSocket(t, 4*time.Second)
			dir := t.TempDir()
			input, err := os.Create(filepath.Join(dir, "in.wav"))
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			if _, err := io.Copy(input, wavInput(pcm)); err != nil {
				t.Fatal(err)
			}
			if _, err := input.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			output, err := os.Create(filepath.Join(dir, "out.wav"))
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()
			go func() {
				dial := func(context.Context) (*websocket.Conn, error) { return conn, nil }
				p.result <- smoke(ctx, dial, input, output, nil)
			}()
			p.event(replay.Server["hello"], nil)
			cv := p.control("conversation.start")["conversation_id"]
			p.event(replay.Server["started"], cv)
			p.control("input_audio.started")
			for i, want := range [][]byte{pcm[:UplinkBytes], pcm[UplinkBytes:]} {
				kind, raw, err := p.ReadMessage()
				f, parseErr := ParseFrame(raw)
				if err != nil || parseErr != nil || kind != websocket.BinaryMessage || f.Direction != Up ||
					f.Epoch != 0 || f.Seq != uint16(i) || f.TS != uint32(i*UplinkBytes/2) ||
					f.Flags != byte(i+1) || !bytes.Equal(f.PCM, want) {
					t.Fatalf("unexpected WAV uplink frame %d: header=%+v errors=%v/%v", i, f, err, parseErr)
				}
			}
			commit := p.control("input_audio_buffer.commit")
			p.event(replay.Server["reply"], cv)
			p.send(websocket.BinaryMessage, down)
			p.send(websocket.BinaryMessage, down)
			p.send(websocket.BinaryMessage, tail)
			done := maps.Clone(replay.Server["generation_done"])
			done["status"], done["server_event_seq"] = status, 3
			p.event(done, cv)
			p.event(replay.Server["reply"], cv)
			p.control("control.ack")
			p.event(fields{"type": "control.ack", "ack_event_id": commit["event_id"], "result": "ok"}, nil)
			if status == "completed" {
				p.control("conversation.end")
			}
			p.wantClose()
			var wantErr error
			if status == "cancelled" {
				wantErr = ErrCanceled
			}
			p.wantExit(wantErr)
			wav, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			if status == "cancelled" {
				if len(wav) != 0 {
					t.Fatal("canceled reply produced a WAV")
				}
				return
			}
			want := append(bytes.Clone(down[16:]), tail[16:]...)
			if len(wav) != 44+len(want) || binary.LittleEndian.Uint32(wav[24:]) != 24000 ||
				binary.LittleEndian.Uint32(wav[40:]) != uint32(len(want)) || !bytes.Equal(wav[44:], want) {
				t.Fatal("unexpected WAV output rate, length, or PCM")
			}
		})
	}
}

func TestC01SDKRejectMalformedResponseDone(t *testing.T) {
	cases := c01SDKCases(t)
	for _, raw := range cases.Invalid {
		var done event
		if err := json.Unmarshal(raw, &done); err != nil {
			continue
		}
		if done.Type != "response.done" {
			continue
		}
		name := done.Status
		if name == "" {
			name = "missing"
		}
		t.Run(name, func(t *testing.T) {
			output := make(chan []byte, 4)
			s := &call{
				wire:    &wire{session: done.Session, conversation: done.Conversation, received: done.Seq - 2},
				out:     c01SDKOutput{events: output},
				started: true,
			}
			if err := s.control(event{Type: "response.created", Response: done.Response, Item: done.Item, Epoch: done.Epoch, Seq: done.Seq - 1}); err != nil {
				t.Fatal(err)
			}
			track := s.track
			pcm := make([]byte, DownlinkBytes)
			if err := s.audio(Frame{Direction: Down, Epoch: track.epoch, Flags: Start, PCM: pcm}); err != nil {
				t.Fatal(err)
			}
			if len(output) != 1 || !bytes.Equal(<-output, pcm) {
				t.Fatal("matching audio did not enter the output queue")
			}

			if err := s.control(done); !errors.Is(err, ErrProtocol) {
				t.Errorf("malformed completion returned %v, want %v", err, ErrProtocol)
			}
			if s.received != done.Seq-1 {
				t.Errorf("malformed completion advanced the cumulative sequence to %d", s.received)
			}
			if s.track != track || track.generated || len(output) != 0 {
				t.Error("malformed completion stopped playback or changed the active track")
			}
		})
	}
}

func TestC01SDKReportsUplinkCongestion(t *testing.T) {
	replay := c01SDKCases(t).Replay
	p := c01SDKPeer(t, 4*time.Second)
	p.event(replay.Server["hello"], nil)
	cv := p.control("conversation.start")["conversation_id"]
	p.event(replay.Server["started"], cv)
	p.control("input_audio.started")
	result := make(chan error, 1)
	p.state <- func(s *call) {
		s.ts = UplinkBytes / 2
		result <- s.upload(sample{generation: s.gate.Load(), ms: s.ms() - 101})
	}
	if gap := p.control("input_audio.gap"); gap["epoch"] != float64(0) || gap["first_ts"] != float64(UplinkBytes/2) ||
		gap["reason"] != "congestion" || gap["unknown"] != true || gap["missing_samples"] != nil {
		t.Fatalf("unexpected uplink gap: %v", gap)
	}
	if err := <-result; !errors.Is(err, ErrGap) {
		t.Fatalf("stale uplink returned %v, want %v", err, ErrGap)
	}
}

func TestC01SDKRejectCapabilityAndMalformedHeartbeat(t *testing.T) {
	cases := c01SDKCases(t)
	for i, raw := range cases.Invalid {
		var msg fields
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		if (msg["type"] == "session.created" && msg["resumed"] == nil) || msg["type"] == "session.heartbeat_ack" {
			t.Run(fmt.Sprintf("%s-%d", msg["type"], i), func(t *testing.T) {
				p := c01SDKPeer(t, 4*time.Second)
				if msg["type"] == "session.heartbeat_ack" {
					p.event(cases.Replay.Server["hello"], nil)
					p.control("conversation.start")
				}
				p.send(websocket.TextMessage, raw)
				p.wantExit(ErrProtocol)
			})
		}
	}
}

func TestC01SDKHeartbeatAndLocalCancel(t *testing.T) {
	replay := c01SDKCases(t).Replay
	p := c01SDKPeer(t, 5*time.Second)
	p.command(Mute)
	p.event(replay.Server["hello"], nil)
	cv := p.control("conversation.start")["conversation_id"]
	p.event(replay.Server["started"], cv)
	p.control("input_audio_mute.commit")
	// Initialize an outstanding beat without waiting on the production ticker.
	p.state <- func(s *call) { s.awaiting, s.missed = 5000, 1 }
	heartbeat := replay.Server["heartbeat"]
	old := maps.Clone(heartbeat)
	old["t"] = float64(4999)
	for _, phase := range []struct {
		event  fields
		stamp  int64
		missed int
	}{{old, 5000, 1}, {heartbeat, 0, 0}} {
		p.event(phase.event, cv)
		p.event(replay.Server["started"], cv)
		p.control("control.ack")
		checked := make(chan bool, 1)
		p.state <- func(s *call) { checked <- s.awaiting == phase.stamp && s.missed == phase.missed && s.muted }
		if !<-checked {
			t.Fatalf("heartbeat %v changed the wrong pending beat or mute state", phase.event["t"])
		}
	}
	p.event(replay.Server["reply"], cv)
	down, err := os.ReadFile(filepath.Join("../..", replay.Frames["downlink"]))
	if err != nil {
		t.Fatal(err)
	}
	p.send(websocket.BinaryMessage, down)
	p.wantOutput(down[16:])
	p.command(Interrupt)
	p.wantOutput(nil)
	cancel := p.control("response.cancel")
	if cancel["response_id"] != replay.Server["reply"]["response_id"] || cancel["epoch"] != replay.Server["reply"]["epoch"] {
		t.Fatalf("local interrupt targeted the wrong reply: %v", cancel)
	}
	p.send(websocket.BinaryMessage, down)
	// The same stream may deliver one more frame after the local stop.
	p.event(replay.Server["reply"], cv)
	p.control("control.ack")
	select {
	case <-p.output:
		t.Fatal("late media or replay reinstated stopped output")
	default:
	}
	_ = p.Close()
	p.wantExit(ErrDisconnected)
}
