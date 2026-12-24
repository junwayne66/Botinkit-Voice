package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/model"
)

type liveFixture struct {
	splitFixture
	config model.LiveASR
}

func (p liveFixture) CaptionASR() model.LiveASR { return p.config }
func (p liveFixture) Speak(_ context.Context, _ model.Request, _ model.Transcript, _ string, _ model.Publish) (model.Result, error) {
	return model.Result{Audio: make([]byte, 960)}, nil
}

func TestDesktopASRHandshakeKeepsLead(t *testing.T) {
	// Hold the upgrade until the session accepts two seconds of audio,
	// plus the first active frame and the 240 ms leading window.
	const count = 12 + 1 + 100
	open := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-open:
		case <-r.Context().Done():
			return
		}
		up := websocket.Upgrader{}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for i := 0; i < count; i++ {
			kind, data, err := ws.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage || !bytes.Equal(data, uplink(1, 0, 0, uint16(i+1))[headerLen:]) {
				t.Errorf("missing or reordered frame %d: %v", i, err)
				return
			}
		}
		if kind, data, err := ws.ReadMessage(); err != nil || kind != websocket.TextMessage || string(data) != "Done" {
			t.Errorf("expected a single end marker: %v", err)
			return
		}
		ws.WriteJSON(fields{"text": "小刺猬。", "final": true})
	}))
	defer server.Close()
	config := model.LiveASR{ZipURL: "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/audio/stream"}
	p := welcomeFixture{liveFixture: liveFixture{scripted(), config}}
	h := openCall(t, p, "")
	h.command("conversation.start", fields{"trigger": "call", "input_snapshots_v1": true, "input_vad_v1": true})
	h.next("conversation.started")
	h.ack()
	h.begin(1)
	for i := 0; i < count; i++ {
		frame := uplink(1, uint16(i), uint32(320*i), uint16(i+1))
		if i >= 12 {
			frame[2] |= 0x40
		}
		h.send(websocket.BinaryMessage, frame)
	}
	h.command("input_audio_buffer.commit", nil)
	h.ack()
	close(open)
	h.next(inputDelta)
	h.next(inputCompleted)
	h.next("turn.committed")
	h.output()
	if len(p.replies) != 1 {
		t.Fatal("expected one answer")
	}
}

// Exercise the actual PCM stream, end marker and multipart request. No network
// beyond loopback. Business replies are counted independently from snapshots.
func TestCaptionTwoPass(t *testing.T) {
	for _, tc := range []struct{ status, want string }{
		{"accepted", "小刺猬。"}, {"timeout", "小刺位"}, {"error", "小刺位"}, {"empty", "小刺位"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					calls.Add(1)
					f, _, err := r.FormFile("file")
					if err != nil {
						t.Error(err)
						return
					}
					data, err := io.ReadAll(f)
					f.Close()
					if err != nil || len(data) != 44+48*uplinkBytes {
						t.Errorf("whole WAV: %d, %v", len(data), err)
					}
					switch tc.status {
					case "timeout":
						<-r.Context().Done()
					case "error":
						w.WriteHeader(503)
					case "empty":
						io.WriteString(w, `{"text":" "}`)
					default:
						io.WriteString(w, `{"text":"小刺猬。"}`)
					}
					return
				}
				up := websocket.Upgrader{}
				ws, err := up.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.Close()
				n := 0
				for {
					kind, data, err := ws.ReadMessage()
					if err != nil {
						return
					}
					if kind == websocket.TextMessage {
						if string(data) != "Done" || n != 48 {
							t.Errorf("zip flush at %d", n)
						}
						ws.WriteJSON(fields{"text": "小刺位", "final": true})
						return
					}
					n++
					if n == 1 {
						ws.WriteJSON(fields{"text": "", "final": false})
					}
					if n == 13 {
						ws.WriteJSON(fields{"text": "小刺", "final": false})
					}
				}
			}))
			defer server.Close()
			p := liveFixture{scripted(), model.LiveASR{ZipURL: "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/audio/stream", CorrectURL: server.URL + "/v1/audio/transcriptions", CorrectTimeout: 250 * time.Millisecond}}
			h := openCall(t, p, "")
			h.snapshots("streaming")
			h.begin(42)
			for i := 0; i < 12; i++ {
				h.send(websocket.BinaryMessage, uplink(42, uint16(i), uint32(i*320), 0))
			}
			h.samples(42, 12, 3)
			first := h.next(inputDelta)
			if first["text"] != "小刺" || len(p.replies) != 0 {
				t.Fatal(first)
			}
			h.samples(42, 15, 9)
			for i := 24; i < 48; i++ {
				h.send(websocket.BinaryMessage, uplink(42, uint16(i), uint32(i*320), 0))
			}
			zip, final, commit := h.next(inputDelta), h.next(inputCompleted), h.next("turn.committed")
			for i, m := range []fields{first, zip, final, commit} {
				if m["turn_id"] != first["turn_id"] || m["segment_id"] != first["segment_id"] || m["revision"] != float64(min(i+1, 3)) {
					t.Fatal(m)
				}
			}
			if zip["text"] != "小刺位" || final["text"] != tc.want || commit["asr_correction"] != tc.status {
				t.Fatal(zip, final, commit)
			}
			h.output()
			if calls.Load() != 1 || len(p.replies) != 1 {
				t.Fatal(calls.Load(), len(p.replies))
			}
		})
	}
}

func liveSession(t *testing.T) (*session, *speech, *captionPiece, *[]fields) {
	t.Helper()
	var events []fields
	s := newSession(context.Background(), liveFixture{scripted(), model.LiveASR{}}, func(kind int, b []byte) error {
		if kind == websocket.TextMessage {
			var m fields
			if err := json.Unmarshal(b, &m); err != nil {
				return err
			}
			events = append(events, m)
		}
		return nil
	})
	t.Cleanup(s.stop)
	s.snapshots = true
	s.cid = "test"
	s.origin = 1
	s.capture = &capture{epoch: 1, ts: 3200, voiced: 3200}
	x := s.candidate()
	ctx, stop := context.WithCancel(s.ctx)
	p := &captionPiece{seg: &segment{voiced: 3200, last: 3199}, end: time.Now()}
	x.live = &captionTurn{ctx: ctx, stop: stop, pieces: []*captionPiece{p}, metrics: fields{}}
	return s, x, p, &events
}

func TestCaptionBargeIn(t *testing.T) {
	s, x, p, ev := liveSession(t)
	r := &reply{ids: fields{"epoch": 1}, started: true, sentSamples: 9600, stop: func() {}}
	s.reply = r
	x.overlap = r
	for _, text := range []string{"嗯", "没错", "是", "嗯不过明天我没空"} {
		if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: text}); err != nil {
			t.Fatal(err)
		}
		if text != "嗯不过明天我没空" && s.reply != r {
			t.Fatal("yielded to acknowledgement")
		}
	}
	var decisions, clears int
	for _, m := range *ev {
		switch m["type"] {
		case "barge_in.decision":
			decisions++
			if m["action"] != "stop" {
				t.Fatal(m)
			}
		case "output_audio_buffer.clear":
			clears++
		case inputDelta, "response.done":
		default:
			t.Fatal(m)
		}
	}
	if decisions != 1 || clears != 1 || s.reply != nil || x.draft != "嗯不过明天我没空" {
		t.Fatal(*ev)
	}
}

func TestCaptionIncomplete(t *testing.T) {
	s, x, p, ev := liveSession(t)
	if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: "今天天气挺好我想去", final: true}); err != nil {
		t.Fatal(err)
	}
	if x.follow == nil || s.reply != nil || len(*ev) != 1 {
		t.Fatal(*ev)
	}
	frame := func(i int) {
		t.Helper()
		if err := s.receive(packet{websocket.BinaryMessage, uplink(1, uint16(i), uint32((i+10)*320), 0)}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 249; i++ {
		frame(i)
	}
	frame(248)
	if x.asked {
		t.Fatal("premature question")
	}
	frame(249)
	select {
	case u := <-s.updates:
		if err := s.apply(u); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("missing question")
	}
	frame(250)
	if s.reply == nil || !s.reply.follow || !x.asked || s.speech != x || len(s.history) != 0 {
		t.Fatal(*ev)
	}
	for _, m := range *ev {
		if m["type"] == "turn.committed" || m["type"] == inputCompleted {
			t.Fatal(m)
		}
	}
}

func TestCaptionStaleAndConflict(t *testing.T) {
	s, x, p, ev := liveSession(t)
	x.draft = "是今天"
	x.revision = 1
	p.text = x.draft
	p.final = true
	stale := &checkJob{revision: 1, started: time.Now(), deadline: time.Now().Add(time.Second)}
	active := *stale
	x.live.checking = &active
	u := &captionResult{turn: x.live, check: stale, text: "是今天。"}
	if err := s.captionResult(u); err != nil || len(*ev) > 0 {
		t.Fatal(err, *ev)
	}
	u.check = &active
	u.text = "不是今天。"
	if err := s.captionResult(u); err != nil || x.follow == nil || s.reply != nil || len(*ev) != 0 {
		t.Fatal(err, *ev)
	}
	if err := s.control("input_audio_mute.commit", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.control("input_audio_unmute.commit", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.control("input_audio.started", fields{"epoch": json.Number("2"), "first_ts": json.Number("0")}); err != nil {
		t.Fatal(err)
	}
	y := s.candidate()
	y.draft = "新一轮"
	if err := s.captionResult(u); err != nil || y.draft != "新一轮" || s.reply != nil || len(*ev) != 1 {
		t.Fatal(err, *ev)
	}
}

// Re-enter capture while correction A is pending. Even if A returns success
// after its cancellation, correction B must be the only submission and must
// include both audio pieces (no stale partial sent to Respond).
func TestCaptionResumeDuringReview(t *testing.T) {
	s, x, first, ev := liveSession(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			requests.Add(1)
			f, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			data, err := io.ReadAll(f)
			f.Close()
			if err != nil || len(data) != 44+uplinkBytes*(10+8+24) || data[44] != 17 || data[44+uplinkBytes*10] != 132 {
				t.Error("missing continuation or original audio", len(data))
			}
			io.WriteString(w, `{"text":"下午三点，不，改成四点。"}`)
			return
		}
		up := websocket.Upgrader{}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		for {
			kind, _, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.TextMessage {
				ws.WriteJSON(fields{"text": "不改成四点", "final": true})
				return
			}
		}
	}))
	defer server.Close()
	s.live.ZipURL = "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/audio/stream"
	s.live.CorrectURL = server.URL + "/v1/audio/transcriptions"
	first.text = "下午三点"
	first.seg.pcm = make([]byte, 10*uplinkBytes)
	for k := range 10 {
		copy(first.seg.pcm[k*uplinkBytes:], uplink(1, 0, 0, 800)[headerLen:])
	}
	first.seg.pcm[0] = 17
	first.final = true
	x.draft = first.text
	x.revision = 1
	x.live.bytes = len(first.seg.pcm)
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	job := &checkJob{stop: cancel, started: time.Now(), deadline: time.Now().Add(time.Second), revision: 1}
	x.live.checking = job
	for i := 0; i < 32; i++ {
		var level uint16
		if i < 8 {
			level = 900
		}
		if err := s.receive(packet{websocket.BinaryMessage, uplink(1, uint16(i), uint32((i+10)*320), level)}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if ctx.Err() == nil {
				t.Fatal("old check not cancelled")
			}
			if err := s.captionResult(&captionResult{turn: x.live, check: job, text: "下午三点。"}); err != nil || len(*ev) != 0 {
				t.Fatal(err, *ev)
			}
		}
	}
	for s.speech != nil {
		select {
		case u := <-s.updates:
			if err := s.apply(u); err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no correction", *ev)
		}
	}
	if requests.Load() != 1 || len(*ev) != 4 || (*ev)[1]["text"] != "下午三点，不，改成四点。" || (*ev)[2]["type"] != "turn.committed" || (*ev)[3]["type"] != "response.created" {
		t.Fatal(*ev)
	}
	if err := s.captionResult(&captionResult{turn: x.live, check: job, text: "下午三点。"}); err != nil || len(*ev) != 4 {
		t.Fatal(err, *ev)
	}
}

func TestCaptionCompleteCorrectionWins(t *testing.T) {
	s, x, p, ev := liveSession(t)
	x.draft = "我想去"
	x.revision = 1
	p.text = x.draft
	p.final = true
	j := &checkJob{revision: 1, started: time.Now(), deadline: time.Now().Add(time.Second)}
	x.live.checking = j
	if err := s.captionResult(&captionResult{turn: x.live, check: j, text: "我想去北京。"}); err != nil {
		t.Fatal(err)
	}
	if s.speech != nil || s.reply == nil || len(*ev) != 3 || (*ev)[0]["text"] != "我想去北京。" {
		t.Fatal(*ev)
	}
}

func TestCaptionFloorAcrossPause(t *testing.T) {
	s, x, p, ev := liveSession(t)
	s.reply = &reply{ids: fields{"epoch": 1}, started: true, sentSamples: 9600, stop: func() {}}
	x.overlap = s.reply
	p.text = "不过明天我没空"
	p.final = true
	last := &captionPiece{seg: &segment{voiced: 320, last: 4000}, end: time.Now()}
	x.live.pieces = append(x.live.pieces, last)
	if err := s.captionResult(&captionResult{turn: x.live, piece: last, text: "嗯", final: true}); err != nil {
		t.Fatal(err)
	}
	if s.speech != nil || s.reply == nil || s.reply == x.overlap || len(s.history) != 1 || s.history[0].Content != "不过明天我没空嗯" {
		t.Fatal(*ev)
	}
}

func TestCaptionAfterOnePromptCanContinue(t *testing.T) {
	s, x, p, ev := liveSession(t)
	x.asked = true
	if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: "我想去", final: true}); err != nil {
		t.Fatal(err)
	}
	if x.follow != nil || s.reply != nil || s.speech != x || len(*ev) != 1 {
		t.Fatal(*ev)
	}
	last := &captionPiece{seg: &segment{voiced: 3200, last: 7000}, end: time.Now()}
	x.live.pieces = append(x.live.pieces, last)
	if err := s.captionResult(&captionResult{turn: x.live, piece: last, text: "北京", final: true}); err != nil {
		t.Fatal(err)
	}
	if s.speech != nil || len(s.history) != 1 || s.history[0].Content != "我想去北京" || (*ev)[3]["type"] != "turn.committed" || (*ev)[3]["turn_id"] != x.id {
		t.Fatal(*ev)
	}
}

func TestCaptionNoDuplicateWhileChecking(t *testing.T) {
	s, x, p, ev := liveSession(t)
	p.final = true
	p.text = "下午"
	last := &captionPiece{seg: &segment{voiced: 3200, last: 7000}, text: "三点", final: true}
	x.live.pieces = append(x.live.pieces, last)
	j := &checkJob{revision: 1, started: time.Now(), deadline: time.Now().Add(time.Second)}
	x.live.checking = j
	for _, part := range x.live.pieces {
		for _, final := range []bool{false, true} {
			if err := s.captionResult(&captionResult{turn: x.live, piece: part, text: "五点", final: final}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if x.live.checking != j || p.text != "下午" || last.text != "三点" || len(*ev) > 0 {
		t.Fatal(*ev)
	}
}

func TestCaptionCorrectedBackchannel(t *testing.T) {
	for _, tc := range []struct {
		zip, corrected string
		take           bool
	}{
		{"嗯", "嗯我明天有空。", true},
		{"按", "嗯。", false},
		{"没错", "没错。", false},
	} {
		t.Run(tc.zip, func(t *testing.T) {
			s, x, p, ev := liveSession(t)
			old := &reply{ids: fields{"epoch": 1}, started: true, sentSamples: 9600, stop: func() {}}
			s.reply = old
			x.overlap = old
			p.text = tc.zip
			p.final = true
			x.draft = tc.zip
			x.revision = 1
			j := &checkJob{revision: 1, started: time.Now(), deadline: time.Now().Add(time.Second)}
			x.live.checking = j
			if err := s.captionResult(&captionResult{turn: x.live, check: j, text: tc.corrected}); err != nil {
				t.Fatal(err)
			}
			if tc.take {
				if s.reply == old || s.reply == nil || len(s.history) != 1 || s.history[0].Content != tc.corrected {
					t.Fatal(*ev)
				}
			} else if s.reply != old || len(s.history) > 0 || len(*ev) != 1 || (*ev)[0]["type"] != inputDelta {
				t.Fatal(*ev)
			}
		})
	}
}

func TestMacPreviousDialFailedDuringNewSpeech(t *testing.T) {
	const question = "小婷，能讲个故事吗？"
	var rejectCheck atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			file, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer file.Close()
			wav, err := io.ReadAll(file)
			if err != nil || len(wav) != 44+2*uplinkBytes || wav[44] != 1 || wav[44+uplinkBytes] != 2 {
				t.Error("missing audio from either piece")
			}
			if !rejectCheck.Load() {
				json.NewEncoder(w).Encode(map[string]string{"text": question})
				return
			}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	live := model.LiveASR{ZipURL: "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/audio/stream"}
	_, failure := live.Stream(context.Background(), make(chan []byte), nil)
	if _, code := model.Failure(failure); code != "unavailable" {
		t.Fatalf("expected failed stream dial, got %s", code)
	}
	for _, tc := range []struct {
		name                   string
		resumed, correct, desk bool
		status                 string
	}{
		{"corrected", true, true, true, "accepted"},
		{"unconfirmed", true, true, true, "error"},
		{"current", false, true, true, ""},
		{"no correction", true, false, true, ""},
		{"non desktop", true, true, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, x, first, events := liveSession(t)
			s.live = &model.LiveASR{}
			if tc.correct {
				s.live.CorrectURL = server.URL + "/v1/audio/transcriptions"
			}
			if tc.desk {
				s.desk = &discussion{tags: true}
			}
			first.tag = "unknown"
			first.seg.pcm = make([]byte, uplinkBytes)
			first.seg.pcm[0] = 1
			tail := &captionPiece{tag: "A"}
			if tc.resumed {
				x.live.pieces = append(x.live.pieces, tail)
				s.capture.buf = make([]byte, uplinkBytes)
			}
			err := s.captionResult(&captionResult{turn: x.live, piece: first, final: true, err: failure})
			if err != nil {
				t.Fatal(err)
			}
			if tc.status == "" {
				if s.speech != nil || len(*events) != 1 || (*events)[0]["type"] != "error" {
					t.Fatal("legitimate failure was suppressed")
				}
				return
			}
			if s.speech != x || s.capture.discardSegment || !first.final || !x.live.incompleteZip || len(*events) != 0 {
				t.Fatal("a previous failed ASR dial discarded live speech")
			}
			s.provider = s.split
			s.capture.buf = nil
			tail.seg = &segment{voiced: 6400, last: 9599}
			tail.end = time.Now()
			tail.seg.pcm = make([]byte, uplinkBytes)
			tail.seg.pcm[0] = 2
			x.live.bytes = 2 * uplinkBytes
			rejectCheck.Store(tc.status == "error")
			if err := s.captionResult(&captionResult{turn: x.live, piece: tail, text: question, final: true}); err != nil {
				t.Fatal(err)
			}
			if x.live.checking == nil {
				t.Fatal("did not wait for whole-turn correction")
			}
			select {
			case result := <-s.updates:
				if err := s.apply(result); err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("missing correction")
			}
			if tc.status == "accepted" {
				if s.reply == nil || !s.reply.invited {
					t.Fatal("expected isolated public question only")
				}
			} else if s.reply != nil || s.speech != nil {
				t.Fatal("a failed correction released an incomplete request")
			}
		})
	}
}

func TestMeetingLongSpeechCheckpoints(t *testing.T) {
	s, x, p, events := liveSession(t)
	s.desk = &discussion{control: true, spokenListen: true, temporary: true}
	s.policy = "listen_only"
	s.deviceVAD = true
	c := &capture{epoch: 1, retainLead: true, deviceVAD: true}
	s.capture = c
	p.seg, p.frames = nil, make(chan []byte, 1300)
	frame := func(level uint16) {
		t.Helper()
		b := uplink(c.epoch, c.seq, c.ts, level)
		if level > 0 {
			b[2] |= 0x40
		}
		if err := s.receive(packet{websocket.BinaryMessage, b}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 24*50 && p.seg == nil; i++ {
		frame(2800)
	}
	if p.seg == nil || x.trigger != "continuation" || len(p.seg.pcm) != p.sent {
		t.Fatal("missing bounded correction block")
	}
	first := p.seg.last
	for i := 0; i < 35; i++ {
		frame(1990)
	}
	if c.ts != first+1+35*320 || len(c.buf) != 35*640 || len(x.live.pieces) != 1 {
		t.Fatal("overwrote the pending block or lost the microphone during finalization")
	}
	const text = "小婷，结束旁听。"
	if err := s.captionResult(&captionResult{turn: x.live, piece: p, final: true, text: text}); err != nil {
		t.Fatal(err)
	}
	end := (*events)[len(*events)-1]
	if s.policy != "listen_only" || s.reply != nil || s.speech != nil || end["type"] != "turn.committed" || end["trigger"] != "continuation" || end["last_speech_ts"] != float64(first) {
		t.Fatalf("checkpoint acted on incomplete speech or dropped the draft: %v", end)
	}
	// There is no second invitation in this passage, even if a cut lands
	// directly before a command.
	next := s.candidate()
	ctx, cancel := context.WithCancel(s.ctx)
	part := &captionPiece{frames: make(chan []byte, 64)}
	next.live = &captionTurn{ctx: ctx, stop: cancel, pieces: []*captionPiece{part}}
	for i := 0; i < 24; i++ {
		frame(0)
	}
	if part.seg == nil || part.seg.last != first+35*320 || part.sent != (35+24)*640 {
		t.Fatal("wrong tail timestamps")
	}
	for i := 0; i < 12; i++ {
		frame(0)
	}
	if c.paragraph == nil {
		t.Fatal("more silence released the last fragment before correction")
	}
	if err := s.captionResult(&captionResult{turn: next.live, piece: part, final: true, text: "小婷，你怎么看？"}); err != nil {
		t.Fatal(err)
	}
	if s.speech != nil || s.reply != nil || s.policy != "listen_only" {
		t.Fatal("tail fragment invited the assistant")
	}
	deskSay(t, s, "A", "小婷，结束旁听")
	if s.policy != "normal" || len(s.desk.notes) > 0 {
		t.Fatal("fresh turn after long speech did not exit cleanly")
	}
}

func TestLongRoomTextIsAvailableOnInvitation(t *testing.T) {
	s, req, _ := deskFixture(t, false)
	s.policy = "listen_only"
	s.desk.spokenListen, s.desk.temporary, s.desk.control = true, true, true
	s.capture.paragraph = &paragraph{}
	s.candidate().trigger = "continuation"
	deskSay(t, s, "A", "周六大家一起去森林公园野餐。")
	s.candidate().trigger = "continuation"
	deskSay(t, s, "A", "我会带上水果和两瓶矿泉水。")
	deskSay(t, s, "A", "最后在东门集合。")
	if s.capture.paragraph != nil || len(s.desk.notes) != 3 || s.reply != nil {
		t.Fatalf("incomplete meeting evidence: %d", len(s.desk.notes))
	}
	deskSay(t, s, "B", "小婷，帮我们总结一下。")
	select {
	case r := <-req:
		if r.Board || len(r.History) != 2 {
			t.Fatal("wrong summary scope")
		}
		for _, word := range []string{"森林公园", "矿泉水", "东门"} {
			if !strings.Contains(r.History[1].Content, word) {
				t.Errorf("lost %s", word)
			}
		}
	case <-time.After(time.Second):
		t.Fatal("invitation unanswered")
	}
}

func TestParagraphOnlyAnswersCompleteSameSpeakerQuestion(t *testing.T) {
	for _, tc := range []struct {
		tail, tag string
		answer    bool
	}{
		{"有什么建议？", "A", true},
		{"有什么建议？", "B", false},
		{"有什么建议？", "unknown", false},
		{"有什么建议？", "mixed", false},
		{"有什么□建议？", "A", false},
		{"嗯", "A", false},
	} {
		t.Run(tc.tag+tc.tail, func(t *testing.T) {
			s, req, _ := deskFixture(t, false)
			s.desk.control = true
			s.capture.paragraph = &paragraph{}
			for _, text := range []string{"明天准备和家人去散步。", "沿途还想逛逛小店。"} {
				s.candidate().trigger = "continuation"
				deskSay(t, s, "A", text)
				if s.reply != nil || s.capture.paragraph == nil || !strings.HasSuffix(s.capture.paragraph.text, text) {
					t.Fatal("lost text or replied before a real pause")
				}
			}
			deskSay(t, s, tc.tag, tc.tail)
			if s.capture.paragraph != nil || (s.reply != nil) != tc.answer {
				t.Fatalf("stale paragraph or wrong answer decision: pending=%v answered=%v", s.capture.paragraph != nil, s.reply != nil)
			}
			if !tc.answer {
				return
			}
			select {
			case r := <-req:
				if !s.reply.invited || r.Board || len(r.History) != 1 || r.History[0].Role != "system" || len(s.history) != 0 {
					t.Fatal("long question escaped public response path")
				}
			case <-time.After(time.Second):
				t.Fatal("no reply")
			}
		})
	}
}

func TestParagraphSoftCutAndReset(t *testing.T) {
	for _, kind := range []string{"input_audio.gap", "input_audio_mute.commit", "input_audio_buffer.clear"} {
		t.Run(kind, func(t *testing.T) {
			s, _, _, _ := liveSession(t)
			s.desk = &discussion{control: true}
			s.deviceVAD = true
			s.speech = nil
			c := &capture{epoch: 1, deviceVAD: true, buf: make([]byte, 15*32000), ts: 15 * 16000, voiced: 15 * 16000}
			s.capture = c
			c.buf[len(c.buf)-1] = 24
			if s.blockBoundary() {
				t.Fatal("split on a loud frame")
			}
			c.buf[len(c.buf)-1] = 0
			if !s.blockBoundary() {
				t.Fatal("missed low-energy soft boundary")
			}
			if err := s.closeBlock(); err != nil || !s.closingBlock() || c.paragraph == nil {
				t.Fatalf("could not checkpoint a fresh turn: %v", err)
			}
			x := s.speech
			if err := s.control(kind, fields{}); err != nil {
				t.Fatal(err)
			}
			if c.paragraph != nil || s.capture != nil || s.speech != nil || s.reply != nil || x.live.ctx.Err() == nil {
				t.Fatal("stale paragraph after reset")
			}
		})
	}
}

func TestUnknownSyllablesCannotNameTheAssistant(t *testing.T) {
	if normalized("你□好") == "你好" {
		t.Fatal("unknown syllables joined to form a greeting")
	}
	s, _, _ := deskFixture(t, false)
	s.desk.control, s.desk.spokenListen, s.desk.groups, s.desk.tags = true, true, true, false
	deskSay(t, s, "A", "小□婷，开始旁听。")
	if s.desk.temporary || s.desk.grouping() {
		t.Fatal("name crossed an unknown syllable")
	}
}

func TestDesktopContinuousSpeechDoesNotHangUp(t *testing.T) {
	for _, quietFrames := range []int{0, 23} {
		t.Run(fmt.Sprintf("quiet_at_limit_%d", quietFrames), func(t *testing.T) {
			s, x, p, events := liveSession(t)
			s.desk = &discussion{tags: true}
			s.deviceVAD = true
			c := &capture{epoch: 1, retainLead: true, deviceVAD: true}
			s.capture = c
			p.seg, p.frames = nil, make(chan []byte, 16)
			x.draft = "未完成的长句"
			send := func(voice bool) {
				t.Helper()
				b := uplink(c.epoch, c.seq, c.ts, 230)
				if voice {
					b[2] |= 0x40
				}
				if err := s.receive(packet{websocket.BinaryMessage, b}); err != nil {
					t.Fatalf("call closed at frame %d: %v", c.seq, err)
				}
				for len(p.frames) > 0 {
					<-p.frames
				}
			}
			const limit = maxInputBytes / uplinkBytes
			for i := 0; i < limit; i++ {
				send(i < limit-quietFrames)
			}
			if s.speech != x || p.sent != maxInputBytes {
				t.Fatal("rejected within the single-turn limit")
			}
			send(quietFrames == 0)
			if s.capture != c || s.speech != nil || x.live.ctx.Err() == nil || c.seq != limit+1 || c.ts != (limit+1)*320 {
				t.Fatal("did not cancel only the draft and consume the boundary packet")
			}
			if len(*events) != 2 || (*events)[0]["type"] != inputDelta || (*events)[0]["text"] != "" ||
				(*events)[1]["failure"] != "utterance_too_long" || (*events)[1]["fatal"] != false {
				t.Fatalf("expected a single retract and recoverable error: %v", *events)
			}
			if err := s.captionResult(&captionResult{turn: x.live, piece: p, final: true, text: "迟到的结果"}); err != nil {
				t.Fatal(err)
			}
			if quietFrames == 0 {
				for i := 0; i < limit+1; i++ {
					send(true)
				}
				for i := 0; i < 23; i++ {
					send(false)
				}
				if !c.discardSegment || s.speech != nil || len(c.buf) != 0 || len(*events) != 2 {
					t.Fatal("tail restarted ASR or retained rejected PCM")
				}
				send(false)
			}
			if c.discardSegment || c.silent != 0 || c.voiced != 0 || len(c.buf) != 0 || len(*events) != 2 {
				t.Fatal("did not recover on 480ms of actual silence")
			}
			for i := 0; i < 12; i++ {
				send(false)
			}
			send(true)
			if s.speech == nil || s.speech == x || len(c.buf) != leadBytes+uplinkBytes || c.voiced != 320 {
				t.Fatal("lost the next utterance or its fresh leading audio")
			}
		})
	}
}

func TestEarlyChangeConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, draft, checked string
		wantCheck, wantCut   bool
	}{
		{"misheard", "换场讲小", "换成讲小猫。", true, true},
		{"extended", "换场讲小", "换成讲小猫。", true, true},
		{"other target", "换场讲小猫", "换成讲小狗。", true, false},
		{"later correction", "换场讲小", "换成讲小猫。", true, false},
		{"later denial", "换场讲小", "换成讲小猫。", true, false},
		{"scene", "换场讲小", "换场讲小。", true, false},
		{"literal", "换场休息", "换成休息。", false, false},
		{"echo", "换场讲小猫", "换成讲小猫。", true, false},
		{"ambiguous in quotes", "“换场讲小猫”", "换成讲小猫。", false, false},
		{"polite", "情改成", "请改成讲历史。", true, true},
		{"topic", "我们换个话", "我们换个话题。", true, true},
		{"incomplete", "换", "换。", false, false},
		{"growth", "情改成", "请改成。", true, true},
		{"negative", "别改成", "请改成。", false, false},
		{"offtopic", "我想改成", "请改成。", false, false},
		{"different_verb", "情改成", "请改为。", true, false},
		{"busy", "情改成", "请改成。", true, true},
		{"different", "情改成", "我换了座位。", true, false},
		{"stale", "情改成", "请改成。", true, false},
		{"failure", "情改成", "", true, false},
		{"quoted", "他说情改成", "请改成。", false, false},
		{"listening", "情改成", "请改成。", false, false},
		{"ack", "没错", "没错。", false, false},
		{"ordinary", "周末天气", "周末天气。", false, false},
		{"decisive", "请改成", "请改成。", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checks atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				checks.Add(1)
				if tc.checked == "" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				fmt.Fprintf(w, `{"text":%q}`, tc.checked)
			}))
			defer server.Close()
			s, x, p, events := liveSession(t)
			s.desk = &discussion{}
			s.workspace, s.deviceVAD = true, true
			if tc.name == "listening" {
				s.policy = "listen_only"
			}
			s.live.CorrectURL = server.URL + "/v1/audio/transcriptions"
			r := &reply{ids: fields{"epoch": 1, "turn_id": "earlier"}, started: true, sentSamples: 48000, userFinal: true, stop: func() {}}
			s.reply, x.overlap = r, r
			if tc.name == "echo" {
				r.played, r.audioSamples, r.spoken = 1000, 24000, "他说换场讲小猫"
			}
			s.capture.buf = make([]byte, 32000)
			s.capture.voiced = 12000
			p.seg = nil
			repeat := func() {
				if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: tc.draft}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "growth" {
				if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: "情改"}); err != nil {
					t.Fatal(err)
				}
				if p.probed {
					t.Fatal("incomplete prefix consumed the single check")
				}
			}
			if tc.name == "busy" {
				s.previewSlots <- struct{}{}
				repeat()
				<-s.previewSlots
			}
			repeat()
			if tc.wantCheck {
				select {
				case u := <-s.updates:
					if tc.name == "stale" {
						s.reply = &reply{ids: fields{"epoch": 2}, started: true, sentSamples: 48000, stop: func() {}}
					}
					switch tc.name {
					case "extended":
						tc.draft = "换场讲小猫"
					case "later correction":
						tc.draft = "换场讲小狗"
					case "later denial":
						tc.draft = "换场讲小猫，不要讲了"
					}
					repeat()
					if err := s.apply(u); err != nil {
						t.Fatal(err)
					}
				case <-time.After(900 * time.Millisecond):
					if tc.name != "failure" {
						t.Fatal("no prompt check of ambiguous change")
					}
				}
			}
			if s.reply != nil {
				repeat()
			}
			if (checks.Load() == 1) != tc.wantCheck || checks.Load() > 1 {
				t.Fatalf("checks=%d", checks.Load())
			}
			if (s.reply == nil) != tc.wantCut {
				t.Fatalf("cut=%v", s.reply == nil)
			}
			if s.speech != x || x.draft != tc.draft || x.live.checking != nil {
				t.Fatal("floor evidence changed transcription or stopped input")
			}
			for _, e := range *events {
				if e["type"] == inputCompleted || e["type"] == "turn.committed" || e["type"] == "tool.started" {
					t.Fatal("early business event", e["type"])
				}
			}
		})
	}
}

func TestRedirectProbeWhileCaptureAdvances(t *testing.T) {
	s, x, p, _ := liveSession(t)
	s.deviceVAD, s.desk = true, &discussion{}
	s.capture = &capture{epoch: 1, deviceVAD: true, retainLead: true}
	feed := func(level uint16, count int) {
		c := s.capture
		for range count {
			packet := uplink(c.epoch, c.seq, c.ts, level)
			if level > 0 {
				packet[2] |= 0x40
			}
			if _, err := c.feed(packet); err != nil {
				t.Fatal(err)
			}
		}
	}
	feed(0, 20)
	feed(1234, 50)
	expected := bytes.Clone(s.capture.buf)
	if len(expected) != leadBytes+50*uplinkBytes {
		t.Fatal("unexpected prefix")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Error("missing probe PCM")
			w.WriteHeader(400)
			return
		}
		defer file.Close()
		got, err := io.ReadAll(file)
		if err != nil || len(got) != 44+len(expected) || !bytes.Equal(got[44:], expected) {
			t.Error("probe included a changed segment")
		}
		fmt.Fprint(w, `{"text":"请改成。"}`)
	}))
	defer server.Close()
	s.live.CorrectURL = server.URL + "/v1/audio/transcriptions"
	p.text, p.seg = "情改成", nil
	s.checkRedirect(x.live, p)
	feed(2222, 15)
	p.seg = s.capture.take()
	feed(0, 18)
	feed(3333, 65)
	select {
	case u := <-s.updates:
		if u.caption == nil || u.caption.probeFor != p.text {
			t.Fatal("missing check")
		}
		if err := s.apply(u); err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("probe stalled")
	}
}

func TestDesktopPlayoutHeadroom(t *testing.T) {
	desktop, normal := session{workspace: true}, session{}
	for _, tc := range []struct{ seq, wallMS int }{
		{0, 0}, {5, 100}, {6, 116}, {25, 420}, {26, 440}, {339, 6700}, {7500, 149920},
	} {
		if got := desktop.audioSchedule(tc.seq).Milliseconds(); got != int64(tc.wallMS) {
			t.Fatalf("Mac frame %d due at %dms, want %dms", tc.seq, got, tc.wallMS)
		}
		if normal.audioSchedule(tc.seq) != time.Duration(tc.seq)*20*time.Millisecond {
			t.Fatalf("non-desktop frame %d changed", tc.seq)
		}
	}
	// A measured 135.759 ms interpacket gap left frame 339 late by 116.606 ms.
	lost := desktop.audioSchedule(339) + 116606*time.Microsecond
	if lost >= desktop.audioSchedule(5)+339*20*time.Millisecond {
		t.Fatal("recorded stall exhausts Mac playout")
	}
}

// Leave the transmit schedule behind by 120 ms, but PCM by only 40 ms.
// Desktop lead may be spent once. The other transport has no advance.
func TestDesktopUsesPlaybackClockForExpiry(t *testing.T) {
	for _, tc := range []struct {
		workspace bool
		lateMS    int
		want      bool
	}{
		{true, 40, true}, {true, 135, false}, {false, 135, false},
	} {
		s := session{workspace: tc.workspace, updates: make(chan update, 4)}
		r := &reply{epoch: 1}
		const first = 30
		pcm := make([]byte, (first+3)*downlinkBytes)
		now := time.Now()
		ok := s.streamRange(context.Background(), r, model.Result{Audio: pcm}, first*downlinkBytes, len(pcm), now.Add(-time.Duration(first*20+tc.lateMS)*time.Millisecond))
		if ok != tc.want {
			t.Fatalf("desktop=%t late=%dms completed=%t", tc.workspace, tc.lateMS, ok)
		}
		if ok {
			if len(s.updates) != 3 || time.Since(now) < 16*time.Millisecond {
				t.Fatal("catch-up skipped or burst frames")
			}
		} else if u := <-s.updates; u.kind != "error" || u.fields["failure"] != "timeout" || len(s.updates) != 0 {
			t.Fatal("stale audio must expire")
		}
	}
}

func TestShortRedirectProbeRequiresFreshAudio(t *testing.T) {
	for _, tc := range []struct {
		key, prefix, check string
		probe, stop        bool
	}{
		{"start", "换", "换成讲。", true, true},
		{"grew before probe", "换", "换成讲。", true, true},
		{"unrelated growth", "换", "换成讲。", true, false},
		{"polite", "请", "请换一个。", true, true},
		{"uncertain", "情", "请改成。", true, true},
		{"ambiguous", "换", "换。", true, false},
		{"literal", "换", "换场休息。", true, false},
		{"denied", "换", "别换成讲。", true, false},
		{"withdrawn", "请", "请换一个，算了。", true, false},
		{"other target", "换", "请改成。", true, false},
		{"echo", "换", "换成讲。", true, false},
		{"ack", "没", "没错。", false, false},
		{"listen", "换", "换成讲。", false, false},
		{"no playback", "请", "请换一个。", false, false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			s, x, p, _ := liveSession(t)
			s.desk = &discussion{}
			s.workspace, s.deviceVAD = true, true
			if tc.key == "listen" {
				s.policy = "listen_only"
			}
			r := &reply{ids: fields{"epoch": 1}, started: true, sentSamples: 64000, userFinal: true, stop: func() {}}
			if tc.key == "echo" {
				r.played, r.audioSamples, r.spoken = 1000, 24000, "接下来换成讲"
			}
			if tc.key != "no playback" {
				s.reply, x.overlap = r, r
			}
			var checks atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				checks.Add(1)
				fmt.Fprintf(w, `{"text":%q}`, tc.check)
			}))
			defer server.Close()
			s.live.CorrectURL = server.URL + "/v1/audio/transcriptions"
			p.seg, p.frames = nil, make(chan []byte, 80)
			if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: tc.prefix}); err != nil {
				t.Fatal(err)
			}
			if p.probed {
				t.Fatal("one syllable triggered a decision without fresh audio")
			}
			for i := 1; i <= 41; i++ {
				s.capture.buf = append(s.capture.buf, make([]byte, uplinkBytes)...)
				s.capture.voiced = uint32(i * 320)
				if err := s.captionFrame(x, nil); err != nil {
					t.Fatal(err)
				}
				if i < 38 && p.probed {
					t.Fatal("too early")
				}
			}
			if p.probed != tc.probe {
				t.Fatalf("probed=%v", p.probed)
			}
			if tc.probe {
				select {
				case result := <-s.updates:
					if tc.key == "grew before probe" || tc.key == "unrelated growth" {
						tc.prefix = "换成讲小猫"
						if tc.key == "unrelated growth" {
							tc.prefix = "换班了"
						}
						if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: tc.prefix}); err != nil {
							t.Fatal(err)
						}
						if (s.reply == nil) != tc.stop {
							t.Fatal("newer draft must make the decision before the late probe")
						}
					}
					if err := s.apply(result); err != nil {
						t.Fatal(err)
					}
				case <-time.After(time.Second):
					t.Fatal("missing check")
				}
				if checks.Load() != 1 {
					t.Fatalf("checks=%d", checks.Load())
				}
			}
			if tc.stop != (s.reply == nil && x.overlap != nil) || s.speech != x || x.draft != tc.prefix {
				t.Fatal("premature cut or lost the utterance")
			}
		})
	}
}
