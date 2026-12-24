package intent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type c03Fixture struct {
	Valid   []json.RawMessage
	Invalid []json.RawMessage
	Records map[string]int `json:"intent_records"`
}

func readC03(t *testing.T) (c03Fixture, IntentInput) {
	t.Helper()
	data, err := os.ReadFile("../../../../contracts/v1/cases/C03.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture c03Fixture
	var input IntentInput
	unmarshal(t, data, &fixture)
	unmarshal(t, fixture.record("intent_input"), &input)
	return fixture, input
}

func (f c03Fixture) record(name string) json.RawMessage {
	return f.Valid[f.Records[name]]
}

func unmarshal(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatal(err)
	}
}

func parserFor(key Key) Parser {
	return Parser{
		CurrentKey: func() Key { return key },
		Now:        func() time.Time { return key.Deadline.Add(-time.Second) },
	}
}

func TestC03CompoundCorrection(t *testing.T) {
	fixture, input := readC03(t)
	var want Restrictions
	unmarshal(t, fixture.record("restrictions"), &want)
	limits := Inspect(input)
	if !reflect.DeepEqual(limits, want) {
		t.Fatalf("Inspect = %+v, want %+v", limits, want)
	}

	parser := parserFor(input.Key)
	calls := 0
	parser.Model = func(ctx context.Context, request ModelInput) (string, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok || request.Text != input.Text ||
			!reflect.DeepEqual(request.Restrictions, want.Restrictions) {
			return "", errors.New("callback lost the deadline, text or restrictions")
		}
		return string(fixture.record("candidate")), nil
	}
	frame, err := parser.Parse(context.Background(), input, limits)
	if err != nil || calls != 1 || !sameKey(frame.Key, input.Key) {
		t.Fatalf("Parse = %+v, %v with %d calls", frame, err, calls)
	}
	var expected IntentFrame
	unmarshal(t, fixture.record("candidate"), &expected)
	if !reflect.DeepEqual(frame.Segments, expected.Segments) {
		t.Fatalf("correction frame = %+v, want %+v", frame.Segments, expected.Segments)
	}
	if !reflect.DeepEqual(limits, want) {
		t.Fatal("Parse changed registered restrictions")
	}
}

func TestLocalRulesAndEvidence(t *testing.T) {
	_, input := readC03(t)
	input.Permission.Permitted = false
	parser := parserFor(input.Key)
	parser.Model = func(context.Context, ModelInput) (string, error) {
		panic("local rules called the model")
	}
	for _, tc := range []struct {
		name, text, kind, purpose, force string
		span                             Span
	}{
		{"listen", "  你先听。", "control.listen", "speech", "request", Span{2, 5}},
		{"wait", "等一下，我想想。", "control.wait", "speech", "request", Span{0, 3}},
		{"stop", "停一下", "control.stop", "playback", "request", Span{0, 3}},
		{"resume", "可以回答了", "control.resume", "", "request", Span{0, 5}},
		{"hold", "先别发", "task.hold", "dispatch", "prohibition", Span{0, 3}},
		{"memory", "别记这一条", "memory.restrict", "memory.write", "prohibition", Span{0, 5}},
		{"quoted invite", "她问我“你怎么看”", "chat.quote", "", "quotation", Span{0, 9}},
		{"unmarked quote", "他说，先别发。", "chat.quote", "", "quotation", Span{0, 2}},
		{"quoted prohibition", "「先别发」", "chat.quote", "", "quotation", Span{0, 5}},
		{"listen conflict", "你怎么看，先别回答", "invite.once", "speech", "request", Span{0, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input.Text = tc.text
			limits := Inspect(input)
			if tc.purpose == "" {
				if len(limits.Restrictions) != 0 {
					t.Fatalf("unexpected restriction: %+v", limits)
				}
			} else if len(limits.Restrictions) != 1 || limits.Restrictions[0].Purpose != tc.purpose {
				t.Fatalf("restrictions = %+v, want %s", limits, tc.purpose)
			}
			frame, err := parser.Parse(context.Background(), input, limits)
			if err != nil {
				t.Fatal(err)
			}
			first := frame.Segments[0]
			evidence := first.Acts[0].Evidence[0]
			if first.Force != tc.force || first.Acts[0].Kind != tc.kind || evidence.Span != tc.span ||
				evidence.Text != string([]rune(tc.text)[tc.span[0]:tc.span[1]]) {
				t.Fatalf("unexpected local segment: %+v", first)
			}
			if tc.name == "listen conflict" && first.Acts[0].Status != "ambiguous" {
				t.Fatal("the conflicting invite was resolved")
			}
		})
	}
}

func TestLocalListenAgreements(t *testing.T) {
	_, input := readC03(t)
	input.Permission.Permitted = false
	parser := parserFor(input.Key)
	for _, tc := range []struct {
		name    string
		text    string
		kinds   []string
		links   []Link
		release string
	}{
		{
			name: "conditional invitation", text: "你先听，等我问你怎么看再说",
			kinds: []string{"control.listen", "invite.once"}, links: []Link{{}, {Kind: "requires", Target: "a1"}},
		},
		{
			name: "strict listen", text: "我说恢复对话前，任何问题都先别答",
			kinds: []string{"control.listen", "control.restrict"}, release: "恢复对话",
		},
		{
			name: "summary before delivery", text: "你先听，等我说完总结，摘要发我之前先给我看",
			kinds: []string{"control.listen", "content.summarize", "content.preview"},
			links: []Link{{}, {Kind: "requires", Target: "a1"}, {Kind: "refers_to", Target: "a2"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input.Text = tc.text
			frame, err := parser.Parse(context.Background(), input, Inspect(input))
			if err != nil || len(frame.Segments) != len(tc.kinds) {
				t.Fatalf("frame = %+v, err = %v", frame, err)
			}
			for i, seg := range frame.Segments {
				act := seg.Acts[0]
				evidence := act.Evidence[0]
				if act.Kind != tc.kinds[i] || act.Status != "resolved" || evidence.Span != seg.Span ||
					evidence.Text != string([]rune(tc.text)[seg.Span[0]:seg.Span[1]]) {
					t.Fatalf("segment %d = %+v", i, seg)
				}
				if len(tc.links) != 0 && tc.links[i].Kind != "" &&
					(len(act.Links) != 1 || act.Links[0] != tc.links[i]) {
					t.Fatalf("segment %d links = %+v", i, act.Links)
				}
			}
			if tc.release != "" {
				slots := frame.Segments[0].Acts[0].Slots
				if len(slots) != 1 || slots[0].Name != "resume_text" || slots[0].Value == nil || *slots[0].Value != tc.release {
					t.Fatalf("release slots = %+v", slots)
				}
			}
			input.Disputed = []Span{frame.Segments[0].Span}
			if _, ok := LocalFrame(input); ok {
				t.Fatal("disputed evidence produced a local agreement")
			}
			input.Disputed = nil
		})
	}
}

func TestParseAdmission(t *testing.T) {
	fixture, original := readC03(t)
	for _, tc := range []struct {
		name string
		edit func(*IntentInput, *Restrictions, *Key)
		want error
	}{
		{"denied", func(i *IntentInput, _ *Restrictions, _ *Key) { unmarshal(t, fixture.record("denied_input"), i) }, ErrNotPermitted},
		{"unrelated purpose", func(i *IntentInput, _ *Restrictions, _ *Key) { i.Permission.Purpose = "model.answer" }, ErrNotPermitted},
		{"stale scope", func(i *IntentInput, r *Restrictions, k *Key) {
			unmarshal(t, fixture.record("intent_input_stale_scope"), i)
			unmarshal(t, fixture.record("restrictions_stale_scope"), r)
			*k = i.Key
		}, ErrStale},
		{"old generation", func(_ *IntentInput, _ *Restrictions, k *Key) { k.ConnectionGeneration++ }, ErrStale},
		{"other conversation", func(_ *IntentInput, _ *Restrictions, k *Key) { k.ConversationID = "c2" }, ErrStale},
		{"wrong restriction key", func(_ *IntentInput, r *Restrictions, _ *Key) { r.Key.Revision++ }, ErrStale},
		{"omitted restriction", func(_ *IntentInput, r *Restrictions, _ *Key) { r.Restrictions = nil }, ErrStale},
		{"unknown source", func(i *IntentInput, r *Restrictions, _ *Key) {
			i.Source = "unknown"
			*r = Inspect(*i)
		}, ErrNotPermitted},
		{"egress prohibition", func(i *IntentInput, r *Restrictions, _ *Key) {
			i.Text = "先别发给模型，再解释原因"
			*r = Inspect(*i)
		}, ErrNotPermitted},
		{"negated command", func(i *IntentInput, r *Restrictions, _ *Key) {
			i.Text, i.Permission.Permitted = "不是先听", false
			*r = Inspect(*i)
		}, ErrNotPermitted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := original
			limits, current := Inspect(input), input.Key
			tc.edit(&input, &limits, &current)
			parser := parserFor(current)
			parser.Model = func(context.Context, ModelInput) (string, error) {
				panic("a blocked request called the model")
			}
			if _, err := parser.Parse(context.Background(), input, limits); err != tc.want {
				t.Fatalf("Parse error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestC03ParseFailuresAndValidation(t *testing.T) {
	fixture, input := readC03(t)
	var compact bytes.Buffer
	if err := json.Compact(&compact, fixture.record("candidate")); err != nil {
		t.Fatal(err)
	}
	valid := compact.String()
	mutate := func(old, new string) string {
		t.Helper()
		if !strings.Contains(valid, old) {
			t.Fatal("missing mutation pattern", old)
		}
		return strings.Replace(valid, old, new, 1)
	}
	var approval string
	for _, invalid := range fixture.Invalid {
		if bytes.Contains(invalid, []byte(`"approval_ref": "model-made"`)) {
			approval = string(invalid)
		}
	}
	if approval == "" {
		t.Fatal("missing C03 approval fixture")
	}
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"timeout envelope", string(fixture.record("parse_timeout")), ErrTimeout},
		{"unavailable envelope", string(fixture.record("parse_unavailable")), ErrUnavailable},
		{"failure envelope", string(fixture.record("parse_invalid_output")), ErrInvalidOutput},
		{"markdown", "```json\n" + valid + "\n```", ErrInvalidOutput},
		{"extra object", valid + "{}", ErrInvalidOutput},
		{"oversize", strings.Repeat(" ", maxPayloadBytes) + valid, ErrInvalidOutput},
		{"excess depth", strings.Repeat("[", maxJSONDepth+1) + valid + strings.Repeat("]", maxJSONDepth+1), ErrInvalidOutput},
		{"approval", approval, ErrInvalidOutput},
		{"unknown key", mutate(`"segments":`, `"key":{},"segments":`), ErrInvalidOutput},
		{"exact field casing", mutate(`"segments":`, `"Segments":`), ErrInvalidOutput},
		{"duplicate field", mutate(`"id":"a1"`, `"id":"a1","id":"a1"`), ErrInvalidOutput},
		{"span arity", mutate(`[2,4]`, `[2,4,4]`), ErrInvalidOutput},
		{"missing value", mutate(`"value":"三点",`, ""), ErrInvalidOutput},
		{"evidence outside segment", mutate(`"span":[2,4],"text":"三点"`, `"span":[6,8],"text":"四点"`), ErrInvalidOutput},
		{"wrong original text", mutate(`"text":"三点"`, `"text":"四点"`), ErrInvalidOutput},
		{"evidence outside transcript", mutate(`"span":[2,4],"text":"三点"`, `"span":[2,40],"text":"三点"`), ErrInvalidOutput},
		{"duplicate ID", mutate(`"id":"a2"`, `"id":"a1"`), ErrInvalidOutput},
		{"invisible version", mutate(`"target_ref":"P7@2.time"`, `"target_ref":"P7@3.time"`), ErrInvalidOutput},
		{"dangling link", mutate(`"target":"P7@2.time"`, `"target":"a99"`), ErrInvalidOutput},
		{"illegal relation", mutate(`"kind":"negates"`, `"kind":"grants"`), ErrInvalidOutput},
		{"pretend positive", mutate(`"force":"prohibition"`, `"force":"request"`), ErrInvalidOutput},
		{"unsupported failure reason", `{"kind":"ParseFailure","reason":"stale"}`, ErrInvalidOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parser := parserFor(input.Key)
			calls := 0
			limits := Inspect(input)
			parser.Model = func(context.Context, ModelInput) (string, error) {
				calls++
				return tc.body, nil
			}
			frame, err := parser.Parse(context.Background(), input, limits)
			if err != tc.want || calls != 1 || len(frame.Segments) != 0 || !reflect.DeepEqual(limits, Inspect(input)) {
				t.Fatalf("frame %+v, error %v, %d calls, restrictions %+v", frame, err, calls, limits)
			}
		})
	}
}

func TestParseCancellationAndCurrentKey(t *testing.T) {
	fixture, input := readC03(t)
	limits := Inspect(input)
	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		parser := parserFor(input.Key)
		parser.Model = func(context.Context, ModelInput) (string, error) { panic("canceled call started") }
		if _, err := parser.Parse(ctx, input, limits); err != ErrCanceled {
			t.Fatal(err)
		}
	})
	t.Run("canceled with late output", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		parser := parserFor(input.Key)
		started, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		parser.Model = func(context.Context, ModelInput) (string, error) {
			close(started)
			<-release
			return string(fixture.record("candidate")), nil
		}
		go func() {
			<-started
			cancel()
		}()
		if _, err := parser.Parse(ctx, input, limits); err != ErrCanceled {
			t.Fatal(err)
		}
	})
	t.Run("deadline with blocked callback", func(t *testing.T) {
		parser := parserFor(input.Key)
		parser.Now = func() time.Time { return input.Key.Deadline.Add(-100 * time.Millisecond) }
		release := make(chan struct{})
		defer close(release)
		parser.Model = func(context.Context, ModelInput) (string, error) {
			<-release
			return string(fixture.record("candidate")), nil
		}
		if _, err := parser.Parse(context.Background(), input, limits); err != ErrTimeout {
			t.Fatal(err)
		}
	})
	t.Run("advance while callback is running", func(t *testing.T) {
		parser := parserFor(input.Key)
		var late atomic.Bool
		parser.Now = func() time.Time {
			if late.Load() {
				return input.Key.Deadline
			}
			return input.Key.Deadline.Add(-time.Second)
		}
		parser.Model = func(context.Context, ModelInput) (string, error) {
			late.Store(true)
			return string(fixture.record("candidate")), nil
		}
		if _, err := parser.Parse(context.Background(), input, limits); err != ErrTimeout {
			t.Fatal(err)
		}
	})
	t.Run("session key changed while callback is running", func(t *testing.T) {
		parser := parserFor(input.Key)
		var changed atomic.Bool
		parser.CurrentKey = func() Key {
			key := input.Key
			if changed.Load() {
				key.PolicyVersion++
			}
			return key
		}
		parser.Model = func(context.Context, ModelInput) (string, error) {
			changed.Store(true)
			return string(fixture.record("candidate")), nil
		}
		if _, err := parser.Parse(context.Background(), input, limits); err != ErrStale {
			t.Fatal(err)
		}
	})
}

func TestModelResolutionKeepsUncertainty(t *testing.T) {
	fixture, original := readC03(t)
	for _, tc := range []struct {
		name       string
		edit       func(*IntentInput, *IntentFrame)
		wantStatus string
	}{
		{"unavailable capability", func(i *IntentInput, _ *IntentFrame) { i.Capabilities = []string{} }, "oos"},
		{"bare replacement time", func(_ *IntentInput, frame *IntentFrame) {
			act := &frame.Segments[1].Acts[0]
			value := "16:00"
			act.Slots[0].Value, act.Status = &value, "resolved"
		}, "missing"},
		{"multiple proposals", func(i *IntentInput, _ *IntentFrame) {
			i.VisibleRefs = append(i.VisibleRefs, VisibleRef{Ref: "P8", Version: 2})
		}, "ambiguous"},
		{"disputed replacement", func(i *IntentInput, _ *IntentFrame) { i.Disputed = []Span{{6, 8}} }, "ambiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := original
			var model IntentFrame
			unmarshal(t, fixture.record("candidate"), &model)
			tc.edit(&input, &model)
			frame, err := parseFrameFixture(t, input, model)
			if err != nil {
				t.Fatal(err)
			}
			change := frame.Segments[1].Acts[0]
			if change.Status != tc.wantStatus {
				t.Fatalf("replacement = %+v, want %s", change, tc.wantStatus)
			}
			if change.Status == "missing" && change.Slots[0].Value != nil {
				t.Fatalf("bare replacement gained a normalized time: %+v", change.Slots)
			}
			if tc.name == "multiple proposals" {
				for _, seg := range frame.Segments {
					if act := seg.Acts[0]; act.TargetRef != "" || len(act.Links) != 0 {
						t.Fatalf("ambiguous correction bound an object: %+v", act)
					}
				}
			}
		})
	}
}

func TestModelRelationsAndQuotation(t *testing.T) {
	fixture, input := readC03(t)
	input.Text = "你先听，等我说完总结，先给我看摘要"
	listen := modelSegment("listen", "control.listen", "request", input.Text, Span{0, 3})
	summary := modelSegment("summary", "content.summarize", "request", input.Text, Span{4, 10})
	preview := modelSegment("preview", "content.preview", "request", input.Text, Span{11, 17})
	summary.Acts[0].Links = []Link{{Kind: "requires", Target: "seg-listen"}, {Kind: "before", Target: "preview"}}
	preview.Acts[0].Links = []Link{{Kind: "refers_to", Target: "summary"}}
	model := IntentFrame{Kind: "IntentFrame", Segments: []Segment{listen, summary, preview}}
	frame, err := parseFrameFixture(t, input, model)
	if err != nil || !reflect.DeepEqual(frame.Segments, model.Segments) {
		t.Fatalf("linked candidates = %+v, %v", frame, err)
	}
	listen.Acts[0].Links = []Link{{Kind: "requires", Target: "preview"}}
	if _, err := parseFrameFixture(t, input, model); err != ErrInvalidOutput {
		t.Fatalf("cycle error = %v", err)
	}

	input.Text = "把‘取消订单’翻成英文"
	outer := modelSegment("translate", "content.translate", "request", input.Text, Span{0, 11})
	quoted := modelSegment("quoted", "chat.quote", "quotation", input.Text, Span{1, 7})
	quoted.Source, quoted.Addressee = "quoted", "unknown"
	model.Segments = []Segment{outer, quoted}
	frame, err = parseFrameFixture(t, input, model)
	if err != nil || !reflect.DeepEqual(frame.Segments, model.Segments) {
		t.Fatalf("translation of a quotation = %+v, %v", frame, err)
	}
	quoted.Source, quoted.Addressee, quoted.Force = "speaker", "assistant", "request"
	quoted.Acts[0].Kind = "task.cancel"
	model.Segments = []Segment{quoted}
	if _, err := parseFrameFixture(t, input, model); err != ErrInvalidOutput {
		t.Fatalf("promoted quotation = %v", err)
	}

	unmarshal(t, fixture.record("intent_input"), &input)
	input.Text = "如果他同意，可以回答了"
	model.Segments = []Segment{modelSegment("resume", "control.resume", "request", input.Text, Span{6, 11})}
	if _, err := parseFrameFixture(t, input, model); err != ErrInvalidOutput {
		t.Fatalf("conditional resume promoted to direct request: %v", err)
	}
}

func TestParseNonDirectActionCandidates(t *testing.T) {
	_, original := readC03(t)
	for _, tc := range []struct {
		name, text, source, force, want string
		span                            Span
	}{
		{"quotation", "他说“别发”", "quoted", "quotation", "unknown", Span{3, 5}},
		{"reported speech", "他说，先别发。", "speaker", "quotation", "unknown", Span{3, 6}},
		{"quote wrapped as statement", "“别发”，请解释原因", "speaker", "statement", "unknown", Span{0, 5}},
		{"conditional prohibition", "如果他同意，先别发", "speaker", "prohibition", "unknown", Span{6, 9}},
		{"hypothetical action", "如果他同意，到时再发", "speaker", "hypothetical", "unknown", Span{6, 10}},
		{"independent prohibition", "如果他同意。先别发", "speaker", "prohibition", "resolved", Span{6, 9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := original
			input.Text = tc.text
			if tc.force == "quotation" {
				// Pure quotations normally use local rules. An unknown addressee exercises the model path.
				input.Addressee = "unknown"
			}
			seg := modelSegment("hold", "task.hold", tc.force, input.Text, tc.span)
			seg.Source, seg.Addressee = tc.source, input.Addressee
			act := &seg.Acts[0]
			act.TargetRef = refID(input.VisibleRefs[0])
			act.Links = []Link{{Kind: "holds", Target: act.TargetRef}}
			frame, err := parseFrameFixture(t, input, IntentFrame{Kind: "IntentFrame", Segments: []Segment{seg}})
			if err != nil {
				t.Fatal(err)
			}
			if got := frame.Segments[0].Acts[0].Status; got != tc.want {
				t.Fatalf("task.hold status = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestParseOuterContentRequest(t *testing.T) {
	_, original := readC03(t)
	for _, tc := range []struct {
		name, text, kind, want string
		outer, quote           Span
	}{
		{"translate", "把‘别发’翻成英文", "content.translate", "resolved", Span{0, 9}, Span{1, 5}},
		{"translate reported speech", "她说‘别发’，你帮我翻译", "content.translate", "resolved", Span{0, 12}, Span{2, 6}},
		{"retell", "请转述‘别发’", "content.rewrite", "resolved", Span{0, 7}, Span{3, 7}},
		{"conditional translate", "如果他同意，把‘别发’翻成英文", "content.translate", "unknown", Span{6, 15}, Span{7, 11}},
		{"condition in same clause", "如果他同意就复述‘别发’", "content.rewrite", "unknown", Span{0, 12}, Span{8, 12}},
		{"verbs only in quotes", "‘翻译’和‘翻译’", "content.translate", "", Span{0, 9}, Span{0, 4}},
		{"verb only in reported clause", "他说请翻译‘别发’，我听见了", "content.translate", "", Span{0, 14}, Span{5, 9}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := original
			input.Text = tc.text
			outer := modelSegment("content", tc.kind, "request", input.Text, tc.outer)
			inner := modelSegment("hold", "task.hold", "quotation", input.Text, Span{tc.quote[0] + 1, tc.quote[1] - 1})
			inner.Source, inner.Addressee = "quoted", "unknown"
			act := &inner.Acts[0]
			act.TargetRef = refID(input.VisibleRefs[0])
			act.Links = []Link{{Kind: "holds", Target: act.TargetRef}}
			model := IntentFrame{Kind: "IntentFrame", Segments: []Segment{outer, inner}}
			frame, err := parseFrameFixture(t, input, model)
			if tc.want == "" {
				if err != ErrInvalidOutput {
					t.Fatalf("Parse = %+v, %v, want %v", frame, err, ErrInvalidOutput)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := frame.Segments[0].Acts[0].Status; got != tc.want {
				t.Errorf("outer %s status = %s, want %s", tc.kind, got, tc.want)
			}
			if got := frame.Segments[1].Acts[0].Status; got != "unknown" {
				t.Errorf("quoted task.hold status = %s, want unknown", got)
			}
		})
	}
}

func TestInspectDoesNotGuessRestrictionScope(t *testing.T) {
	_, input := readC03(t)
	input.Text = "别记错了，‘先别发’。如果他没同意，先别发给他。"
	limits := Inspect(input)
	if len(limits.Restrictions) != 1 {
		t.Fatalf("restrictions = %+v", limits)
	}
	got := limits.Restrictions[0]
	if got.Purpose != "dispatch" || got.Target != "unresolved" || got.Uncertainty != "partial" ||
		got.Evidence[0].Text != "先别发给他" {
		t.Fatalf("conditional restriction = %+v", got)
	}
	input.Text = "先别发，再解释原因"
	input.Disputed = []Span{{1, 2}}
	limits = Inspect(input)
	if len(limits.Restrictions) != 1 || limits.Restrictions[0].Uncertainty != "unknown" {
		t.Fatalf("disputed restriction = %+v", limits)
	}
}

func modelSegment(id, kind, force, text string, span Span) Segment {
	return Segment{
		ID: "seg-" + id, Span: span, Source: "speaker", Addressee: "assistant", Force: force,
		Acts: []Act{{
			ID: id, Kind: kind, Status: "resolved", Slots: []Slot{}, Links: []Link{},
			Evidence: []Evidence{{Span: span, Text: string([]rune(text)[span[0]:span[1]])}},
		}},
	}
}

func parseFrameFixture(t *testing.T, input IntentInput, frame IntentFrame) (IntentFrame, error) {
	t.Helper()
	body, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	parser := parserFor(input.Key)
	parser.Model = func(context.Context, ModelInput) (string, error) { return string(body), nil }
	return parser.Parse(context.Background(), input, Inspect(input))
}
