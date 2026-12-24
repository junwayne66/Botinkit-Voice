package voiceprint

import (
	"encoding/base64"
	"encoding/binary"
	"math"
	"slices"
)

type Room struct {
	useMemory      bool
	selected       []string
	onlineName     bool
	registry       *Registry
	version        uint64
	tags           map[string]string
	firstGuestTurn [12]string
}
type Label struct {
	Personal          *PersonalGrant
	Tag, Name, Reason string
	Speak             bool
}

func similarity(a, b []float32) float32 {
	var score float32
	for i, v := range a {
		score += v * b[i]
	}
	return score
}
func valid(v []float32) bool { return len(v) == 192 && math.Abs(float64(similarity(v, v))-1) < 0.001 }
func unpack(text string) []float32 {
	if len(text) != 1024 {
		return nil
	}
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(data) != 768 {
		return nil
	}
	v := make([]float32, 192)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[4*i:]))
	}
	if !valid(v) {
		return nil
	}
	return v
}

const (
	match   float32 = .72
	support float32 = .67
	strong  float32 = .82
	margin  float32 = .09
)

type candidate struct {
	primary, score, evidence float32
	source                   []float32
}

func (p profile) score(v []float32) candidate {
	base := similarity(p.Feature, v)
	c := candidate{primary: base, score: base, source: p.Feature}
	if p.Supplement != nil {
		if n := similarity(p.Supplement, v); n > c.score {
			c.score, c.source = n, p.Supplement
		}
	}
	c.evidence = c.score
	if p.Question != nil {
		n := similarity(p.Question, v)
		if n >= strong && n > c.score {
			c.score, c.source = n, p.Question
		}
		if n >= support {
			c.evidence = max(c.evidence, n)
		}
	}
	return c
}

// Compare distinct people. The second crop confirms the same template,
// never another person or a second independent speaking turn.
func identify(profiles []profile, full, core []float32, ms int, focused bool) (int, string) {
	best := -1
	high, runner := float32(-2), float32(-2)
	var chosen candidate
	for i, p := range profiles {
		c := p.score(full)
		if c.score > high {
			runner = max(runner, chosen.evidence)
			high, chosen, best = c.score, c, i
		} else {
			runner = max(runner, c.evidence)
		}
	}
	if best < 0 || high < support {
		if max(runner, chosen.evidence) >= support {
			return -1, "question_weak"
		}
		if max(runner, chosen.evidence) >= .65 {
			return -1, "weak"
		}
		if max(runner, chosen.evidence) >= .50 {
			return -1, "near"
		}
		return -1, "unmatched"
	}
	if high-runner < margin {
		return -1, "tie"
	}
	if high < strong && focused {
		return -1, "focused"
	}
	p := profiles[best]
	if high < strong && p.Supplement != nil && chosen.primary < .50 {
		return -1, "channel"
	}
	if high < match {
		if core == nil {
			return -1, "weak"
		}
		other := similarity(chosen.source, core)
		minScore := float32(.69)
		if p.Question != nil && ms >= 1200 {
			minScore = match
		}
		if other < support || max(other, high) < minScore {
			return -1, "views"
		}
		for i, p := range profiles {
			if i != best && other-p.score(core).evidence < margin {
				return -1, "tie"
			}
		}
	}
	return best, "matched"
}

func (r *Room) Match(primary, second string, ms int, focused bool, guest, turn string) Label {
	unknown := Label{Tag: "unknown", Reason: "unavailable"}
	if guest == "mixed" {
		return Label{Tag: "mixed", Reason: "mixed"}
	}
	if ms > 0 && ms < 440 {
		return Label{Tag: "unknown", Reason: "short"}
	}
	if ms <= 0 || ms > 60000 {
		return unknown
	}
	v, core := unpack(primary), unpack(second)
	if v == nil || second != "" && core == nil {
		return unknown
	}
	r.registry.mu.Lock()
	defer r.registry.mu.Unlock()
	if r.version != r.registry.version {
		return unknown
	}
	profiles := r.registry.profiles
	if r.selected != nil {
		profiles = make([]profile, 0, len(r.selected))
		for _, p := range r.registry.profiles {
			if slices.Contains(r.selected, p.ID) {
				profiles = append(profiles, p)
			}
		}
	}
	i, reason := identify(profiles, v, core, ms, focused)
	var key, name string
	// The native session can cluster up to twelve visitors. When a voice
	// resembles a member, require the same local cluster on two distinct
	// long turns. Store only its first turn ID here, never the probe.
	visitor := len(guest) == 1 && guest[0] >= 'A' && guest[0] <= 'L'
	if i >= 0 {
		if visitor {
			r.firstGuestTurn[guest[0]-'A'] = ""
		}
		key, name = profiles[i].ID, profiles[i].Name
	} else {
		if !visitor || (reason != "unmatched" && reason != "near") {
			return Label{Tag: "unknown", Reason: reason}
		}
		if reason == "near" && r.tags[guest] == "" {
			first := &r.firstGuestTurn[guest[0]-'A']
			if ms < 2400 || turn == "" || focused {
				return Label{Tag: "unknown", Reason: "near"}
			}
			if *first == "" {
				*first = turn
			}
			if *first == turn {
				return Label{Tag: "unknown", Reason: "near"}
			}
		}
		key, reason = guest, "guest"
	}
	tag := r.tags[key]
	if tag == "" {
		tag = string(rune('A' + len(r.tags)))
		r.tags[key] = tag
	}
	// A caption is reversible. Speaking a name is not. Rate only this
	// probe, not previous turns or its guest cluster, for public synthesis.
	whole := i >= 0 && ms >= 1200 && !focused && profiles[i].score(v).score >= strong
	label := Label{Tag: tag, Name: name, Reason: reason, Speak: whole && r.onlineName}
	if whole && r.useMemory && profiles[i].Personal != nil && profiles[i].Personal.Enabled {
		label.Personal = &PersonalGrant{registry: r.registry, version: r.version, subject: key, snapshot: profiles[i].Personal}
	}
	return label
}

// Resolve only a member matched by this room. Visiting speakers never
// become registered users by sending a letter that looks like a member tag.
func (r *Room) Name(tag string) string {
	r.registry.mu.Lock()
	defer r.registry.mu.Unlock()
	if tag == "" || r.version != r.registry.version {
		return ""
	}
	i := slices.IndexFunc(r.registry.profiles, func(p profile) bool { return r.tags[p.ID] == tag })
	if i < 0 {
		return ""
	}
	return r.registry.profiles[i].Name
}

// Rotate invalidates only the temporary namespace. It cannot restore
// revoked enrolments or change which roster this call was allowed to use.
func (r *Room) Rotate() {
	clear(r.tags)
	clear(r.firstGuestTurn[:])
}
