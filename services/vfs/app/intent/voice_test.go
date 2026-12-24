package intent

import (
	"strings"
	"testing"
)

func TestVoiceContract(t *testing.T) {
	const good = `{"eou_complete":true,"reply_decision":"REPLY","route_target":"CHITCHAT","device_action":{"command":null,"params":{}},"clarification":{"need_followup":false,"round":0,"missing_slots":[],"followup_tts":null},"extracted_slots":{},"memory_action":{"should_store":false,"trigger_compress":false},"keep_conversation_window":true}`
	if got, err := DecodeVoice(good); err != nil || got != VoiceTalk {
		t.Fatal(got, err)
	}
	for _, v := range []struct {
		from, to string
		want     VoiceDecision
	}{
		{"true", "false", VoiceWait},
		{"REPLY", "IGNORE", VoiceIgnore},
		{"REPLY", "SILENT_RECORD", VoicePrivate},
		{"CHITCHAT", "INFO_TOOL", VoiceUnsupported},
		{"CHITCHAT", "MEMORY_RAG", VoiceUnsupported},
		{"CHITCHAT", "CHITCHAT+TOOL", ""},
		{`"command":null`, `"command":"SET_VOLUME"`, ""},
		{"false", "true", ""}, {`"should_store":false`, `"should_store":true`, ""},
		{`"reply_decision"`, `"reply_decision":"IGNORE","reply_decision"`, ""},
		{`"eou_complete":true,`, "", ""}, {"eou_complete", "Eou_complete", ""},
		{`"params":{}`, `"params":{"volume":90}`, ""},
		{`"missing_slots":[]`, `"missing_slots":null`, ""},
		{`"keep_conversation_window":true`, `"next_mode":"NORMAL"`, ""},
		{`"keep_conversation_window":true`, `"keep_conversation_window":true,"next_mode":"NORMAL"`, ""},
	} {
		got, err := DecodeVoice(strings.Replace(good, v.from, v.to, 1))
		if got != v.want || (err == nil) != (v.want != "") {
			t.Fatalf("%s -> %s: %s %v", v.from, v.to, got, err)
		}
	}
}
