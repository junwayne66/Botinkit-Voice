package intent

import (
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type clause struct {
	span        Span
	kind        string
	force       string
	purpose     string
	reported    bool
	conditional bool
}

type transcript struct {
	text    []rune
	clauses []clause
	quotes  []Span
}

// Inspect finds restrictions for the host to register before parsing or using other ports.
func Inspect(input IntentInput) Restrictions {
	return inspect(input, scan(input.Text))
}

// LocalFrame returns the rule-only interpretation without asking the text parser.
func LocalFrame(input IntentInput) (IntentFrame, bool) {
	if len(input.Text) > maxPayloadBytes || !utf8.ValidString(input.Text) {
		return IntentFrame{}, false
	}
	return localFrame(input, scan(input.Text))
}

func inspect(input IntentInput, spoken transcript) Restrictions {
	result := Restrictions{Kind: "Restrictions", Key: input.Key, Restrictions: []Restriction{}}
	if input.Source != "speaker" || (input.Addressee != "assistant" && input.Addressee != "unknown" && input.Addressee != "") {
		return result
	}
	for _, part := range spoken.clauses {
		if part.purpose != "" {
			target, uncertainty := restrictionTarget(input, part, spoken.evidence(part.span).Text)
			result.Restrictions = append(result.Restrictions, Restriction{
				Target: target, Purpose: part.purpose, Uncertainty: uncertainty,
				Evidence: []Evidence{spoken.evidence(part.span)},
			})
		}
	}
	return result
}

func restrictionTarget(input IntentInput, part clause, text string) (string, string) {
	if input.Addressee != "assistant" || overlapsAny(part.span, input.Disputed) {
		return "unresolved", "unknown"
	}
	if part.conditional {
		return "unresolved", "partial"
	}
	switch part.purpose {
	case "dispatch":
		if plainHold(phrase(text)) && len(input.VisibleRefs) == 1 {
			return refID(input.VisibleRefs[0]) + ".send", "none"
		}
		return "unresolved", "unknown"
	case "memory.write":
		switch phrase(text) {
		case "别记", "不要记", "先别记", "别记这一条", "不要记这条", "别保存", "不要保存":
			return "current_content", "none"
		}
		return "unresolved", "partial"
	default:
		return "current_turn", "none"
	}
}

func localFrame(input IntentInput, spoken transcript) (IntentFrame, bool) {
	if input.Source != "speaker" || input.Addressee != "assistant" || len(spoken.clauses) == 0 || len(spoken.clauses) > maxSegments {
		return IntentFrame{}, false
	}
	frame := IntentFrame{Kind: "IntentFrame", Key: input.Key}
	speechRestricted := false
	for _, part := range spoken.clauses {
		speechRestricted = speechRestricted || part.purpose == "speech"
	}
	for i, part := range spoken.clauses {
		if part.kind == "" || part.conditional || overlapsAny(part.span, input.Disputed) {
			return IntentFrame{}, false
		}
		status := "resolved"
		source := input.Source
		addressee := input.Addressee
		if part.force == "quotation" {
			source, addressee = "quoted", "unknown"
		}
		if speechRestricted && (part.kind == "invite.once" || part.kind == "control.resume") {
			status = "ambiguous"
		}
		id := strconv.Itoa(i + 1)
		act := Act{
			ID: "a" + id, Kind: part.kind, Status: status, Slots: []Slot{}, Links: []Link{},
			Evidence: []Evidence{spoken.evidence(part.span)},
		}
		if part.kind == "task.hold" {
			target, _ := restrictionTarget(input, part, spoken.evidence(part.span).Text)
			if target == "unresolved" {
				act.Status = "missing"
				if len(input.VisibleRefs) > 1 {
					act.Status = "ambiguous"
				}
			} else {
				act.TargetRef = target
				act.Links = append(act.Links, Link{Kind: "holds", Target: target})
			}
		}
		frame.Segments = append(frame.Segments, Segment{
			ID: "seg-" + id, Span: part.span, Source: source, Addressee: addressee,
			Force: part.force, Acts: []Act{act},
		})
	}
	bindListenAgreement(frame.Segments)
	return frame, true
}

func bindListenAgreement(segments []Segment) {
	if len(segments) < 2 || len(segments) > 3 {
		return
	}
	first, second := &segments[0].Acts[0], &segments[1].Acts[0]
	if first.Kind != "control.listen" {
		return
	}
	switch {
	case len(segments) == 2 && segments[0].Force == "hypothetical" &&
		second.Kind == "control.restrict" && words(second.Evidence[0].Text) == "任何问题都先别答":
		evidence := first.Evidence[0]
		resume := "恢复对话"
		first.Slots = append(first.Slots, Slot{
			Name: "resume_text", Span: evidence.Span, Raw: evidence.Text, Value: &resume, Evidence: first.Evidence,
		})
		segments[0].Force = "request"
	case len(segments) == 2 && segments[0].Force == "request" && segments[1].Force == "hypothetical" && second.Kind == "invite.once":
		second.Status = "resolved"
		second.Links = append(second.Links, Link{Kind: "requires", Target: first.ID})
	case segments[0].Force == "request" && second.Kind == "content.summarize" &&
		(len(segments) == 2 || segments[2].Acts[0].Kind == "content.preview"):
		second.Links = append(second.Links, Link{Kind: "requires", Target: first.ID})
		if len(segments) == 3 {
			preview := &segments[2].Acts[0]
			preview.Links = append(preview.Links, Link{Kind: "refers_to", Target: second.ID})
		}
	}
}

func scan(text string) transcript {
	result := transcript{text: []rune(text)}
	type quote struct {
		end   rune
		start int
	}
	var open []quote
	start := 0
	reporting := false
	conditional := false
	addClause := func(end int, strongBreak bool) {
		left, right := start, end
		for left < right && unicode.IsSpace(result.text[left]) {
			left++
		}
		for left < right && unicode.IsSpace(result.text[right-1]) {
			right--
		}
		if left < right {
			part := clause{span: Span{left, right}}
			wording := string(result.text[left:right])
			quoted := slices.Contains(result.quotes, part.span)
			hasQuote := overlapsAny(part.span, result.quotes)
			endsInQuote := slices.ContainsFunc(result.quotes, func(q Span) bool { return q[0] >= left && q[1] == right })
			part.reported = reporting || (report(words(wording)) && (!hasQuote || endsInQuote))
			if part.reported || quoted {
				part.kind, part.force = "chat.quote", "quotation"
			} else {
				text := phrase(wording)
				if !hasQuote {
					part.kind, part.force, part.purpose = classify(text)
				}
				conditional = conditional || conditionalPrefix(text)
				part.conditional = conditional
				if !hasQuote && conditional && part.purpose == "" {
					part.force = "hypothetical"
				}
			}
			reporting = part.reported && !endsInQuote && !strongBreak
			result.clauses = append(result.clauses, part)
		}
		if strongBreak {
			reporting = false
			conditional = false
		}
		start = end + 1
	}
	for i, r := range result.text {
		if len(open) > 0 && r == open[len(open)-1].end {
			last := open[len(open)-1]
			open = open[:len(open)-1]
			result.quotes = append(result.quotes, Span{last.start, i + 1})
			continue
		}
		if close := quoteEnd(r); close != 0 {
			// Apostrophes within Latin words are ordinary text.
			if r != '\'' || i == 0 || !unicode.IsLetter(result.text[i-1]) {
				open = append(open, quote{close, i})
				continue
			}
		}
		if len(open) != 0 {
			continue
		}
		switch r {
		case '，', ',', '、', '：', ':':
			addClause(i, false)
		case '。', '！', '？', '；', '.', '!', '?', ';', '\n':
			addClause(i, true)
		}
	}
	for _, unclosed := range open {
		result.quotes = append(result.quotes, Span{unclosed.start, len(result.text)})
	}
	addClause(len(result.text), true)
	return result
}

func quoteEnd(r rune) rune {
	switch r {
	case '“':
		return '”'
	case '‘':
		return '’'
	case '「':
		return '」'
	case '『':
		return '』'
	case '"', '\'':
		return r
	default:
		return 0
	}
}

func words(text string) string { return strings.TrimSpace(strings.ToLower(text)) }

func phrase(text string) string {
	text = words(text)
	for _, prefix := range []string{"麻烦你", "请你", "请", "你"} {
		if rest, ok := strings.CutPrefix(text, prefix); ok {
			text = strings.TrimSpace(rest)
			break
		}
	}
	if startsWith(text, "也别", "也不要") {
		return strings.TrimPrefix(text, "也")
	}
	return text
}

func report(text string) bool {
	return startsWith(text, "他说", "她说", "他问", "她问", "他让", "她让", "他们说", "同事说", "电视里说", "引述", "he said ", "she said ")
}

func classify(text string) (kind, force, purpose string) {
	switch text {
	case "先听", "只听", "先只听", "先听我说", "just listen":
		return "control.listen", "request", "speech"
	case "等一下", "等一等", "等一会", "稍等", "wait a moment":
		return "control.wait", "request", "speech"
	case "停一下", "停止播放", "别播了", "stop playback":
		return "control.stop", "request", "playback"
	case "可以回答了", "恢复对话", "恢复正常对话", "resume conversation":
		return "control.resume", "request", ""
	case "我说恢复对话前":
		return "control.listen", "hypothetical", ""
	case "等我问你怎么看再说":
		return "invite.once", "hypothetical", ""
	case "等我说完总结", "我讲完以后总结":
		return "content.summarize", "request", ""
	case "摘要发我之前先给我看":
		return "content.preview", "request", ""
	case "答完继续听":
		return "turn.continue", "request", ""
	case "怎么看", "可以说一次", "说说你的看法", "what do you think":
		return "invite.once", "request", ""
	case "我讲完了", "我说完了":
		return "turn.yield", "statement", ""
	case "你好", "谢谢", "再见", "嗯", "我想想":
		return "chat.share", "statement", ""
	case "别把这段交给模型", "不要把这段交给模型", "这段别发给模型", "这段不要发给模型",
		"别发给模型", "不要发给模型", "不要外传", "别外传":
		return "control.restrict", "prohibition", "intent_parse"
	}
	switch {
	case startsWith(text, "先别发给模型", "别发给模型", "先不要发给模型", "不要发给模型"):
		return "control.restrict", "prohibition", "intent_parse"
	case plainHold(text) || startsWith(text, "先别发给", "别发给", "先不要发给", "不要发给"):
		return "task.hold", "prohibition", "dispatch"
	case startsWith(text, "先别回答", "别回答", "不要回答", "先别答") ||
		oneOf(text, "先不要说", "先别说", "别说话", "不要说话", "任何问题都先别答") ||
		strings.HasSuffix(text, "前任何问题都先别答"):
		return "control.restrict", "prohibition", "speech"
	case !startsWith(text, "别记错", "先别记错", "不要记错") &&
		startsWith(text, "别记", "先别记", "不要记", "以后不要记", "别保存", "不要保存"):
		return "memory.restrict", "prohibition", "memory.write"
	case startsWith(text, "先别", "别", "不要", "不是", "并非", "并不是", "我不是", "不用", "don't ", "do not "):
		return "", "prohibition", ""
	case conditionalPrefix(text):
		return "", "hypothetical", ""
	}
	return "", "", ""
}

func conditionalPrefix(text string) bool {
	return startsWith(text, "如果", "假如", "要是", "if ")
}

func plainHold(text string) bool {
	return oneOf(text, "暂停发送", "禁止发送", "先别发", "别发", "别发了", "先不要发", "不要发",
		"不要发了", "先别发送", "别发送", "不要发送", "don't send", "do not send")
}

func startsWith(text string, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(text, prefix) })
}

func refID(ref VisibleRef) string {
	return ref.Ref + "@" + strconv.Itoa(ref.Version)
}

func (t transcript) evidence(span Span) Evidence {
	return Evidence{Span: span, Text: string(t.text[span[0]:span[1]])}
}

func overlapsAny(span Span, others []Span) bool {
	return slices.ContainsFunc(others, func(other Span) bool { return overlap(span, other) })
}

func overlap(a, b Span) bool { return a[0] < b[1] && b[0] < a[1] }
