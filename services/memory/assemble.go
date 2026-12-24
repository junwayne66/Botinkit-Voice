package memory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"time"
)

// The host reserves space for the system prompt, tools, other retrieval and
// generation before supplying Total. Measure must honor ctx and count the
// complete serialized text. With a nil meter all limits are UTF-8 bytes.
type WindowBudget struct {
	Total, Priority, Recent, Topics, Segment int
	Required                                 []TurnRef
	Measure                                  func(context.Context, string) (int, error)
}

type TurnRef struct {
	ID       string `json:"turn_id"`
	Revision int64  `json:"revision"`
}

type Citation struct {
	sequence uint64
	Hint     bool `json:"-"`
	TurnRef
	User      string    `json:"user"`
	Played    string    `json:"played,omitempty"`
	Partial   bool      `json:"partial,omitempty"`
	ExpiresAt time.Time `json:"-"`
}

type Block struct {
	Kind  string     `json:"kind"`
	Topic string     `json:"topic,omitempty"`
	Items []Citation `json:"items"`
}

// Payload is an internal JSON Lines snapshot. It is not a disclosure grant.
// Clarify means a required constraint or reference did not fit or was missing.
type Assembly struct {
	owner *Window
	// History keeps the selected prior turns in time order. Payload contains
	// internal turn keys and should not be forwarded to a model verbatim.
	History    []Citation `json:"-"`
	Payload    string
	Units      int
	Version    uint64
	ValidUntil time.Time
	Clarify    bool
	Omitted    int
}

func expired(until time.Time) bool { return !until.IsZero() && !time.Now().Before(until) }

func (w *Window) Valid(a Assembly) bool {
	return a.owner == w && a.Payload != "" && a.Version == w.Version() && !expired(a.ValidUntil)
}

func (t Turn) citation() Citation {
	return Citation{sequence: t.sequence, TurnRef: TurnRef{t.ID, t.Revision}, User: t.User, Played: t.Played, ExpiresAt: t.ExpiresAt}
}

func (s Summary) citation() Citation {
	return Citation{sequence: s.sequence, Hint: true, TurnRef: TurnRef{s.TurnID, s.Revision}, User: s.Excerpt, Partial: s.partial, ExpiresAt: s.ExpiresAt}
}

func (w *Window) lookup(id string) (Citation, uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, set := range [][]Turn{w.recent, w.pinned} {
		for _, t := range set {
			if t.ID == id {
				return t.citation(), w.version
			}
		}
	}
	for _, s := range w.summaries {
		if s.TurnID == id {
			return s.citation(), w.version
		}
	}
	return Citation{TurnRef: TurnRef{Revision: w.revisions[sha256.Sum256([]byte(id))]}}, w.version
}

// Evidence resolves an exact revision from this call. Partial excerpts are
// retrieval hints; they cannot satisfy a required original quotation.
func (w *Window) Evidence(ref TurnRef) (Citation, bool) {
	v, _ := w.lookup(ref.ID)
	if v.ID == "" || v.Revision != ref.Revision || expired(v.ExpiresAt) {
		return Citation{}, false
	}
	return v, true
}

type assembler struct {
	ctx           context.Context
	budget        WindowBudget
	out           *Assembly
	included      map[TurnRef]bool
	kind, section string
}

func (a *assembler) count(text string) (int, error) {
	if err := a.ctx.Err(); err != nil {
		return 0, err
	}
	if a.budget.Measure == nil {
		return len(text), nil
	}
	n, err := a.budget.Measure(a.ctx, text)
	if err != nil {
		return 0, err
	}
	if n <= 0 {
		return 0, ErrInvalid
	}
	return n, a.ctx.Err()
}

// Tokenizers need not be additive across line boundaries. Recount both the
// section and the final payload before adopting a complete block.
func (a *assembler) add(block Block, limit int) (bool, error) {
	data, err := json.Marshal(block)
	if err != nil {
		return false, err
	}
	line := string(data) + "\n"
	if a.kind != block.Kind {
		a.kind, a.section = block.Kind, ""
	}
	if block.Kind == "topic" {
		n, err := a.count(line)
		if err != nil || n > a.budget.Segment {
			return false, err
		}
	}
	if block.Kind != "current" {
		n, err := a.count(a.section + line)
		if err != nil || n > limit {
			return false, err
		}
	}
	n, err := a.count(a.out.Payload + line)
	if err != nil || n > a.budget.Total {
		return false, err
	}
	a.section += line
	a.out.Payload += line
	if block.Kind != "current" {
		a.out.History = append(a.out.History, block.Items...)
	}
	a.out.Units = n
	for _, v := range block.Items {
		a.included[v.TurnRef] = true
		if !v.ExpiresAt.IsZero() && (a.out.ValidUntil.IsZero() || v.ExpiresAt.Before(a.out.ValidUntil)) {
			a.out.ValidUntil = v.ExpiresAt
		}
	}
	return true, nil
}

// Assemble takes the current final separately from completed turns. A deadline
// can return an already measured prefix with ctx.Err(); changed or expired
// evidence invalidates the whole snapshot. No meter runs under the window lock.
func (w *Window) Assemble(ctx context.Context, current Turn, b WindowBudget) (out Assembly, err error) {
	if b.Total <= 0 || b.Priority < 0 || b.Recent < 0 || b.Topics < 0 || b.Segment < 0 || len(b.Required) > maxRecent+maxPinned+maxHints ||
		!ids(current.ID) || current.Revision < 1 || !isText(current.User, maxTurnUnits) {
		if turnSize(current) > maxTurnUnits {
			return Assembly{Clarify: true}, ErrCapacity
		}
		return Assembly{}, ErrInvalid
	}
	old, version := w.lookup(current.ID)
	if old.Revision > current.Revision || old.Revision == current.Revision && (old.Partial || old.User != current.User) {
		return Assembly{Clarify: true}, ErrConflict
	}
	if old.Revision == current.Revision && !old.ExpiresAt.IsZero() && (current.ExpiresAt.IsZero() || old.ExpiresAt.Before(current.ExpiresAt)) {
		current.ExpiresAt = old.ExpiresAt
	}
	if expired(current.ExpiresAt) {
		return Assembly{}, ErrDenied
	}
	out.owner, out.Version = w, version
	defer func() {
		if out.Payload != "" && !w.Valid(out) {
			out = Assembly{Clarify: true}
			err = ErrConflict
			return
		}
		out.Clarify = out.Clarify || err != nil
		// Priority changes admission, never the order of a correction and its source.
		slices.SortFunc(out.History, func(x, y Citation) int { return cmp.Compare(x.sequence, y.sequence) })
	}()
	current.Played = ""
	a := assembler{ctx: ctx, budget: b, out: &out, included: make(map[TurnRef]bool)}
	ok, err := a.add(Block{Kind: "current", Items: []Citation{current.citation()}}, b.Total)
	if err != nil {
		return out, err
	}
	if !ok {
		return Assembly{Clarify: true}, ErrCapacity
	}
	view, partial := w.view(current.User)
	out.Omitted += partial
	slices.Reverse(view.Recent)
	slices.Reverse(view.Priority)
	refs := slices.Clone(b.Required)
	for _, set := range [][]Turn{view.Recent, view.Priority} {
		for _, t := range set {
			if t.Priority && t.ID != current.ID {
				refs = append(refs, t.citation().TurnRef)
			}
		}
	}
	for _, ref := range refs {
		if a.included[ref] {
			continue
		}
		v, found := w.Evidence(ref)
		if !found || v.Partial || ref.ID == current.ID {
			out.Clarify = true
			out.Omitted++
			continue
		}
		ok, err = a.add(Block{Kind: "priority", Items: []Citation{v}}, b.Priority)
		if !ok {
			out.Clarify = true
			out.Omitted++
		}
		if err != nil {
			return out, err
		}
	}
	if view.Clarify {
		out.Clarify = true
		out.Omitted++
	}
	if out.Clarify {
		return out, nil
	}
	for _, t := range view.Recent {
		v := t.citation()
		if t.ID == current.ID || a.included[v.TurnRef] {
			continue
		}
		ok, err = a.add(Block{Kind: "recent", Items: []Citation{v}}, b.Recent)
		if err != nil {
			return out, err
		}
		if !ok {
			out.Omitted++
		}
	}
	err = a.topics(view.Summaries, current.ID)
	return out, err
}

// Group only consecutive, closed turns of one topic. Shrink the group, never
// a quotation, when a segment or total budget would be exceeded.
func (a *assembler) topics(hints []Summary, current string) error {
	for len(hints) > 0 {
		head := hints[0]
		var items []Citation
		for i, h := range hints {
			if i == 4 || h.Topic != head.Topic || h.order+uint64(i) != head.order || h.TurnID == current || a.included[h.citation().TurnRef] {
				break
			}
			items = append(items, h.citation())
		}
		if len(items) == 0 {
			hints = hints[1:]
			continue
		}
		for len(items) > 0 {
			ordered := slices.Clone(items)
			slices.Reverse(ordered)
			ok, err := a.add(Block{Kind: "topic", Topic: head.Topic, Items: ordered}, a.budget.Topics)
			if err != nil {
				return err
			}
			if ok {
				break
			}
			items = items[:len(items)-1]
		}
		if len(items) == 0 {
			a.out.Omitted++
		}
		hints = hints[max(1, len(items)):]
	}
	return nil
}
