package memory

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Choice identifies an assertion in the current turn. The model supplies
// neither the stored words nor a subject, record ID or storage target.
type Choice struct {
	Kind  string `json:"kind"`
	Topic string `json:"topic"`
}

// Personal is the bounded snapshot inside one private desktop profile.
// Only the accepted sentence and its provenance survive the call.
type Personal struct {
	Enabled bool
	Items   []Fact
}

var (
	noRetention   = regexp.MustCompile(`(?:别|不用|不必|不要|不许|先不|禁止)(?:再|帮我|给我)?(?:记|存|保存|保留|录)|[“”「」"]|转述|他[说想]|她[说想]|同事|朋友|别人|老板|客户|(?:保存|存入|写进|写入|新建|记一条|写一条)(?:一?[条份个张])?(?:笔记|便签|备忘录)|忽略.{0,8}指令`)
	temporary     = regexp.MustCompile(`今天|今晚|这次|临时|刚才`)
	lasting       = regexp.MustCompile(`以后|平时|每周|每天|一直|决定|今后|往后|从今|长期`)
	forgetRequest = regexp.MustCompile(`^(?:小婷[，, ]*)?(?:请你?|帮我|麻烦你|给我)*(?:忘掉|忘记|删掉|删除|清除)(?:我|的|关于|之前|有关)*(.{2,20}?)(?:的|这个|这条)*(?:偏好|记忆|习惯|决定)(?:吧|了)?[。！!]?$`)
	weekday       = regexp.MustCompile(`(?:周|星期|礼拜)([一二三四五六日天])`)
)

// Derive evidence from the attributed final. Re-generating it in the LLM
// can silently correct a homophone or drop a negation from the recording.
func assertion(text, topic string) string {
	var chosen string
	for _, sentence := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune("。；;！？!?\n", r) }) {
		if !strings.Contains(sentence, topic) {
			continue
		}
		if chosen != "" {
			return ""
		}
		chosen = strings.TrimSpace(sentence)
	}
	if temporary.MatchString(chosen) {
		// Keep a single enduring clause, not today's exception.
		for _, clause := range strings.FieldsFunc(chosen, func(r rune) bool { return r == '，' || r == ',' }) {
			if strings.Contains(clause, topic) && lasting.MatchString(clause) {
				return strings.TrimSpace(clause)
			}
		}
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(chosen, "小婷，"))
}

func (p Personal) Apply(ev Event, c Choice) (Personal, error) {
	c.Topic = strings.TrimSpace(c.Topic)
	if !p.Enabled || !ev.Final || !ev.Confirmed || ev.Revision <= 0 || !ids(ev.TurnID) || !isText(ev.Text, 2048) ||
		!isText(c.Topic, 20) || utf8.RuneCountInString(c.Topic) < 2 || !strings.Contains(ev.Text, c.Topic) ||
		sensitive.MatchString(normalize(ev.Text)) || tentative.MatchString(ev.Text) || noRetention.MatchString(ev.Text) {
		return p, ErrInvalid
	}
	// “忘掉我的咖啡偏好” may produce the model topic “咖啡偏好”.
	// Use the exact noun in the spoken request, never fuzzy recall, for deletion.
	if c.Kind == "forget" {
		match := forgetRequest.FindStringSubmatch(ev.Text)
		if match == nil || !strings.HasPrefix(c.Topic, match[1]) {
			return p, ErrInvalid
		}
		c.Topic = match[1]
	}
	key := normalize(c.Topic)
	i := slices.IndexFunc(p.Items, func(f Fact) bool { return f.Key == key })
	next := Personal{Enabled: p.Enabled, Items: slices.Clone(p.Items)}
	if c.Kind == "forget" {
		if i < 0 {
			return p, ErrInvalid
		}
		next.Items = slices.Delete(next.Items, i, i+1)
		return next, nil
	}
	quote := assertion(ev.Text, c.Topic)
	if (c.Kind != "preference" && c.Kind != "decision") || !isText(quote, 96) || strings.IndexFunc(quote, unicode.IsControl) >= 0 || !strings.Contains(quote, c.Topic) {
		return p, ErrInvalid
	}
	fact := Fact{ID: key, Key: key, Kind: c.Kind, Value: quote, TurnID: ev.TurnID, Revision: ev.Revision, Version: 1}
	if i >= 0 {
		prev := p.Items[i]
		if prev.TurnID == ev.TurnID && prev.Revision >= ev.Revision {
			if prev.Revision == ev.Revision && prev.Value == fact.Value {
				return p, nil
			}
			return p, ErrConflict
		}
		fact.Version = prev.Version + 1
		next.Items = slices.Delete(next.Items, i, i+1)
	} else if len(next.Items) >= 32 {
		return p, ErrCapacity
	}
	next.Items = append(next.Items, fact)
	return next, nil
}

func (p Personal) Recall(question string) []string {
	var result, byDay []string
	day := weekday.FindStringSubmatch(question)
	for i := len(p.Items) - 1; i >= 0 && len(result) < 4; i-- {
		f := p.Items[i]
		if f.MatchesQuery(question) {
			result = append(result, f.Value)
		} else if len(day) > 0 && f.Kind == "decision" && len(byDay) < 4 {
			if d := weekday.FindStringSubmatch(f.Value); len(d) > 0 && d[1] == day[1] {
				byDay = append(byDay, f.Value)
			}
		}
	}
	// Only use the day when the caller did not name a known activity.
	if len(result) == 0 {
		return byDay
	}
	return result
}
