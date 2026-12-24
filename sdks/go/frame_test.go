package vfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"testing"
)

func vector(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("../protocol/" + name + ".bin")
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func TestPortableVectors(t *testing.T) {
	for _, v := range []struct {
		name             string
		direction, flags byte
		epoch, seq       uint16
		ts               uint32
		n                int
	}{
		{"uplink", Up, Start, 0, 0, 0, 320},
		{"downlink", Down, Start, 1, 0, 0, 480},
		{"tail", Down, End, 1, 1, 480, 64},
	} {
		t.Run(v.name, func(t *testing.T) {
			p := vector(t, v.name)
			f, err := ParseFrame(p)
			if err != nil || f.Direction != v.direction || f.Flags != v.flags || f.Epoch != v.epoch || f.Seq != v.seq || f.TS != v.ts || f.CapMS != 1000 || len(f.PCM) != 2*v.n {
				t.Fatalf("header mismatch %v", err)
			}
			for i := 0; i < v.n; i++ {
				if int16(binary.LittleEndian.Uint16(f.PCM[2*i:])) != int16(i-v.n/2) {
					t.Fatalf("PCM at %d", i)
				}
			}
			again, err := f.MarshalBinary()
			if err != nil || !bytes.Equal(again, p) {
				t.Fatal("round trip failed")
			}
		})
	}
}

func TestHeaderErrors(t *testing.T) {
	p := vector(t, "uplink")
	for _, mutate := range []func([]byte) []byte{
		func(b []byte) []byte { return b[:15] },
		func(b []byte) []byte { b[1] = 1; return b },
		func(b []byte) []byte { b[2] = 8; return b },
		func(b []byte) []byte { b[3] = 1; return b },
		func(b []byte) []byte { return b[:18] },
		func(b []byte) []byte { b[2] = End; return b[:17] },
		func(b []byte) []byte { return append(b, 0, 0) },
	} {
		if _, err := ParseFrame(mutate(bytes.Clone(p))); !errors.Is(err, ErrFrame) {
			t.Fatal("accepted malformed PCM")
		}
	}
}

func TestMediaFenceAndWrap(t *testing.T) {
	d, _ := ParseFrame(vector(t, "downlink"))
	tr := &track{epoch: 2}
	if ok, _ := tr.accept(d); ok {
		t.Fatal("accepted previous epoch")
	}
	d.Epoch = 2
	if ok, err := tr.accept(d); !ok || err != nil {
		t.Fatal("first frame")
	}
	if ok, err := tr.accept(d); ok || err != nil {
		t.Fatal("duplicate")
	}
	d.Seq = 2
	if _, err := tr.accept(d); !errors.Is(err, ErrGap) {
		t.Fatal("seq gap")
	}
	d.Seq = 1
	if _, err := tr.accept(d); !errors.Is(err, ErrGap) {
		t.Fatal("sample gap")
	}
	tr.seq, tr.ts = 65535, ^uint32(479)
	d.Seq, d.TS, d.Flags = tr.seq, tr.ts, 0
	if ok, err := tr.accept(d); !ok || err != nil || tr.seq != 0 || tr.ts != 0 {
		t.Fatal("wrap")
	}
}

func TestClearAndStaleReply(t *testing.T) {
	out := new(recording)
	s := &call{wire: &wire{session: "test", conversation: "cv"}, out: out, started: true}
	epoch := uint16(1)
	e := event{Type: "response.created", Response: "r", Item: "i", Epoch: &epoch}
	d, _ := ParseFrame(vector(t, "downlink"))
	if err := s.control(e); err != nil {
		t.Fatal(err)
	}
	if err := s.audio(d); err != nil {
		t.Fatal(err)
	}
	if out.Len() == 0 {
		t.Fatal("missing PCM")
	}
	clear := event{Type: "output_audio_buffer.clear", Response: "r", Epoch: &epoch}
	for _, ev := range []event{clear, clear, e} {
		if err := s.control(ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.audio(d); err != nil || out.Len() != 0 {
		t.Fatal("late media after clear")
	}
	two := uint16(2)
	if err := s.control(event{Type: "response.created", Response: "next", Item: "i2", Epoch: &two}); err != nil {
		t.Fatal(err)
	}
	if err := s.control(clear); err != nil || s.track == nil || s.track.id != "next" {
		t.Fatal("stale clear stopped new response")
	}
}

func TestDoneStillAllowsOutputFlush(t *testing.T) {
	for _, action := range []string{"remote clear", "local interrupt"} {
		t.Run(action, func(t *testing.T) {
			out := new(recording)
			s := &call{wire: &wire{session: "sid", conversation: "cv"}, out: out, started: true}
			epoch := uint16(1)
			e := event{Type: "response.created", Response: "r", Item: "i", Epoch: &epoch}
			if err := s.control(e); err != nil {
				t.Fatal(err)
			}
			frame, _ := ParseFrame(vector(t, "downlink"))
			if err := s.audio(frame); err != nil {
				t.Fatal(err)
			}
			e.Type, e.Status = "response.done", "completed"
			if err := s.control(e); err != nil {
				t.Fatal(err)
			}
			tail, _ := ParseFrame(vector(t, "tail"))
			if err := s.audio(tail); err != nil || out.Len() != DownlinkBytes {
				t.Fatal("accepted data after done or dropped pending samples early")
			}
			if action == "remote clear" {
				e.Type = "output_audio_buffer.clear"
				if err := s.control(e); err != nil {
					t.Fatal(err)
				}
			} else if err := s.command(Interrupt); err != nil {
				t.Fatal(err)
			}
			if out.Len() != 0 {
				t.Fatal("pending output survived clear after done")
			}
		})
	}
}
