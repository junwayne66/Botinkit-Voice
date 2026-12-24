package intent

import (
	"slices"
	"strings"
)

func validateFrame(frame *IntentFrame, input IntentInput, spoken transcript) bool {
	if len(frame.Segments) == 0 || len(frame.Segments) > maxSegments {
		return false
	}
	nodes := make(map[string][]string)
	slotCount := 0
	for i, seg := range frame.Segments {
		if !validSegment(seg, input, spoken) || !identifier(seg.ID) || !addNode(nodes, seg.ID, nil) {
			return false
		}
		for _, previous := range frame.Segments[:i] {
			if seg.Span[0] < previous.Span[0] || (overlap(seg.Span, previous.Span) &&
				(seg.Force != "quotation" || seg.Span == previous.Span || !contains(previous.Span, seg.Span))) {
				return false
			}
		}
		for _, act := range seg.Acts {
			slotCount += len(act.Slots)
			if slotCount > maxSlots || !validAct(act, seg.Span, spoken) ||
				!identifier(act.ID) || !addNode(nodes, act.ID, []string{act.ID}) {
				return false
			}
			nodes[seg.ID] = append(nodes[seg.ID], act.ID)
			for _, slot := range act.Slots {
				if !addNode(nodes, act.ID+"."+slot.Name, []string{act.ID}) {
					return false
				}
			}
		}
	}

	visible := make(map[string]bool, len(input.VisibleRefs))
	for _, ref := range input.VisibleRefs {
		visible[refID(ref)] = true
	}
	dependencies := make(map[string][]string)
	for i := range frame.Segments {
		seg := &frame.Segments[i]
		for j := range seg.Acts {
			act := &seg.Acts[j]
			if !bindLinks(*act, nodes, visible, dependencies) {
				return false
			}
			resolveStatus(act, *seg, input, spoken)
		}
	}
	return acyclic(dependencies)
}

func contains(outer, inner Span) bool {
	return outer[0] <= inner[0] && inner[1] <= outer[1]
}

func inTranscript(span Span, spoken transcript) bool {
	return span[0] >= 0 && span[0] < span[1] && span[1] <= len(spoken.text)
}

func validSegment(seg Segment, input IntentInput, spoken transcript) bool {
	if !inTranscript(seg.Span, spoken) || len(seg.Acts) == 0 || len(seg.Acts) > maxActItems ||
		!oneOf(seg.Source, input.Source, "quoted", "unknown") ||
		!oneOf(seg.Addressee, "assistant", "other", "group", "self", "unknown") ||
		!oneOf(seg.Force, "request", "statement", "hypothetical", "quotation", "prohibition", "correction") {
		return false
	}
	if seg.Source != "quoted" && seg.Addressee != "unknown" && seg.Addressee != input.Addressee {
		return false
	}
	if seg.Source == "quoted" && seg.Force != "quotation" {
		return false
	}
	containsQuote := false
	for _, quoted := range spoken.quotes {
		if !overlap(seg.Span, quoted) {
			continue
		}
		if contains(quoted, seg.Span) {
			if seg.Source != "quoted" || seg.Force != "quotation" {
				return false
			}
		} else if !contains(seg.Span, quoted) {
			return false
		} else {
			containsQuote = true
		}
	}
	outerContent := containsQuote && oneOf(seg.Force, "request", "correction")
	if outerContent && !quotedContentRequest(seg, spoken) {
		return false
	}
	for _, part := range spoken.clauses {
		if !overlap(seg.Span, part.span) {
			continue
		}
		if ((part.reported && !outerContent) || oneOf(part.force, "prohibition", "hypothetical")) && seg.Force != part.force {
			return false
		}
	}
	return true
}

func quotedContentRequest(seg Segment, spoken transcript) bool {
	start, end := seg.Span[0], seg.Span[1]
	outside := slices.Clone(spoken.text[start:end])
	for _, quoted := range spoken.quotes {
		if contains(seg.Span, quoted) {
			clear(outside[quoted[0]-start : quoted[1]-start])
		}
	}
	for _, part := range spoken.clauses {
		if part.reported && overlap(seg.Span, part.span) {
			clear(outside[max(start, part.span[0])-start : min(end, part.span[1])-start])
		}
	}
	wording := string(outside)
	return !slices.ContainsFunc(seg.Acts, func(act Act) bool {
		switch act.Kind {
		case "content.translate":
			return !strings.Contains(wording, "翻译") && !strings.Contains(wording, "翻成")
		case "content.rewrite":
			return !strings.Contains(wording, "转述") && !strings.Contains(wording, "复述")
		default:
			return true
		}
	})
}

func validAct(act Act, segment Span, spoken transcript) bool {
	if !knownKind(act.Kind) || !oneOf(act.Status, "resolved", "missing", "ambiguous", "unknown", "oos") ||
		len(act.Slots) > maxActItems || len(act.Links) > maxActItems ||
		!validEvidence(act.Evidence, segment, spoken) ||
		(act.Score != nil && (*act.Score < 0 || *act.Score > 1)) {
		return false
	}
	for _, slot := range act.Slots {
		if !identifier(slot.Name) || !contains(segment, slot.Span) || !inTranscript(slot.Span, spoken) ||
			spoken.evidence(slot.Span).Text != slot.Raw ||
			!validEvidence(slot.Evidence, segment, spoken) ||
			!slices.ContainsFunc(slot.Evidence, func(e Evidence) bool { return contains(e.Span, slot.Span) }) {
			return false
		}
	}
	return true
}

func validEvidence(evidence []Evidence, segment Span, spoken transcript) bool {
	if len(evidence) == 0 || len(evidence) > maxActItems {
		return false
	}
	for _, e := range evidence {
		if !contains(segment, e.Span) || !inTranscript(e.Span, spoken) || spoken.evidence(e.Span).Text != e.Text {
			return false
		}
	}
	return true
}

func knownKind(kind string) bool {
	return oneOf(kind,
		"control.listen", "control.wait", "control.stop", "control.restrict", "control.resume", "control.end",
		"invite.once", "turn.yield", "turn.continue", "turn.backchannel",
		"chat.share", "chat.quote", "chat.ask", "chat.support", "chat.clarify",
		"content.explain", "content.compare", "content.advise", "content.summarize", "content.extract",
		"content.translate", "content.rewrite", "content.create", "content.preview",
		"memory.recall", "memory.remember", "memory.correct", "memory.forget", "memory.restrict", "memory.view", "memory.export",
		"task.delegate", "task.query", "task.open", "task.change", "task.hold", "task.pause", "task.resume", "task.cancel",
		"task.approve", "task.reject", "unknown.intent")
}

func identifier(id string) bool {
	return id != "" && len(id) <= 64 && !strings.ContainsAny(id, "@. \t\n\r")
}

func addNode(nodes map[string][]string, id string, owners []string) bool {
	_, exists := nodes[id]
	if exists {
		return false
	}
	nodes[id] = owners
	return true
}

func bindLinks(act Act, nodes map[string][]string, visible map[string]bool, graph map[string][]string) bool {
	if act.TargetRef != "" && !validTarget(act.TargetRef, act, nodes, visible) {
		return false
	}
	for _, link := range act.Links {
		if !oneOf(link.Kind, "refers_to", "negates", "replaces", "requires", "before", "holds") ||
			!validTarget(link.Target, act, nodes, visible) {
			return false
		}
		if link.Kind == "holds" && (act.Kind != "task.hold" || link.Target != act.TargetRef) {
			return false
		}
		if oneOf(link.Kind, "negates", "replaces") && strings.Contains(link.Target, "@") &&
			link.Target != act.TargetRef {
			return false
		}
		for _, owner := range nodes[link.Target] {
			switch link.Kind {
			case "requires", "replaces":
				graph[act.ID] = append(graph[act.ID], owner)
			case "before":
				graph[owner] = append(graph[owner], act.ID)
			}
		}
	}
	return true
}

func validTarget(target string, act Act, nodes map[string][]string, visible map[string]bool) bool {
	if _, ok := nodes[target]; ok || visible[target] {
		return true
	}
	dot := strings.LastIndexByte(target, '.')
	if dot < 0 || !visible[target[:dot]] {
		return false
	}
	field := target[dot+1:]
	return (act.Kind == "task.hold" && field == "send") ||
		slices.ContainsFunc(act.Slots, func(slot Slot) bool { return slot.Name == field })
}

func acyclic(graph map[string][]string) bool {
	const visiting, visited = 1, 2
	state := make(map[string]int)
	var visit func(string) bool
	visit = func(id string) bool {
		switch state[id] {
		case visiting:
			return false
		case visited:
			return true
		}
		state[id] = visiting
		for _, next := range graph[id] {
			if !visit(next) {
				return false
			}
		}
		state[id] = visited
		return true
	}
	for id := range graph {
		if !visit(id) {
			return false
		}
	}
	return true
}

func resolveStatus(act *Act, seg Segment, input IntentInput, spoken transcript) {
	act.Score = nil
	if act.Kind == "unknown.intent" || seg.Source == "unknown" || (seg.Addressee == "unknown" && seg.Force == "request") ||
		seg.Force == "hypothetical" || slices.ContainsFunc(spoken.clauses, func(part clause) bool {
		return part.conditional && overlap(part.span, seg.Span)
	}) {
		act.Status = "unknown"
		return
	}
	if act.Kind != "chat.quote" && (seg.Source == "quoted" || seg.Force == "quotation" ||
		(!oneOf(seg.Force, "request", "correction") && overlapsAny(seg.Span, spoken.quotes))) {
		act.Status = "unknown"
		return
	}
	if overlapsAny(seg.Span, input.Disputed) {
		act.Status = "ambiguous"
		return
	}
	if oneOf(act.Kind, "control.resume", "invite.once") &&
		slices.ContainsFunc(spoken.clauses, func(c clause) bool { return c.purpose == "speech" }) {
		act.Status = "ambiguous"
		return
	}
	if oneOf(seg.Force, "request", "correction") && strings.HasPrefix(act.Kind, "task.") &&
		!oneOf(act.Kind, "task.hold", "task.approve", "task.reject") && !slices.Contains(input.Capabilities, act.Kind) {
		act.Status = "oos"
		return
	}
	if oneOf(act.Kind, "task.change", "task.hold") && len(input.VisibleRefs) > 1 &&
		!explicitTarget(*act, input.VisibleRefs) {
		act.Status, act.TargetRef = "ambiguous", ""
		act.Links = slices.DeleteFunc(act.Links, func(link Link) bool { return strings.Contains(link.Target, "@") })
		return
	}
	for i := range act.Slots {
		slot := &act.Slots[i]
		if seg.Force == "correction" && act.Kind == "task.change" && slot.Name == "time" && bareHour(slot.Raw) &&
			!hasTimeContext(act.Slots) {
			slot.Value = nil
		}
		if act.Status == "resolved" && (slot.Value == nil || *slot.Value == "") {
			act.Status = "missing"
		}
	}
	if act.Status == "resolved" && ((act.Kind == "task.change" && seg.Force != "prohibition" &&
		(act.TargetRef == "" || len(act.Slots) == 0)) || (act.Kind == "task.hold" && act.TargetRef == "")) {
		act.Status = "missing"
	}
}

func explicitTarget(act Act, visible []VisibleRef) bool {
	return slices.ContainsFunc(visible, func(ref VisibleRef) bool {
		id := refID(ref)
		return (act.TargetRef == id || strings.HasPrefix(act.TargetRef, id+".")) &&
			slices.ContainsFunc(act.Evidence, func(e Evidence) bool { return e.Text == ref.Ref })
	})
}

func bareHour(raw string) bool {
	hour, ok := strings.CutSuffix(raw, "点")
	return ok && hour != "" && strings.Trim(hour, "零一二两三四五六七八九十0123456789") == ""
}

func hasTimeContext(slots []Slot) bool {
	var date, timezone, dayPeriod bool
	for _, slot := range slots {
		if slot.Value == nil || *slot.Value == "" {
			continue
		}
		switch slot.Name {
		case "date":
			date = true
		case "timezone":
			timezone = true
		case "day_period":
			dayPeriod = true
		}
	}
	return date && timezone && dayPeriod
}

func oneOf(value string, options ...string) bool { return slices.Contains(options, value) }
