package intent

import (
	"strings"
	"unicode/utf8"
)

// VoiceDecision is the only projection available to the speech-only profile.
// It confers neither permission to record nor a command, notification or tool.
type VoiceDecision string

const (
	VoiceWait        VoiceDecision = "wait"
	VoiceIgnore      VoiceDecision = "ignore"
	VoicePrivate     VoiceDecision = "record_denied"
	VoiceUnsupported VoiceDecision = "unavailable_domain"
	VoiceTalk        VoiceDecision = "chat"
)

type voiceEnvelope struct {
	Complete bool    `json:"eou_complete"`
	Reply    string  `json:"reply_decision"`
	Target   *string `json:"route_target"`
	Device   struct {
		Command *string  `json:"command"`
		Params  struct{} `json:"params"`
	} `json:"device_action"`
	Clarification struct {
		Need    bool     `json:"need_followup"`
		Round   int      `json:"round"`
		Missing []string `json:"missing_slots"`
		Text    *string  `json:"followup_tts"`
	} `json:"clarification"`
	Slots  struct{} `json:"extracted_slots"`
	Memory struct {
		Store    bool `json:"should_store"`
		Compress bool `json:"trigger_compress"`
	} `json:"memory_action"`
	Keep bool `json:"keep_conversation_window"`
}

// DecodeVoice accepts a deliberately restricted subset of the device schema.
// All required fields are present exactly once. The speech path has no slots
// or control output, even when a model requests them.
func DecodeVoice(body string) (VoiceDecision, error) {
	var x voiceEnvelope
	if len(body) > maxPayloadBytes || !utf8.ValidString(body) || !decodeObject(strings.TrimSpace(body), &x) {
		return "", ErrUnavailable
	}
	switch x.Reply {
	case "REPLY", "IGNORE", "SILENT_RECORD":
	default:
		return "", ErrUnavailable
	}
	if !x.Complete {
		return VoiceWait, nil
	}
	switch x.Reply {
	case "IGNORE":
		return VoiceIgnore, nil
	case "SILENT_RECORD":
		return VoicePrivate, nil
	}
	if x.Target == nil {
		return VoiceUnsupported, nil
	}
	switch *x.Target {
	case "CHITCHAT":
	case "CLOUD_DEVICE_CTRL", "TRANSLATION", "MEMORY_RAG", "INFO_TOOL":
		return VoiceUnsupported, nil
	default:
		return "", ErrUnavailable
	}
	c := x.Clarification
	if x.Device.Command != nil || x.Memory.Store || x.Memory.Compress || c.Need || c.Round != 0 || len(c.Missing) > 0 || c.Text != nil {
		return "", ErrUnavailable
	}
	return VoiceTalk, nil
}
