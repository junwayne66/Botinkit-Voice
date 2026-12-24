package model

import (
	"context"
	"encoding/binary"
)

const maxWAV = 8 << 20

func inputWAV(pcm []byte) []byte {
	wav := make([]byte, 44+len(pcm))
	le := binary.LittleEndian
	copy(wav, "RIFF")
	le.PutUint32(wav[4:], uint32(len(wav)-8))
	copy(wav[8:], "WAVEfmt ")
	le.PutUint32(wav[16:], 16)
	le.PutUint16(wav[20:], 1)
	le.PutUint16(wav[22:], 1)
	le.PutUint32(wav[24:], 16000)
	le.PutUint32(wav[28:], 32000)
	le.PutUint16(wav[32:], 2)
	le.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	le.PutUint32(wav[40:], uint32(len(pcm)))
	copy(wav[44:], pcm)
	return wav
}

func unpackWAV(ctx context.Context, wav []byte) ([]byte, int, error) {
	le := binary.LittleEndian
	if len(wav) < 12 || string(wav[:4]) != "RIFF" || le.Uint32(wav[4:]) != uint32(len(wav)-8) || string(wav[8:12]) != "WAVE" {
		return nil, 0, fail("tts", "invalid_wav")
	}
	var rate uint32
	for b := wav[12:]; len(b) >= 8; {
		n := int64(le.Uint32(b[4:]))
		if n+n%2 > int64(len(b)-8) {
			return nil, 0, fail("tts", "truncated_wav")
		}
		part := b[8 : 8+n]
		switch string(b[:4]) {
		case "fmt ":
			if n < 16 || le.Uint16(part[2:]) != 1 || le.Uint16(part[12:]) != 2 || le.Uint16(part[14:]) != 16 {
				return nil, 0, fail("tts", "format")
			}
			// Python 3.12 wave also accepts WAVE_FORMAT_EXTENSIBLE with PCM subtype.
			format := le.Uint16(part)
			extended := format == 0xfffe && n >= 40 && le.Uint16(part[16:]) >= 22 &&
				string(part[24:40]) == "\x01\x00\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71"
			rate = le.Uint32(part[4:])
			if (format != 1 && !extended) || rate == 0 || uint64(rate)*2 != uint64(le.Uint32(part[8:])) {
				return nil, 0, fail("tts", "format")
			}
		case "data":
			if rate == 0 || n == 0 || n%2 != 0 {
				return nil, 0, fail("tts", "not_audio")
			}
			audio, err := resample(ctx, part, int64(rate))
			return audio, int(rate), err
		}
		b = b[8+n+n%2:]
	}
	return nil, 0, fail("tts", "missing_audio")
}

// Match audioop.ratecv: interpolate only between available samples, truncate
// the signed 32-bit intermediate, then take its high 16 bits.
func resample(ctx context.Context, pcm []byte, rate int64) ([]byte, error) {
	const target = 24000
	count := (int64(len(pcm)/2)-1)*target/rate + 1
	// Bound expansion independently of a provider's claimed input rate.
	if count*2 > 3*maxWAV {
		return nil, fail("tts", "oversize")
	}
	out := pcm
	if rate != target {
		out = make([]byte, 2*count)
	}
	le := binary.LittleEndian
	var audible bool
	for i := int64(0); i < count; i++ {
		if i%4096 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		index, fraction := 2*(i*rate/target), i*rate%target
		value := int64(int16(le.Uint16(pcm[index:])))
		if fraction != 0 {
			next := int64(int16(le.Uint16(pcm[index+2:])))
			value = ((value*(target-fraction) + next*fraction) << 16) / target >> 16
		}
		if rate != target {
			le.PutUint16(out[i*2:], uint16(value))
		}
		audible = audible || value != 0
	}
	if !audible {
		return nil, fail("tts", "not_audio")
	}
	return out, nil
}
