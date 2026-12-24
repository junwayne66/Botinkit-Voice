// Package vfs is a TLS-only vfs.v1 audio client for WebSocket call mode.
package vfs

import (
	"encoding/binary"
	"errors"
)

const (
	Up            byte = 0x11
	Down          byte = 0x12
	Start         byte = 1
	End           byte = 2
	Sentence      byte = 16
	UplinkBytes        = 640
	DownlinkBytes      = 960
)

var (
	ErrFrame        = errors.New("invalid vfs.v1 PCM frame")
	ErrGap          = errors.New("missing or discontinuous audio")
	ErrProtocol     = errors.New("unexpected vfs.v1 event or capabilities")
	ErrDisconnected = errors.New("VFS disconnected; open a new call")
	ErrCanceled     = errors.New("response canceled or incomplete")
	ErrTimeout      = errors.New("VFS handshake or heartbeat timed out")
)

// Frame.PCM is signed, little-endian, mono. TS counts samples, not bytes.
type Frame struct {
	Direction, Flags byte
	Epoch, Seq       uint16
	TS, CapMS        uint32
	PCM              []byte
}

func (f Frame) valid() bool {
	n, flags := UplinkBytes, Start|End
	switch f.Direction {
	case Up:
	case Down:
		n, flags = DownlinkBytes, flags|Sentence
	default:
		return false
	}
	return f.Flags & ^flags == 0 && len(f.PCM) > 0 && len(f.PCM)%2 == 0 &&
		(len(f.PCM) == n || (len(f.PCM) < n && f.Flags&End != 0))
}

func (f Frame) MarshalBinary() ([]byte, error) {
	if !f.valid() {
		return nil, ErrFrame
	}
	b := make([]byte, 16+len(f.PCM))
	b[0], b[2] = f.Direction, f.Flags
	binary.LittleEndian.PutUint16(b[4:], f.Epoch)
	binary.LittleEndian.PutUint16(b[6:], f.Seq)
	binary.LittleEndian.PutUint32(b[8:], f.TS)
	binary.LittleEndian.PutUint32(b[12:], f.CapMS)
	copy(b[16:], f.PCM)
	return b, nil
}

// ParseFrame returns a view of b. Keep b immutable while using the PCM.
func ParseFrame(b []byte) (Frame, error) {
	if len(b) < 16 || b[1] != 0 || b[3] != 0 {
		return Frame{}, ErrFrame
	}
	f := Frame{
		Direction: b[0], Flags: b[2], Epoch: binary.LittleEndian.Uint16(b[4:]),
		Seq: binary.LittleEndian.Uint16(b[6:]), TS: binary.LittleEndian.Uint32(b[8:]),
		CapMS: binary.LittleEndian.Uint32(b[12:]), PCM: b[16:],
	}
	if !f.valid() {
		return Frame{}, ErrFrame
	}
	return f, nil
}

type track struct {
	id, item  string
	epoch     uint16
	seq       uint16
	ts        uint32
	ended     bool
	generated bool
}

// Only contiguous samples may reach the sink. A sequence wrap is not a new track.
func (t *track) accept(f Frame) (bool, error) {
	if f.Direction != Down {
		return false, ErrFrame
	}
	if t == nil || t.generated || f.Epoch != t.epoch || f.Seq-t.seq >= 0x8000 {
		return false, nil
	}
	if f.Seq != t.seq || f.TS != t.ts || t.ended {
		return false, ErrGap
	}
	t.seq++
	t.ts += uint32(len(f.PCM) / 2)
	t.ended = f.Flags&End != 0
	return true, nil
}
