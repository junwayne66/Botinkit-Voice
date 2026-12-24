package model

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
)

func pcmFixture(values ...int16) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, values)
	return buf.Bytes()
}

func waveFixture(rate uint32, samples ...int16) []byte {
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	put := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }
	put(uint32(46 + 2*len(samples)))
	buf.WriteString("WAVEJUNK")
	put(uint32(1))
	buf.WriteString("x\x00fmt ")
	put(uint32(16))
	put([]uint16{1, 1})
	put([]uint32{rate, 2 * rate})
	put([]uint16{2, 16})
	buf.WriteString("data")
	put(uint32(len(samples) * 2))
	put(samples)
	return buf.Bytes()
}

func TestSpeechWAVRateConversion(t *testing.T) {
	// Golden vectors from audioop.ratecv(..., 2, 1, rate, 24000, None).
	src := []int16{0, 32767, -32768, -1, 1, -20000, 1234}
	for rate, want := range map[int][]int16{
		16000: {0, 21844, 10922, -32768, -10924, -1, 1, -13333, -12922, 1234},
		22050: {0, 30104, -22119, -7988, 0, -11875, -9118},
		24000: src,
		44100: {0, -22119, 0, -9118},
		48000: {0, -32768, 1, 1234},
	} {
		got, native, err := unpackWAV(context.Background(), waveFixture(uint32(rate), src...))
		if err != nil || native != rate || !bytes.Equal(got, pcmFixture(want...)) {
			t.Errorf("rate %d: native=%d pcm=%x err=%v", rate, native, got, err)
		}
	}
}

func TestRejectInvalidSpeechWAV(t *testing.T) {
	corrupt := func(offset int, b byte) []byte {
		wav := waveFixture(24000, -1, 2, 3)
		wav[offset] = b
		return wav
	}
	for name, wav := range map[string][]byte{
		"empty": nil, "header": corrupt(8, 'X'), "truncated": corrupt(4, 80),
		"chunk": corrupt(19, 0xff), "float": corrupt(30, 3), "stereo": corrupt(32, 2),
		"zero-rate": waveFixture(0, 1), "bits": corrupt(44, 8),
		"odd-pcm": corrupt(50, 5), "short-data": corrupt(50, 8), "missing-data": corrupt(46, 'x'),
		"silent": waveFixture(24000, 0, 0), "empty-data": waveFixture(16000),
		"silent-after-conversion": waveFixture(48000, 0, 1, 0),
	} {
		if _, _, err := unpackWAV(context.Background(), wav); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
}
