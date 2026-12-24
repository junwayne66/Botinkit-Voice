package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

type espControl struct {
	Type, Status, Code, Text, Purpose string
	Revision                          int
	Turn                              string `json:"turn_id"`
	Seq                               int    `json:"server_event_seq"`
	Base                              int    `json:"base_server_event_seq"`
	Trigger                           int    `json:"trigger_silence_ms"`
}

type espReplay struct {
	disconnect                                            bool
	last, base                                            int
	cursor, firstInput, firstNew, replaying, duplicateAck bool
	oldPCM, oldDelta, oldCreate                           []byte

	draft, turn, latest                 string
	revision, follows, commits, answers int
}

func (r *espReplay) uplink(t *testing.T, kind string, b []byte, resumed, ready bool) {
	t.Helper()
	if !resumed {
		return
	}
	if kind == "audio" {
		if !r.firstInput {
			if !ready || len(b) != 656 || b[2] != 1 || binary.LittleEndian.Uint16(b[4:]) != 1 || binary.LittleEndian.Uint16(b[6:]) != 0 || binary.LittleEndian.Uint32(b[8:]) != 0 {
				t.Fatal("wrong first resumed capture")
			}
			r.firstInput = true
		}
		return
	}
	var m struct {
		Type string
		Last int `json:"last_server_event_seq"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.Type == "session.resume" {
		if ready || r.cursor || r.last == 0 || m.Last != r.last {
			t.Fatal("wrong resume cursor")
		}
		r.cursor = true
		t.Logf("resume cursor=%d", m.Last)
	}
	if r.replaying && m.Type == "control.ack" {
		if m.Last != r.last {
			t.Fatal("old event rolled back cursor")
		}
		r.duplicateAck = true
	}
}

func (r *espReplay) event(t *testing.T, e espControl, b []byte, resumed bool) {
	t.Helper()
	if r.disconnect {
		if e.Seq > 0 {
			if e.Seq != r.last+1 {
				t.Fatalf("server seq %d after %d", e.Seq, r.last)
			}
			if resumed && !r.firstNew {
				if r.base == 0 || e.Seq != r.base+1 {
					t.Fatal("missing first event after snapshot")
				}
				r.firstNew = true
				t.Logf("resume snapshot=%d next=%d", r.base, e.Seq)
			}
			r.last = e.Seq
		}
		switch e.Type {
		case "session.snapshot":
			if !r.cursor || e.Base < r.last {
				t.Fatal("invalid snapshot base")
			}
			r.last, r.base = e.Base, e.Base
		case "session.ready":
			if r.base == 0 || e.Base != r.base {
				t.Fatal("ready before snapshot")
			}
		case "response.created":
			if !resumed {
				r.oldCreate = b
			}
		case "conversation.item.input_audio_transcription.delta":
			if !resumed && e.Text != "" {
				r.oldDelta = b
			}
		}
	}
	if r.draft == "" {
		return
	}
	switch e.Type {
	case "conversation.item.input_audio_transcription.delta", "conversation.item.input_audio_transcription.completed", "turn.committed", "response.created":
		if r.turn == "" {
			r.turn = e.Turn
		}
		if e.Turn == "" || e.Turn != r.turn || e.Revision < r.revision {
			t.Fatalf("draft turn or revision changed unexpectedly: %s rev=%d after %d", e.Type, e.Revision, r.revision)
		}
		r.revision = e.Revision
	}
	switch e.Type {
	case "conversation.item.input_audio_transcription.delta":
		r.latest = e.Text
	case "conversation.item.input_audio_transcription.completed":
		if r.follows != 1 || e.Text != r.draft {
			t.Fatalf("unexpected final %q", e.Text)
		}
	case "turn.committed":
		r.commits++
		if r.follows != 1 || r.commits != 1 {
			t.Fatal("early or duplicate commit")
		}
	case "response.created":
		if e.Purpose == "follow_up" {
			r.follows++
			if r.latest != "我想去" || e.Trigger != 5000 || r.commits != 0 || r.follows != 1 {
				t.Fatalf("unexpected prompt draft=%q trigger=%d", r.latest, e.Trigger)
			}
			t.Logf("follow_up after %d ms of silence revision=%d", e.Trigger, e.Revision)
		} else {
			if r.commits != 1 {
				t.Fatal("business reply to uncommitted input")
			}
			r.answers++
		}
	}
}

// Inject the original WSS payloads at the host receive boundary while the
// new response is active. The normal bridge checks every caption and render.
func (r *espReplay) replayOld(t *testing.T, step func(string, []byte)) {
	t.Helper()
	if r.oldCreate == nil || r.oldDelta == nil || r.oldPCM == nil {
		t.Fatal("missing original packets")
	}
	r.replaying = true
	step("text", r.oldCreate)
	r.replaying = false
	step("text", r.oldDelta)
	step("reject-audio", r.oldPCM)
}

func (r *espReplay) finish(t *testing.T, final int) {
	t.Helper()
	if r.disconnect {
		if !r.cursor || !r.firstInput || !r.firstNew || !r.duplicateAck {
			t.Fatal("incomplete resume replay")
		}
		t.Log("resumed epoch=1 seq=0 ts=0; stale control acknowledged, caption unchanged, old PCM rejected")
	}
	if r.draft != "" {
		if final != 1 || r.follows != 1 || r.commits != 1 || r.answers != 1 {
			t.Fatal("draft did not complete exactly once")
		}
		t.Logf("one turn, one follow-up, one commit, one reply, final revision=%d", r.revision)
	} else if final != 2 {
		t.Fatalf("expected two finals; got %d", final)
	}
}

func TestESP32HostDraft(t *testing.T) {
	host := os.Getenv("VFS_TEST_ESP32_HOST")
	if host == "" {
		t.Skip("set VFS_TEST_ESP32_HOST to the local C++ host_session test binary")
	}
	pieces := []string{"我想", "去", "北京，我还要", "去上海，怎么走？"}
	expected := strings.Join(pieces, "")
	var parses, answers atomic.Int32
	text := func(_ context.Context, id, _, input string) (string, error) {
		if strings.HasPrefix(id, "parse-") {
			parses.Add(1)
			var m struct{ Text string }
			if json.Unmarshal([]byte(input), &m) != nil || m.Text != expected {
				t.Errorf("unexpected parse input %q", m.Text)
			}
			return strings.NewReplacer(policyQuestion, expected, "[0,8]", fmt.Sprintf("[0,%d]", utf8.RuneCountInString(expected))).Replace(policyQuestionFrame), nil
		}
		answers.Add(1)
		if input != expected {
			t.Errorf("unexpected answer input %q", input)
		}
		return "这是合成测试回答。", nil
	}
	// The first pause permits continuation. The second input interrupts
	// the prompt and waits beyond the same deadline before finishing.
	pair := func(pauseFrames int) []byte {
		b := make([]byte, 640*(32+pauseFrames))
		for _, start := range []int{0, 640 * (16 + pauseFrames)} {
			for i := start + 1; i < start+640*16; i += 2 {
				b[i] = 25
			}
		}
		return b
	}
	runESPReplay(t, host, espZip(t, pieces), text, [2][]byte{pair(70), pair(280)}, espReplay{draft: expected})
	if parses.Load() != 1 || answers.Load() != 1 {
		t.Fatalf("parse=%d answer=%d", parses.Load(), answers.Load())
	}
}
