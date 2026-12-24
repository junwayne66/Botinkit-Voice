package server_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/model"
	"vfs.local/server/app/server"
	"vfs.local/server/app/session"
)

// Exercise admission, audio and model transports together, without a deployed service.
func TestIsolatedTLSCall(t *testing.T) {
	for _, snapshots := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshots=%t", snapshots), func(t *testing.T) {
			isolatedCall(t, snapshots)
		})
	}
}

func isolatedCall(t *testing.T, snapshots bool) {
	var catalogs, asr, llm, tts atomic.Int32
	models := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("missing model credential")
		}
		switch r.URL.Path {
		case "/v1/models":
			catalogs.Add(1)
			io.WriteString(w, `{"data":[{"id":"asr"},{"id":"llm"},{"id":"tts"}]}`)
		case "/v1/audio/transcriptions":
			asr.Add(1)
			io.WriteString(w, `{"text":"测试"}`)
		case "/v1/chat/completions":
			round := llm.Add(1)
			var body struct{ Messages []model.Message }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Messages) != int(round)*2 ||
				(round == 2 && (body.Messages[1].Content != "测试" || body.Messages[2].Content != "收到。")) {
				t.Error("missing or duplicate history")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, `data: {"choices":[{"delta":{"content":"收到。"},"finish_reason":"stop"}]}

data: [DONE]

`)
		case "/v1/audio/speech":
			tts.Add(1)
			var wav bytes.Buffer
			wav.WriteString("RIFF")
			binary.Write(&wav, binary.LittleEndian, uint32(36+1088))
			wav.WriteString("WAVEfmt ")
			binary.Write(&wav, binary.LittleEndian, []uint32{16, 65537, 24000, 48000, 0x100002})
			wav.WriteString("data")
			binary.Write(&wav, binary.LittleEndian, uint32(1088))
			wav.Write(bytes.Repeat([]byte{0, 12}, 544))
			w.Write(wav.Bytes())
		default:
			t.Error("unexpected upstream route")
			http.NotFound(w, r)
		}
	}))
	defer models.Close()
	t.Setenv("VFS_TEST_STAGE", "synthetic")
	cfg := model.Config{Stages: map[string]model.Stage{}}
	for _, stage := range []string{"asr", "llm", "tts"} {
		cfg.Stages[stage] = model.Stage{URL: models.URL + "/v1/", Model: stage, Protocol: "https", KeyEnv: "VFS_TEST_STAGE", Probe: "catalog", TimeoutMS: 3000}
	}
	dir := filepath.Join(t.TempDir(), "admit")
	events := make(chan session.Event, 8)
	vfs := httptest.NewTLSServer(server.NewWithObserver([]string{"127.0.0.1"}, dir, model.New(cfg, models.Client()), func(e session.Event) { events <- e }))
	defer vfs.Close()
	for i := 0; i < 8; i++ {
		resp, err := vfs.Client().Get(vfs.URL + "/ready")
		if err != nil {
			t.Fatal(err)
		}
		var status struct {
			Version string
			Calls   *int
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || len(raw) > 1024 || json.Unmarshal(raw, &status) != nil || status.Calls == nil || status.Version == "" || bytes.Contains(raw, []byte("synthetic")) {
			t.Fatal("invalid H5 readiness reply")
		}
	}
	if catalogs.Load()+asr.Load()+llm.Load()+tts.Load() != 0 {
		t.Fatal("status contacted a model")
	}
	token, err := server.Issue("call-test", dir)
	if err != nil {
		t.Fatal(err)
	}
	dial := websocket.Dialer{TLSClientConfig: vfs.Client().Transport.(*http.Transport).TLSClientConfig, Subprotocols: []string{"vfs.v1"}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := dial.DialContext(ctx, "wss"+strings.TrimPrefix(vfs.URL, "https")+"/vfs", http.Header{"Device-Id": {"call-test"}, "Authorization": {"Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	deadline, _ := ctx.Deadline()
	ws.SetReadDeadline(deadline)
	seq, command := 0, 0
	next := func(kind string) map[string]any {
		t.Helper()
		var m map[string]any
		if err := ws.ReadJSON(&m); err != nil {
			t.Fatal(err)
		}
		if m["type"] != kind {
			t.Fatalf("got %v, expected %s", m["type"], kind)
		}
		if v, ok := m["server_event_seq"].(float64); ok {
			seq++
			if int(v) != seq {
				t.Fatal("broken server event sequence")
			}
		}
		return m
	}
	hello := next("session.created")
	if catalogs.Load() != 0 {
		t.Fatal("upgrade cannot check models")
	}
	send := func(kind string, m map[string]any) {
		t.Helper()
		command++
		m["session_id"], m["conversation_id"], m["type"], m["event_id"] = hello["session_id"], "demo", kind, fmt.Sprintf("c-%d", command)
		if err := ws.WriteJSON(m); err != nil {
			t.Fatal(err)
		}
	}
	start := map[string]any{"trigger": "call"}
	if snapshots {
		start["input_snapshots_v1"] = true
	}
	send("conversation.start", start)
	next("conversation.started")
	next("control.ack")
	for catalogs.Load() == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if catalogs.Load() != 1 || asr.Load() != 0 {
		t.Fatal("wrong call.before")
	}
	// Wait for the catalog to be applied before testing independent request.before checks.
	for {
		resp, err := vfs.Client().Get(vfs.URL + "/ready")
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if bytes.Count(raw, []byte("listed")) == 3 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("missing model observations")
		}
		time.Sleep(time.Millisecond)
	}
	for round := 1; round <= 2; round++ {
		epoch := round + 10
		send("input_audio.started", map[string]any{"epoch": epoch, "first_ts": 0})
		next("control.ack")
		data := make([]byte, 656)
		data[0], data[2] = 17, 1
		binary.LittleEndian.PutUint16(data[4:], uint16(epoch))
		for i := 17; i < len(data); i += 2 {
			data[i] = 11
		}
		if err := ws.WriteMessage(websocket.BinaryMessage, data); err != nil {
			t.Fatal(err)
		}
		send("input_audio_buffer.commit", map[string]any{})
		var text map[string]any
		if snapshots {
			next("control.ack")
			text = next("conversation.item.input_audio_transcription.completed")
			if text["response_id"] != nil || text["epoch"] != nil || text["input_epoch"] != float64(epoch) {
				t.Fatal("input tied to output")
			}
		}
		turn := next("turn.committed")
		reply := next("response.created")
		if !snapshots {
			next("control.ack")
			text = next("conversation.item.input_audio_transcription.completed")
			if text["response_id"] != reply["response_id"] {
				t.Fatal("legacy response binding changed")
			}
		}
		if text["text"] != "测试" || text["turn_id"] != turn["turn_id"] || text["revision"] != turn["revision"] || reply["epoch"] != float64(round) {
			t.Fatal("wrong input/response identity")
		}
		next("response.output_audio_transcript.delta")
		for i, size := range []int{976, 144} {
			kind, b, err := ws.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage || len(b) != size || b[0] != 18 || b[2] != byte(i+1) || b[17] != 12 {
				t.Fatal("bad downlink", i, err)
			}
		}
		next("response.output_audio.done")
		next("metrics.turn")
		if next("response.done")["status"] != "completed" {
			t.Fatal("failed turn")
		}
		stop := map[string]any{"reason": "done", "position_ms": 22, "played_ms": 22, "ack_seq": 1, "response_id": reply["response_id"], "item_id": reply["item_id"], "epoch": reply["epoch"]}
		if snapshots {
			stop["alignment"] = "sentence"
			stop["clock_segment"] = "clock-1"
			stop["error_ms"] = 2
		}
		send("playback.stopped", stop)
		next("control.ack")
		if len(events) != 2 {
			t.Fatal("missing or repeated evidence", len(events))
		}
		final, playback := <-events, <-events
		if final.Kind != "FinalEvent" || !final.Final || final.Text != "测试" || final.InputEpoch != uint16(epoch) || final.TurnID != text["turn_id"] ||
			final.OriginalCallKey != hello["session_id"].(string)+"/demo" || final.ConnectionID == "" || final.EventID == playback.EventID ||
			playback.Kind != "PlaybackPrefix" || !playback.Final || playback.TurnID != final.TurnID || playback.Epoch != uint16(round) || playback.PlayedMS != 22 {
			t.Fatal("wrong logical evidence")
		}
		if snapshots {
			if playback.Text != "收到。" || playback.ClockSegment != "clock-1" || playback.ErrorBoundMS == nil || *playback.ErrorBoundMS != 2 {
				t.Fatal("missing sentence evidence")
			}
		} else if playback.Text != "" || playback.Alignment != "unknown" {
			t.Fatal("legacy ack is not verified external evidence")
		}
	}
	send("conversation.end", map[string]any{"reason": "hangup"})
	next("conversation.ended")
	next("control.ack")
	if len(events) != 1 {
		t.Fatal("missing or repeated call end")
	}
	if e := <-events; e.Kind != "CallEnded" || e.Reason != "hangup" || !e.EndConfirmed {
		t.Fatal("wrong call end")
	}
	if catalogs.Load() != 7 || asr.Load() != 2 || llm.Load() != 2 || tts.Load() != 2 {
		t.Fatal("wrong per-stage request count")
	}
}
