package session

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/model"
)

func TestDMASpeakerWindow(t *testing.T) {
	for _, test := range []string{"progress", "cancel", "stalled", "legacy", "refill"} {
		t.Run(test, func(t *testing.T) {
			s := newSession(context.Background(), nil, func(int, []byte) error { return nil })
			defer s.stop()
			ctx, r, err := s.startReply(&speech{id: "t", revision: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				s.streamFrom(ctx, r, model.Result{Audio: make([]byte, downlinkBytes*24)}, 0, time.Now())
			}()
			next := func(timeout time.Duration) update {
				t.Helper()
				select {
				case u := <-s.updates:
					return u
				case <-time.After(timeout):
					t.Fatal("no stream progress")
				}
				return update{}
			}
			receive := func() {
				t.Helper()
				u := next(time.Second)
				if len(u.audio) != 976 || s.apply(u) != nil {
					t.Fatal("media expected", u.kind)
				}
			}
			ack := func(seq, pos, item string) {
				t.Helper()
				m := r.with(fields{"method": "dma_lower_bound", "position_ms": json.Number(pos), "played_ms": json.Number(pos), "ack_seq": json.Number(seq)})
				m["epoch"] = json.Number("1")
				if item != "" {
					m["item_id"] = item
				}
				if err := s.playbackProgress(m, false); err != nil {
					t.Fatal(err)
				}
			}
			receive()
			receive()
			if test != "legacy" {
				ack("1", "40", "")
			}
			for i := 2; i < 12; i++ {
				receive()
			}
			if test != "legacy" {
				ack("2", "240", "previous-item")
				ack("3", "260", "")
				select {
				case u := <-s.updates:
					t.Fatalf("sent beyond 10 frames without valid DMA progress: %s (%d bytes)", u.kind, len(u.audio))
				case <-time.After(160 * time.Millisecond):
				}
				switch test {
				case "cancel":
					if err := s.cancel(); err != nil {
						t.Fatal(err)
					}
					select {
					case <-done:
					case <-time.After(250 * time.Millisecond):
						t.Fatal("cancel blocked by DMA wait")
					}
					return
				case "stalled":
					if u := next(3 * time.Second); u.kind != "error" || u.fields["stage"] != "media" {
						t.Fatal("unbounded or silent pause", u.kind)
					}
					return
				}
				ack("4", "240", "")
			}
			var first time.Time
			for i := 12; i < 24; i++ {
				receive()
				if i == 12 {
					first = time.Now()
				}
				if i == 21 && test != "legacy" {
					ack("5", "400", "")
				}
			}
			if test == "refill" {
				d := time.Since(first)
				if d < 115*time.Millisecond || d >= 202*time.Millisecond {
					t.Fatalf("late credit should rebuild the buffer at a bounded pace, got %v over 11 intervals", d)
				}
			}
			if next(time.Second).kind != "metrics.turn" || next(time.Second).kind != "response.done" {
				t.Fatal("unfinished output")
			}
			<-done
		})
	}
}

// A stop can race the worker's terminal update even though audio.done and
// pending are delivered in order on the session loop.
func TestDMAShortTail(t *testing.T) {
	for _, first := range []string{"device", "worker"} {
		t.Run(first, func(t *testing.T) {
			var done, conflicts, audio int
			s := newSession(context.Background(), nil, func(kind int, b []byte) error {
				if kind == websocket.BinaryMessage {
					if audio == 1 && (binary.LittleEndian.Uint32(b[8:]) != 480 || binary.LittleEndian.Uint32(b[12:]) != 9001 || b[2]&2 == 0) {
						t.Fatal("tail clock or flag")
					}
					audio++
					return nil
				}
				var event fields
				if err := json.Unmarshal(b, &event); err != nil {
					return err
				}
				if event["type"] == "response.done" && event["status"] == "completed" {
					done++
				}
				if event["code"] == "ack_conflict" && event["fatal"] == false {
					conflicts++
				}
				return nil
			})
			defer s.stop()
			_, r, err := s.startReply(&speech{id: "short", revision: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			for seq, n := range []int{480, 37} {
				if err = s.apply(update{owner: r, audio: frame(r.epoch, seq, make([]byte, 2*n), 9000+int64(seq))}); err != nil {
					t.Fatal(err)
				}
			}
			report := func(seq, pos string, final bool) {
				t.Helper()
				m := r.with(fields{"method": "dma_lower_bound", "position_ms": json.Number(pos), "played_ms": json.Number(pos), "ack_seq": json.Number(seq), "reason": "done"})
				m["epoch"] = json.Number("1")
				if err := s.playbackProgress(m, final); err != nil {
					t.Fatal(err)
				}
			}
			report("1", "20", false)
			if len(r.dmaProgress) != 1 || <-r.dmaProgress != 20 {
				t.Fatal("missing progress")
			}
			report("2", "19", false)
			report("3", "23", false)
			report("1", "21", false)
			report("4", "21", true)
			if len(r.dmaProgress) != 0 || conflicts != 1 || done != 0 || r.played != 20 || s.reply != r {
				t.Fatal("invalid progress advanced the tail")
			}
			if err = s.apply(update{owner: r, kind: "metrics.turn", pending: &playback{samples: 517}}); err != nil {
				t.Fatal(err)
			}
			terminal := update{owner: r, kind: "response.done", fields: fields{"status": "completed"}}
			if first == "worker" {
				if err = s.apply(terminal); err != nil {
					t.Fatal(err)
				}
			}
			report("5", "20", true)
			if s.reply != r {
				t.Fatal("accepted an incomplete stop")
			}
			report("6", "21", true)
			if first == "device" {
				if err = s.apply(terminal); err != nil {
					t.Fatal(err)
				}
			}
			report("6", "21", true)
			if s.reply != nil || audio != 2 || done != 1 {
				t.Fatal("terminal order", audio, done)
			}
		})
	}
}

// A delayed worker must not reanimate a cancelled generation or fail its successor.
func TestDMASupersededUpdates(t *testing.T) {
	var writes int
	s := newSession(context.Background(), nil, func(int, []byte) error { writes++; return nil })
	defer s.stop()
	ctx, old, err := s.startReply(&speech{id: "old", revision: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	go s.streamFrom(ctx, old, model.Result{Audio: make([]byte, downlinkBytes)}, 0, time.Now().Add(-150*time.Millisecond))
	var expired update
	select {
	case expired = <-s.updates:
		if expired.kind != "error" || expired.fields["stage"] != "media" || expired.fields["code"] != "stage_failed" || expired.fields["failure"] != "timeout" {
			t.Fatal(expired.kind, expired.fields)
		}
	case <-time.After(time.Second):
		t.Fatal("stale media not reported")
	}
	if err = s.cancel(); err != nil {
		t.Fatal(err)
	}
	_, next, err := s.startReply(&speech{id: "new", revision: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mark := writes
	for _, delayed := range []update{expired, {owner: old, audio: frame(old.epoch, 0, make([]byte, downlinkBytes), 55)}, {owner: old, kind: "metrics.turn", pending: &playback{samples: 480}}} {
		if err = s.apply(delayed); err != nil {
			t.Fatal(err)
		}
	}
	if s.reply != next || writes != mark || next.pending != nil || next.sentSamples != 0 {
		t.Fatal("old worker disturbed current reply")
	}
}
