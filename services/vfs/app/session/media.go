package session

import "encoding/binary"

const (
	headerLen     = 16
	uplinkBytes   = 640              // 20 ms at 16 kHz
	downlinkBytes = 960              // 20 ms at 24 kHz
	leadBytes     = 12 * uplinkBytes // 240 ms of quiet onset, scoped to this capture
	maxInputBytes = 60 * 16000 * 2
	quietSamples  = 480 * 16 // 480 ms of observed silence
)

// invalid identifies a client protocol error safe to return on the wire.
type invalid string

func (e invalid) Error() string { return string(e) }

func frame(epoch uint16, seq int, pcm []byte, ms int64) []byte {
	b := make([]byte, headerLen+len(pcm))
	b[0] = 0x12
	if seq == 0 {
		b[2] = 1
	}
	if len(pcm) < downlinkBytes {
		b[2] |= 2
	}
	binary.LittleEndian.PutUint16(b[4:], epoch)
	binary.LittleEndian.PutUint16(b[6:], uint16(seq))
	binary.LittleEndian.PutUint32(b[8:], uint32(seq*480))
	binary.LittleEndian.PutUint32(b[12:], uint32(ms))
	copy(b[headerLen:], pcm)
	return b
}

type segment struct {
	pcm    []byte
	last   uint32
	voiced uint32
}

type capture struct {
	epoch, seq         uint16
	ts, silent, voiced uint32
	buf                []byte
	lead               []byte
	retainLead         bool
	deviceVAD          bool
	discardSegment     bool
	paragraph          *paragraph
	holdEnd            bool
}

func (c *capture) feed(b []byte) (*segment, error) {
	if len(b) < headerLen+2 || len(b) > headerLen+uplinkBytes || len(b)%2 != 0 {
		return nil, invalid("bad_frame")
	}
	allowed := byte(3)
	if c.deviceVAD {
		allowed |= 0x40
	}
	if b[0] != 0x11 || b[1] != 0 || b[2]&^allowed != 0 || b[3] != 0 || (len(b) < headerLen+uplinkBytes && b[2]&2 == 0) {
		return nil, invalid("bad_header")
	}

	seq := binary.LittleEndian.Uint16(b[6:])
	// Modular subtraction drops duplicates even across the 16-bit wrap.
	if binary.LittleEndian.Uint16(b[4:]) != c.epoch || seq-c.seq >= 1<<15 {
		return nil, nil
	}
	if seq != c.seq || binary.LittleEndian.Uint32(b[8:]) != c.ts {
		return nil, invalid("input_gap")
	}
	pcm := b[headerLen:]
	n := uint32(len(pcm) / 2)
	c.seq++
	c.ts += n

	// Only a negotiated client may supply the acoustic decision. Silence
	// still arrives as PCM and counts toward the bounded turn and follow-up timers.
	speaking := b[2]&0x40 != 0
	if !c.deviceVAD {
		var sum int64
		for i := 0; i < len(pcm); i += 2 {
			v := int64(int16(binary.LittleEndian.Uint16(pcm[i:])))
			sum += v * v
		}
		speaking = sum >= 500*500*int64(n)
	}
	if speaking {
		if len(c.buf) == 0 {
			// Include the quiet onset in ASR without granting it any voiced samples.
			c.buf, c.lead = c.lead, nil
		}
		c.voiced += n
		c.silent = 0
	} else if len(c.buf) > 0 || c.discardSegment {
		c.silent += n
	} else {
		if !c.retainLead {
			return nil, nil
		}
		if c.lead == nil {
			c.lead = make([]byte, 0, leadBytes)
		}
		if drop := len(c.lead) + len(pcm) - leadBytes; drop > 0 {
			c.lead = c.lead[:copy(c.lead, c.lead[drop:])]
		}
		c.lead = append(c.lead, pcm...)
		return nil, nil
	}
	// Count the crossing packet exactly once. Once rejected, a continuous
	// tail cannot start a new turn or grow the buffer before actual quiet.
	var err error
	if !c.discardSegment && len(c.buf)+len(pcm) > maxInputBytes {
		c.discardSegment = true
		err = invalid("utterance_too_long")
	}
	if c.discardSegment {
		c.buf, c.voiced = nil, 0
		if c.silent >= quietSamples {
			c.discardSegment, c.silent = false, 0
		}
		return nil, err
	}
	c.buf = append(c.buf, pcm...)
	if c.silent >= quietSamples && !c.holdEnd {
		return c.take(), nil
	}
	return nil, nil
}

func (c *capture) take() *segment {
	if len(c.buf) == 0 {
		c.lead = nil
		return nil
	}
	s := &segment{pcm: c.buf, last: c.ts - c.silent - 1, voiced: c.voiced}
	c.buf = nil
	c.silent = 0
	c.voiced = 0
	if c.discardSegment {
		c.discardSegment = false
		return nil
	}
	return s
}
