package vfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
)

var ErrWAV = errors.New("expected a nonempty PCM16 mono 16 kHz WAV up to 60 seconds")

func readWAV(r io.Reader) ([]byte, error) {
	const maxPCM = 60 * 16000 * 2
	b, err := io.ReadAll(io.LimitReader(r, maxPCM+65537))
	if err != nil || len(b) > maxPCM+65536 || len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" || binary.LittleEndian.Uint32(b[4:]) != uint32(len(b)-8) {
		return nil, ErrWAV
	}
	var formatted bool
	for b = b[12:]; len(b) >= 8; {
		n := int64(binary.LittleEndian.Uint32(b[4:]))
		if n+n%2 > int64(len(b)-8) {
			return nil, ErrWAV
		}
		switch string(b[:4]) {
		case "fmt ":
			le := binary.LittleEndian
			formatted = n >= 16 && le.Uint16(b[8:]) == 1 && le.Uint16(b[10:]) == 1 &&
				le.Uint32(b[12:]) == 16000 && le.Uint32(b[16:]) == 32000 &&
				le.Uint16(b[20:]) == 2 && le.Uint16(b[22:]) == 16
			if !formatted {
				return nil, ErrWAV
			}
		case "data":
			if !formatted || n == 0 || n > maxPCM || n%2 != 0 {
				return nil, ErrWAV
			}
			return b[8 : 8+n], nil
		}
		b = b[8+n+n%2:]
	}
	return nil, ErrWAV
}

type recording struct{ bytes.Buffer }

func (r *recording) WritePCM(p []byte) error {
	if r.Len()+len(p) > 60*24000*2 {
		return errors.New("file response exceeds 60 seconds")
	}
	_, err := r.Write(p)
	return err
}
func (r *recording) Stop() { r.Reset() }

// Smoke sends one finite 16 kHz WAV at real-time cadence. It produces a
// 24 kHz WAV only after the matching response.done completed event.
func Smoke(ctx context.Context, c Config, input io.Reader, output io.Writer) error {
	return smoke(ctx, c.dial, input, output, c.OnInputSnapshot)
}

func smoke(ctx context.Context, dial dialFunc, input io.Reader, output io.Writer, onInputSnapshot func(InputSnapshot)) error {
	pcm, err := readWAV(input)
	if err != nil {
		return err
	}
	var result recording
	if err = run(ctx, dial, nil, pcm, &result, nil, onInputSnapshot); err != nil {
		return err
	}
	n := uint32(result.Len())
	var header [44]byte
	copy(header[:], "RIFF")
	binary.LittleEndian.PutUint32(header[4:], 36+n)
	copy(header[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(header[16:], 16)
	binary.LittleEndian.PutUint16(header[20:], 1)
	binary.LittleEndian.PutUint16(header[22:], 1)
	binary.LittleEndian.PutUint32(header[24:], 24000)
	binary.LittleEndian.PutUint32(header[28:], 48000)
	binary.LittleEndian.PutUint16(header[32:], 2)
	binary.LittleEndian.PutUint16(header[34:], 16)
	copy(header[36:], "data")
	binary.LittleEndian.PutUint32(header[40:], n)
	if _, err := output.Write(header[:]); err != nil {
		return err
	}
	_, err = result.WriteTo(output)
	return err
}
