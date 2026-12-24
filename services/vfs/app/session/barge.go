package session

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A short acknowledgement is only such when it exhausts the entire utterance.
var acknowledgement = regexp.MustCompile("^(嗯|唔|呃|啊|哦|噢|哼|哎|对的|对|是的|是|没错|没问题|好吧|好的|好|行|确实|明白了|知道了|咳嗽|咳)+$")

func (r *reply) audible() bool {
	return r != nil && (r.started || r.played > 0) && r.sentSamples > r.position*24
}

// One 20 ms threshold crossing may be a click. The retained onset is excluded.
const minFloorSamples = 2 * 320

func (s *session) takesFloor(r *reply, text, clean string, voiced uint32, final bool) bool {
	if voiced < minFloorSamples || strings.IndexFunc(clean, func(c rune) bool { return unicode.IsLetter(c) || unicode.IsNumber(c) }) < 0 {
		return false
	}
	_, size := utf8.DecodeRuneInString(clean)
	single := size == len(clean)
	// A truncated acknowledgement (没…错, 嗯，没…错) needs the full ASR.
	if !final && (single || strings.HasSuffix(clean, "没") && acknowledgement.MatchString(strings.TrimSuffix(clean, "没"))) {
		return false
	}
	// Project only an estimated prefix onto the client's playback clock. Never
	// use the unsent tail, infer a speaker, or promote this estimate to history.
	var prefix string
	if r != nil && r.audioSamples > 0 && r.played > 0 {
		words := []rune(r.spoken)
		n := int64(len(words)) * min(r.audioSamples, r.played*24) / r.audioSamples
		prefix = string(words[:n])
		if !single && strings.Contains(normalized(prefix), clean) {
			return false
		}
	}
	return !acknowledgement.MatchString(clean)
}

func (s *session) yieldPlayback(r *reply) error {
	if r == nil || r != s.reply {
		return nil
	}
	if s.snapshots {
		if err := s.emit("barge_in.decision", r.with(fields{"action": "stop", "reason": "confirmed", "confirm_server_ms": nowMS()})); err != nil {
			return err
		}
	}
	return s.cancel()
}
func policyCommand(clean string) (string, bool) {
	switch clean {
	case "只听", "只听不说", "只听不插话", "先听我说", "先听我讲完", "请只听不插话", "不要插话":
		return "listen_only", false
	case "可以说了", "现在可以回答了", "可以回答了", "解除只听", "恢复回答":
		return "normal", false
	case "停止", "停", "停下", "停一下", "先停一下", "请停一下", "请先停一下", "别说了", "别说话", "打住":
		return "", true
	}
	return "", false
}
