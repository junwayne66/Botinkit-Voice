package session

import (
	"context"
	"testing"
)

func TestDeviceVADNegotiationAndLead(t *testing.T) {
	legacy := capture{}
	frame := uplink(0, 0, 0, 10)
	frame[2] |= 0x40
	if _, err := legacy.feed(frame); err == nil {
		t.Fatal("unnegotiated flag")
	}
	c := capture{deviceVAD: true, retainLead: true}
	for n := 0; n < 40; n++ {
		// A loud non-speech prefix and tail, with a quiet model-positive center.
		b := uplink(0, uint16(n), uint32(n*320), 1000)
		if n >= 14 && n < 16 {
			b = uplink(0, uint16(n), uint32(n*320), 100)
			b[2] |= 0x40
		}
		got, err := c.feed(b)
		if err != nil {
			t.Fatal(err)
		}
		if n < 39 && got != nil {
			t.Fatal("early end")
		}
		if n == 39 && (got == nil || got.voiced != 640 || len(got.pcm) != 38*640) {
			t.Fatal("missing lead or wrong boundary")
		}
	}
}

type desktopFixture struct{ splitFixture }

func (desktopFixture) DesktopVoices() []string { return []string{"alloy", "Tingting"} }

func TestVoiceSelectedAtReplyBoundary(t *testing.T) {
	p := desktopFixture{scripted("第一题", "第二题")}
	p.rolling = 1400
	h := openCall(t, p, "")
	h.snapshots("rolling")
	h.submit(1)
	h.final(1, "第一题", 1)
	r := h.output()
	h.command("output_audio.voice", fields{"voice": "Tingting"})
	h.ack()
	if got := (<-p.replies).Voice; got != "alloy" {
		t.Fatal(got)
	}
	h.stopPlayback(r, "done", 1, 20, 20)
	h.submit(2)
	h.final(2, "第二题", 1)
	r = h.output()
	if got := (<-p.replies).Voice; got != "Tingting" {
		t.Fatal(got)
	}
	h.stopPlayback(r, "done", 1, 20, 20)
	h.end()
}

func TestUnadvertisedVoiceCannotSelectRenderer(t *testing.T) {
	p := desktopFixture{scripted()}

	s := newSession(context.Background(), p, func(int, []byte) error { return nil })
	defer s.stop()
	s.cid = "test"
	if err := s.control("output_audio.voice", fields{"voice": "unknown"}); err == nil {
		t.Fatal("unadvertised renderer")
	}
}

func TestDesktopFloorRequiresSpeechAndNewInformation(t *testing.T) {
	for _, tc := range []struct {
		text     string
		wantStop bool
	}{
		{"没错", false}, {"嗯", false}, {"咳咳", false}, {"背景音", false},
		{"小刺猬爬上山", false}, {"嗯，不过明天我没空", true},
		{"其实我更喜欢小猫", true}, {"我说的是前天", true}, {"为什么呢", true},
	} {
		t.Run(tc.text, func(t *testing.T) {
			s, x, p, events := liveSession(t)
			s.deviceVAD = true
			r := &reply{ids: fields{"epoch": 1}, started: true, spoken: "小刺猬爬上山以后，碰到了一颗星星", sentSamples: 73000, audioSamples: 120000, played: 3000, position: 3000, stop: func() {}}
			s.reply, x.overlap = r, r
			if err := s.captionResult(&captionResult{turn: x.live, piece: p, text: tc.text}); err != nil {
				t.Fatal(err)
			}
			if (s.reply != r) != tc.wantStop || s.capture == nil {
				t.Fatalf("stop or microphone mismatch: %v", *events)
			}
			n := 0
			for _, e := range *events {
				switch e["type"] {
				case "barge_in.decision":
					if e["action"] != "stop" {
						t.Fatal("unexpected gain change", e)
					}
					n++
				case "turn.committed", "response.created":
					t.Fatal("partial committed", e)
				}
			}
			if (n == 1) != tc.wantStop || n > 1 {
				t.Fatalf("stop count %d", n)
			}
		})
	}
}
