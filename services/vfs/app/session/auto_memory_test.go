package session

import (
	"context"
	"encoding/json"
	"testing"
	"time"
	"vfs.local/memory"
	"vfs.local/server/app/model"
	"vfs.local/server/app/voiceprint"
)

type preferencePlan struct{ delayedLookup }

func (preferencePlan) Plan(_ context.Context, _ model.Request, _ model.Transcript, s model.Scope, _ model.Publish) (model.Plan, error) {
	return model.Plan{Answer: "我记住了，以后先列风险。", Memory: &memory.Choice{Kind: "preference", Topic: "报告"}}, nil
}
func (preferencePlan) Speak(context.Context, model.Request, model.Transcript, string, model.Publish) (model.Result, error) {
	return model.Result{Audio: make([]byte, 960)}, nil
}
func TestMemoryRequiresAttributedFinalAndNoTaskConfirmation(t *testing.T) {
	for _, mode := range []string{"normal", "guest", "weak part", "conflict", "read only", "invited", "listen only", "revoked", "mute during model", "superseded", "policy changed"} {
		t.Run(mode, func(t *testing.T) {
			profiles, _, feature := voiceRoom(t)
			manage := func(q voiceprint.Request) voiceprint.Response {
				raw, _ := json.Marshal(q)
				result, err := profiles.Manage(raw)
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			manage(voiceprint.Request{Op: "memory", ID: enrolledID, Consent: true})
			manage(voiceprint.Request{Op: "bind", ID: desktopID, Selection: []string{enrolledID}, Consent: true, UseMemory: true})
			room := profiles.Claim(desktopID)
			s, _, _ := deskFixture(t, false)
			s.workspace = true
			s.split = preferencePlan{}
			s.desk.timeline = true
			s.desk.members = room
			label := room.Match(feature, "", 2500, false, "", "turn")
			x := &speech{id: "turn", revision: 2, epoch: 1, personal: label.Personal}
			transcript := model.Transcript{Text: "以后报告先列风险。", Metrics: fields{"asr_correction": "accepted"}}
			switch mode {
			case "guest":
				x.personal = nil
			case "weak part":
				x.personal = room.Match(feature, "", 720, false, "", "turn").Personal
			case "conflict":
				transcript.Metrics["asr_correction"] = "conflict"
			case "read only":
				transcript.Metrics["asr_read_only"] = true
			case "listen only":
				s.policy = "listen_only"
			}
			ctx, r, err := s.startReply(x, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer r.stop()
			r.invited = mode == "invited"
			r.scope = s.scopeFor(r, &transcript)
			if mode == "revoked" {
				manage(voiceprint.Request{Op: "memory", ID: enrolledID})
			}
			go s.converse(ctx, r, model.Request{ID: x.id}, transcript)
			if r.scope.AutoMemory {
				select {
				case u := <-s.updates:
					if u.memoryCheck == nil {
						t.Fatalf("missing live policy check: %s", u.kind)
					}
					switch mode {
					case "mute during model":
						s.muted = true
					case "superseded":
						s.origin++
					case "policy changed":
						s.policy = "listen_only"
					}
					if err := s.apply(u); err != nil {
						t.Fatal(err)
					}
				case <-time.After(time.Second):
					t.Fatal("missing policy check")
				}
			}
			select {
			case u := <-s.updates:
				if u.kind != "response.output_audio_transcript.delta" || u.draft != nil || s.offer != nil {
					t.Fatalf("asked for a click: %+v", u)
				}
				if r.scope.AutoMemory && mode != "normal" && u.fields["delta"] == "我记住了，以后先列风险。" {
					t.Fatal("claimed memory after revocation")
				}
			case <-time.After(time.Second):
				t.Fatal("no speech")
			}
			items := manage(voiceprint.Request{Op: "memories", ID: enrolledID}).Memories
			if (len(items) == 1) != (mode == "normal") {
				t.Fatal("unexpected write", mode, len(items))
			}
		})
	}
}
