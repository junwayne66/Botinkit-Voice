package session

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"testing"
)

func gold(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../../../../sdks/protocol/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestGoldenAudio(t *testing.T) {
	for i, name := range []string{"downlink.bin", "tail.bin"} {
		want := gold(t, name)
		if !bytes.Equal(frame(1, i, want[16:], 1000), want) {
			t.Fatal(name)
		}
	}
	in := gold(t, "uplink.bin")
	c := capture{}
	for i := 0; i < 2; i++ {
		if seg, err := c.feed(in); err != nil || seg != nil || c.ts != 320 {
			t.Fatalf("duplicate = %v, ts %d", err, c.ts)
		}
	}
	in[6] = 2
	if _, err := c.feed(in); err != invalid("input_gap") {
		t.Fatal(err)
	}
}

func uplink(epoch, seq uint16, ts uint32, level uint16) []byte {
	b := make([]byte, 656)
	b[0] = 17
	binary.LittleEndian.PutUint16(b[4:], epoch)
	binary.LittleEndian.PutUint16(b[6:], seq)
	binary.LittleEndian.PutUint32(b[8:], ts)
	for i := 16; i < len(b); i += 2 {
		binary.LittleEndian.PutUint16(b[i:], level)
	}
	return b
}

func TestCaptureBoundaries(t *testing.T) {
	c := capture{epoch: 7, seq: math.MaxUint16, ts: math.MaxUint32 - 319}
	if seg, err := c.feed(uplink(7, c.seq, c.ts, 499)); seg != nil || err != nil || len(c.buf) != 0 || c.ts != 0 || c.seq != 0 {
		t.Fatal("quiet lead or clock wrap", err)
	}
	if _, err := c.feed(uplink(6, 0, 0, 1000)); err != nil || c.ts != 0 {
		t.Fatal("other epoch")
	}
	if _, err := c.feed(uplink(7, 0, 0, 500)); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 24; i++ {
		seg, err := c.feed(uplink(7, c.seq, c.ts, 0))
		if err != nil || (seg != nil) != (i == 24) {
			t.Fatalf("end at silence frame %d: %v", i, err)
		}
		if seg != nil && (seg.last != 319 || len(seg.pcm) != 25*640) {
			t.Fatal("bad last speech or silence")
		}
	}
	if c.take() != nil {
		t.Fatal("segment was already consumed")
	}
	tail := uplink(7, c.seq, c.ts, 0x8000)[:18]
	tail[2] = 2
	if _, err := c.feed(tail); err != nil || len(c.buf) != 2 {
		t.Fatal("valid short packet", err)
	}
	c.buf = make([]byte, 60*32000)
	if _, err := c.feed(uplink(7, c.seq, c.ts, 500)); err != invalid("utterance_too_long") {
		t.Fatal(err)
	}
}

func TestBadMedia(t *testing.T) {
	for _, n := range []int{0, 16, 17, 19, 657, 658} {
		c := capture{}
		if _, err := c.feed(make([]byte, n)); err != invalid("bad_frame") {
			t.Fatal(n, err)
		}
	}
	for index, value := range map[int]byte{0: 18, 1: 1, 2: 4, 3: 1} {
		in := uplink(0, 0, 0, 1000)
		in[index] = value
		c := capture{}
		if _, err := c.feed(in); err != invalid("bad_header") {
			t.Fatal(index, err)
		}
	}
	c := capture{}
	if _, err := c.feed(uplink(0, 0, 0, 999)[:20]); err != invalid("bad_header") {
		t.Fatal(err)
	}
	if _, err := c.feed(uplink(0, 0, 1, 999)); err != invalid("input_gap") {
		t.Fatal(err)
	}
}
