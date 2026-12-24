package memory

import (
	"context"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

func normalize(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		if r >= 0xff01 && r <= 0xff5e {
			r -= 0xfee0
		}
		return unicode.ToLower(r)
	}, s)
}

// Bigram lookup works for two-character aliases without exporting the text
// or requiring an embedding service. Single letters are not fuzzy queries.
func grams(s string) []string {
	rs := []rune(normalize(s))
	var out []string
	seen := map[string]bool{}
	for i := 1; i < len(rs); i++ {
		pair := string(rs[i-1 : i+1])
		if !seen[pair] {
			out = append(out, pair)
			seen[pair] = true
		}
	}
	return out
}
func (p *partition) index(r record) error {
	for _, word := range grams(r.Key + " " + r.Value) {
		if _, e := p.Exec("INSERT INTO m1_words(space,token,id) VALUES(?,?,?)", p.name, p.tag("term", word), r.ID); e != nil {
			return e
		}
	}
	return nil
}

type ranked struct {
	fact  Fact
	score int
}

// A bigram hit is only a retrieval candidate. Model disclosure needs an
// explicit entity or value, or a pronoun resolved uniquely by Recall.
func (f Fact) MatchesQuery(text string) bool {
	q := normalize(text)
	label, field, _ := strings.Cut(normalize(f.Key), ".")
	if label == "偏好" {
		label = field
	}
	if isRef(q) {
		return strings.HasPrefix(label, "项目")
	}
	return named(q, label) || named(q, normalize(f.Value))
}

func isRef(q string) bool {
	switch strings.TrimRight(q, "。？！!?") {
	case "它", "它呢", "那个项目", "那个项目呢":
		return true
	}
	return false
}

func named(q, term string) bool {
	if len([]rune(term)) < 2 {
		return false
	}
	before, after, ok := strings.Cut(q, term)
	if !ok {
		return false
	}
	// P and P2 are separate project names.
	alphaNum := func(b byte) bool { return 'a' <= b && b <= 'z' || '0' <= b && b <= '9' }
	return !(before != "" && alphaNum(term[0]) && alphaNum(before[len(before)-1]) ||
		after != "" && alphaNum(term[len(term)-1]) && alphaNum(after[0]))
}

func (e *Engine) Recall(ctx context.Context, s Scope, q Query) (Snapshot, error) {
	if !isText(q.Text, 2048) || q.Limit < 0 || q.Limit > 5 || q.RequestID != "" && !ids(q.RequestID) {
		return Snapshot{}, ErrInvalid
	}
	if q.Limit == 0 {
		q.Limit = 5
	}
	result := Snapshot{RequestID: q.RequestID, Facts: []Fact{}}
	query := normalize(q.Text)
	terms := grams(query)
	pronoun := isRef(query)
	if len(terms) > 64 {
		terms = append(terms[:32], terms[len(terms)-32:]...)
	}
	err := e.within(ctx, s, "memory.read", false, func(p *partition) error {
		result.Watermark = p.seq
		args := []any{p.name}
		var rows [][]string
		var err error
		if pronoun {
			rows, err = p.Query("SELECT id,version,blob,hot FROM m1_records WHERE space=? AND state='live' ORDER BY written DESC,id LIMIT 64", p.name)
		} else if len(terms) > 0 {
			for _, term := range terms {
				args = append(args, p.tag("term", term))
			}
			binds := strings.TrimSuffix(strings.Repeat("?,", len(terms)), ",")
			rows, err = p.Query(`SELECT r.id,r.version,r.blob,r.hot FROM m1_records r JOIN m1_words w ON r.space=w.space AND r.id=w.id
    WHERE r.space=? AND r.state='live' AND r.hot=1 AND w.token IN (`+binds+`)
    GROUP BY r.id ORDER BY count(*) DESC,r.protected DESC,r.written DESC,r.id LIMIT 32`, args...)
		}
		if err != nil {
			return err
		}
		var candidates []ranked
		add := func(rows [][]string) error {
			for _, row := range rows {
				if err := ctx.Err(); err != nil {
					return err
				}
				r, err := p.unseal(row[0], row[1], row[2])
				if err != nil {
					return err
				}
				f, ok := r.visible(p, row[3] == "0")
				if !ok {
					continue
				}
				k, v := normalize(f.Key), normalize(f.Value)
				score := 0
				if pronoun {
					if !strings.HasPrefix(k, "项目") {
						continue
					}
					score = 1
				} else {
					for _, term := range terms {
						if strings.Contains(k, term) || strings.Contains(v, term) {
							score++
						}
					}
					if score == 0 {
						continue
					}
					if strings.Contains(k, query) || strings.Contains(v, query) {
						score += 10
					}
					if strings.Contains(query, k) || strings.Contains(query, v) {
						score += 20
					}
					if f.Protected {
						score++
					}
				}
				candidates = append(candidates, ranked{f, score})
			}
			return nil
		}
		if err = add(rows); err != nil {
			return err
		}
		if !pronoun && len(terms) > 0 {
			// Cooling removes word postings, not the partition's stable IDs.
			// Prefer a decision named at the start of the question over the
			// newest unrelated records. Only the usual 32 bodies are opened.
			runes := []rune(query)
			args := []any{p.name}
			for n := 2; n <= min(24, len(runes)); n++ {
				args = append(args, p.factID("decision", string(runes[:n])))
			}
			keys := strings.TrimSuffix(strings.Repeat("?,", len(args)-1), ",")
			cold, e := p.Query(`SELECT id,version,blob,hot FROM m1_records WHERE space=? AND state='live' AND hot=0
 ORDER BY id IN (`+keys+`) DESC,written DESC,id LIMIT 32`, args...)
			if e != nil {
				return e
			}
			if e = add(cold); e != nil {
				return e
			}
		}
		if len(candidates) == 0 || pronoun && (len(candidates) != 1 || len(rows) == 64) {
			result.Clarify = true
			return nil
		}
		// Detect a shared project alias before applying the requested limit.
		// A single returned row cannot establish a unique match by itself.
		names := map[string]bool{}
		for _, entry := range candidates {
			f := entry.fact
			if !strings.HasSuffix(f.Key, ".别名") {
				continue
			}
			v := normalize(f.Value)
			if !named(query, v) {
				continue
			}
			if names[v] {
				result.Clarify = true
				return nil
			}
			names[v] = true
		}
		sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })
		budget := 2000
		for _, c := range candidates {
			if len(result.Facts) >= q.Limit {
				break
			}
			// Character budget is a local guard. M2 must count with the chosen tokenizer.
			cost := utf8.RuneCountInString(c.fact.Key + c.fact.Value + c.fact.Evidence)
			if cost > budget || !c.fact.RetainUntil.After(e.now()) {
				result.Clarify = true
				continue
			}
			result.Facts = append(result.Facts, c.fact)
			budget -= cost
		}
		return nil
	})
	if err != nil {
		return Snapshot{}, err
	}
	now := e.now()
	result.Facts = slices.DeleteFunc(result.Facts, func(f Fact) bool {
		if !f.RetainUntil.After(now) {
			result.Clarify = true
			return true
		}
		return false
	})
	return result, nil
}
