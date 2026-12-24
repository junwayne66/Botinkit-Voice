package session

import (
	"encoding/binary"
	"math"
	"slices"
)

// Compensate only an unusually quiet onset relative to the same short phrase.
// Keep the capture, timestamps and voiced-frame count unchanged.
func onsetCopy(p []byte) []byte {
	n := min(len(p)/uplinkBytes, 75)
	if n < 13 {
		return p
	}
	loud := make([]float64, n)
	start := -1
	for k := range loud {
		var energy float64
		for i := k * uplinkBytes; i < (k+1)*uplinkBytes; i += 2 {
			v := float64(int16(binary.LittleEndian.Uint16(p[i:])))
			energy += v * v
		}
		loud[k] = math.Sqrt(energy / 320)
		if start < 0 && loud[k] >= 500 {
			start = k
		}
	}
	if start < 0 || start+12 > n {
		return p
	}
	early := loud[start : start+8]
	slices.Sort(early)
	if slices.Max(loud[start+8:]) < 6*(early[3]+early[4])/2 {
		return p
	}
	end := 320 * (start + 12)
	var peak float64
	for i := 0; i < end; i++ {
		peak = max(peak, math.Abs(float64(int16(binary.LittleEndian.Uint16(p[i*2:])))))
	}
	out := slices.Clone(p)
	for i := 0; i < end; i++ {
		off := i * 2
		v := float64(int16(binary.LittleEndian.Uint16(p[off:])))
		gain := 1 + 2.5*min(1, float64(end-i)/1280)
		// Soft knee only when peaks would run out of headroom.
		y := v * gain
		if peak*gain > 30000 && math.Abs(y) > 24000 {
			y = math.Copysign(24000+8500*math.Tanh((math.Abs(y)-24000)/8500), y)
		}
		binary.LittleEndian.PutUint16(out[off:], uint16(int16(math.Round(y))))
	}
	return out
}
