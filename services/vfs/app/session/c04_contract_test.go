package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"vfs.local/server/app/access"
)

// The host substitutes a trusted change feed. The registry and reply lifecycle
// are real. The session owner must cancel before accepting late model updates.
func TestC04SessionRevokeDuringReply(t *testing.T) {
	var suite struct {
		Replay struct {
			Call   string
			Scope  access.Scope
			Change struct {
				Version                     int64 `json:"scope_version"`
				Subject, Workspace, Purpose string
			}
		}
	}
	data, err := os.ReadFile("../../../../contracts/v1/cases/C04.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &suite); err != nil {
		t.Fatal(err)
	}
	f := suite.Replay
	reg := access.NewRegistry()
	if err := reg.Bind(f.Call, f.Scope); err != nil {
		t.Fatal(err)
	}
	view, err := reg.Resolve(f.Call, "task.read")
	if err != nil {
		t.Fatal(err)
	}
	s, speech, _, events := liveSession(t)
	ctx, old, err := s.startReply(speech, nil)
	if err != nil {
		t.Fatal(err)
	}
	if view.Subject != f.Change.Subject || view.Workspace != f.Change.Workspace || view.Purpose != f.Change.Purpose {
		t.Fatal("change is outside fixture scope")
	}
	for range 2 {
		if reg.Revoke(f.Call, f.Change.Version) {
			if err := s.cancel(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !errors.Is(view.Require("task.read"), access.ErrDenied) || ctx.Err() != context.Canceled ||
		len(*events) != 3 || (*events)[1]["type"] != "output_audio_buffer.clear" || (*events)[2]["status"] != "cancelled" {
		t.Fatal("old grant or reply survived", *events)
	}
	_, current, err := s.startReply(speech, nil)
	if err != nil {
		t.Fatal(err)
	}
	count := len(*events)
	for _, u := range []update{
		{owner: old, kind: "response.output_audio_transcript.delta", fields: fields{"delta": "late"}},
		{owner: old, audio: make([]byte, headerLen+960)},
		{owner: old, kind: "response.done", fields: fields{"status": "completed"}},
	} {
		if err := s.apply(u); err != nil {
			t.Fatal(err)
		}
	}
	if s.reply != current || len(*events) != count {
		t.Fatal("stale private output reached new reply")
	}
}
