package session

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAlignedSourceText(t *testing.T) {
	full := "我建议周一。 我支持周二！"
	rows := []sourceSpan{{text: "我建议周一"}, {text: "我支持周二"}}
	if !alignText(rows, full) || rows[0].text != "我建议周一。 " || rows[1].text != "我支持周二！" {
		t.Fatalf("text alignment %+v", rows)
	}
	for _, wrong := range []string{"不建议周一。我支持周二！", "我建议周一。他要改周二！", "我支持周二。我建议周一。"} {
		if alignText(rows, wrong) {
			t.Fatal("text disagreement named")
		}
	}
}

func TestTimelineProbeAlignment(t *testing.T) {
	for _, mode := range []string{"ordered", "conflict", "withdraw", "late", "invitation", "boundary", "partial", "local_mix"} {
		t.Run(mode, func(t *testing.T) {
			s, x, p, log := liveSession(t)
			s.desk = &discussion{tags: true, timeline: true, keepNotes: true, scope: 2}
			p.scope = 2
			s.policy = "listen_only"
			// Real captures include the quiet tail for ASR, but a speaker
			// request ends at the last voiced sample.
			capture := capture{buf: make([]byte, 80000+quietSamples*2), ts: 40000 + quietSamples, silent: quietSamples, voiced: 36000}
			p.seg = capture.take()
			p.text = "我建议周一。我支持周二。"
			if mode == "invitation" {
				p.text = "小婷，你来总结。"
			}
			p.final = true
			s.capture.ts = capture.ts
			expected := []string{"我建议周一", "我支持周二"}
			if mode == "conflict" {
				expected[1] = "我支持周三"
			}
			if mode == "invitation" {
				expected = []string{"小婷", "你来总结"}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				f, h, e := r.FormFile("file")
				if e != nil {
					t.Error(e)
					return
				}
				defer f.Close()
				i := 0
				if h.Size == 48044 {
					i = 1
				} else if h.Size != 32044 {
					t.Errorf("wrong crop %v", h.Size)
				}
				fmt.Fprintf(w, "{\"text\":%q}", expected[i])
			}))
			defer srv.Close()
			s.live.CorrectURL = srv.URL + "/v1/audio/transcriptions"
			probe := func(idx, scope, start, end int, who string) {
				num := func(i int) json.Number { return json.Number(fmt.Sprint(i)) }
				if err := s.speakerLabel(fields{"piece": num(1), "input_epoch": num(1), "turn_id": x.id, "speaker_scope": num(scope), "speaker": who,
					"first_ts": num(0), "last_ts": num(39999), "span_index": num(idx), "span_count": num(2), "start": num(start), "end": num(end)}); err != nil {
					t.Fatal(err)
				}
			}
			probe(0, 1, 0, 16000, "C")
			probe(1, 2, 16000, 40000, "D")
			if len(p.spans) > 0 || p.tag != "" {
				t.Fatal("wrong generation or out of order")
			}
			probe(0, 2, 0, 16000, "A")
			probe(0, 2, 0, 16000, "D")
			probe(1, 2, 15680, 40000, "C")
			if len(p.spans) != 1 || p.tag != "" {
				t.Fatal("overlap or replay")
			}
			if mode == "partial" {
				p.end = time.Now().Add(-4 * time.Second)
				if turnTag(x.live) != "mixed" {
					t.Fatal("incomplete timeline can act as one speaker")
				}
				if err := s.awaitSpeaker(x, "小婷，你来总结。", "accepted"); err != nil {
					t.Fatal(err)
				}
				if s.reply != nil || len(s.desk.notes) != 0 || s.speech != nil {
					t.Fatal("partial timeline invited a reply")
				}
				return
			}
			second := "B"
			if mode == "local_mix" {
				second = "mixed"
			}
			probe(1, 2, 16000, 40000, second)
			if p.tag != "mixed" {
				t.Fatal("speaker splice")
			}
			if err := s.awaitSpeaker(x, p.text, "accepted"); err != nil {
				t.Fatal(err)
			}
			var result *captionResult
			select {
			case u := <-s.updates:
				result = u.caption
			case <-time.After(2 * time.Second):
				t.Fatal("alignment stalled")
			}
			switch mode {
			case "withdraw":
				if err := s.withdrawDiscussion(); err != nil {
					t.Fatal(err)
				}
			case "late":
				x.revision++
			case "boundary":
				s.desk.rotateScope()
			}
			if err := s.captionResult(result); err != nil {
				t.Fatal(err)
			}
			if s.reply != nil || s.policy != "listen_only" {
				t.Fatal("joined instructions from different speakers")
			}
			n := 0
			for _, m := range *log {
				if m["type"] != inputCompleted {
					continue
				}
				n++
				rows, _ := m["speaker_spans"].([]any)
				if mode == "ordered" || mode == "invitation" || mode == "local_mix" {
					if len(rows) != 2 || rows[0].(map[string]any)["speaker"] != "A" || rows[1].(map[string]any)["speaker"] != second {
						t.Fatalf("lost spans %v", m)
					}
				} else if len(rows) > 0 {
					t.Fatal("disagreed/stale words got a name")
				}
			}
			if mode == "local_mix" && (n != 1 || len(s.desk.notes) != 1 || s.desk.notes[0].Speaker != "A") {
				t.Fatal("lost the clean speaker or admitted a mixed remark")
			}
			if mode == "ordered" && (n != 1 || len(s.desk.notes) != 2 || s.desk.notes[0].Speaker != "A" || s.desk.notes[1].Speaker != "B") {
				t.Fatalf("wrong notes %v events=%d", s.desk.notes, n)
			}
			if (mode == "late" || mode == "withdraw" || mode == "boundary" || mode == "conflict") && len(s.desk.notes) > 0 {
				t.Fatal("retained invalid spans")
			}
		})
	}
}

func TestTimelineCanceledOnFreshInput(t *testing.T) {
	s, x, _, _ := liveSession(t)
	ctx, stop := context.WithCancel(x.live.ctx)
	x.live.align = &alignmentJob{stop: stop}
	// A new piece invalidates the completed speaker wait before accepting frames.
	if err := s.captionFrame(x, nil); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil || x.live.align != nil {
		t.Fatal("stale alignment still active")
	}
}
