package memory

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"
)

type evidence struct {
	EventID, SourceID, TurnID, Text string
	Revision                        int64
	Until                           time.Time
}

func support(ev Event, quote string) evidence {
	return evidence{EventID: ev.EventID, SourceID: ev.SourceID, TurnID: ev.TurnID, Revision: ev.Revision, Until: ev.RetainUntil, Text: quote}
}

type record struct {
	ID, Key, Value, Kind string
	Version              int64
	Corrected, Blocked   bool
	Pending              string `json:",omitempty"`
	Sources              []evidence
}

func (r record) protected() bool {
	return r.Corrected || r.Blocked || len(r.Sources) < 2 || strings.ContainsAny(r.Value, "不禁止仅限勿")
}

func (r record) visible(p *partition, cold bool) (Fact, bool) {
	for _, src := range r.Sources {
		if src.Until.After(p.now) && slices.Contains(p.scope.Sources, src.SourceID) {
			return Fact{ID: r.ID, Key: r.Key, Value: r.Value, Kind: r.Kind, Version: r.Version, EventID: src.EventID, SourceID: src.SourceID, TurnID: src.TurnID, Revision: src.Revision, Evidence: src.Text, RetainUntil: src.Until, Cold: cold, Protected: r.protected()}, true
		}
	}
	return Fact{}, false
}

func (p *partition) get(id string) (record, string, error) {
	rows, err := p.Query("SELECT version,state,blob FROM m1_records WHERE space=? AND id=?", p.name, id)
	if err != nil || len(rows) == 0 {
		return record{}, "", err
	}
	row := rows[0]
	if row[1] == "forgotten" {
		return record{}, row[1], nil
	}
	r, err := p.unseal(id, row[0], row[2])
	return r, row[1], err
}

func (p *partition) sourceOK(source string) error {
	rows, e := p.Query("SELECT 1 FROM m1_revoked WHERE space=? AND source=?", p.name, p.tag("source", source))
	if e != nil {
		return e
	}
	if len(rows) > 0 {
		return ErrDenied
	}
	return nil
}

func (p *partition) save(r record) error {
	r.Version++
	r.Pending = ""
	state := "live"
	blob := ""
	if len(r.Sources) == 0 {
		state = "forgotten"
	} else {
		if r.Blocked {
			state = "blocked"
		}
		var err error
		blob, err = p.seal(r)
		if err != nil {
			return err
		}
	}
	if _, err := p.Exec(`INSERT INTO m1_records(space,id,version,state,protected,hot,written,blob) VALUES(?,?,?,?,?,1,?,?)
   ON CONFLICT(space,id) DO UPDATE SET version=excluded.version,state=excluded.state,protected=excluded.protected,
   hot=1,written=excluded.written,blob=excluded.blob`, p.name, r.ID, r.Version, state, r.protected(), p.seq, blob); err != nil {
		return err
	}
	for _, q := range []string{"DELETE FROM m1_words WHERE space=? AND id=?", "DELETE FROM m1_sources WHERE space=? AND id=?"} {
		if _, e := p.Exec(q, p.name, r.ID); e != nil {
			return e
		}
	}
	for _, src := range r.Sources {
		if _, e := p.Exec("INSERT INTO m1_sources(space,source,id) VALUES(?,?,?)", p.name, p.tag("source", src.SourceID), r.ID); e != nil {
			return e
		}
	}
	if state == "live" {
		return p.index(r)
	}
	return nil
}

// Keep the original compare version and request tag until publication.
func (p *partition) saveHold(r record) error {
	blob, err := p.seal(r)
	if err != nil {
		return err
	}
	_, err = p.Exec("UPDATE m1_records SET state='blocked',protected=1,blob=? WHERE space=? AND id=?", blob, p.name, r.ID)
	return err
}

func (p *partition) savePruned(r record, source string) error {
	if r.Pending == "" {
		return p.save(r)
	}
	if err := p.saveHold(r); err != nil {
		return err
	}
	_, err := p.Exec("DELETE FROM m1_sources WHERE space=? AND source=? AND id=?", p.name, p.tag("source", source), r.ID)
	return err
}

func (p *partition) apply(ev Event, c candidate, id string, revised bool) error {
	r, state, err := p.get(id)
	if err != nil || state == "forgotten" {
		return err
	}
	if state == "" {
		r = record{ID: id, Key: c.key, Kind: c.kind, Value: c.value}
	}
	pruned := revised && r.pruneRevision(ev)
	if state == "blocked" || r.Corrected && r.Value != c.value {
		if pruned {
			return p.savePruned(r, ev.SourceID)
		}
		return nil
	}
	if pruned && len(r.Sources) == 0 && !r.Corrected {
		r.Value = c.value
	}
	if r.Value != c.value {
		r.Blocked = true
		p.invalidate = true
		return p.save(r)
	}
	for _, src := range r.Sources {
		if src.SourceID == ev.SourceID {
			if pruned {
				return p.save(r)
			}
			return nil
		}
	}
	if len(r.Sources) >= 64 {
		return ErrCapacity
	}
	r.Sources = append(r.Sources, support(ev, c.evidence))
	return p.save(r)
}

func (r *record) pruneRevision(ev Event) bool {
	before := len(r.Sources)
	r.Sources = slices.DeleteFunc(r.Sources, func(src evidence) bool {
		return src.SourceID == ev.SourceID && src.TurnID == ev.TurnID && src.Revision < ev.Revision
	})
	return len(r.Sources) < before
}

func (p *partition) rememberRevision(source, turn string, revision int64) error {
	key := p.tag("turn", []string{source, turn})
	_, err := p.Exec(`INSERT INTO m1_turns(space,turn,revision) VALUES(?,?,?)
 ON CONFLICT(space,turn) DO UPDATE SET revision=max(revision,excluded.revision)`, p.name, key, revision)
	return err
}

func (p *partition) checkRevision(ev Event) (bool, error) {
	rows, err := p.Query("SELECT revision FROM m1_turns WHERE space=? AND turn=?", p.name, p.tag("turn", []string{ev.SourceID, ev.TurnID}))
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return false, p.rememberRevision(ev.SourceID, ev.TurnID, ev.Revision)
	}
	last, err := strconv.ParseInt(rows[0][0], 10, 64)
	if err != nil {
		return false, err
	}
	if ev.Revision < last {
		return false, ErrConflict
	}
	if ev.Revision == last {
		return false, nil
	}
	return true, p.rememberRevision(ev.SourceID, ev.TurnID, ev.Revision)
}

func (p *partition) dropOmittedEvidence(ev Event, keys []string) error {
	rows, err := p.Query("SELECT id FROM m1_sources WHERE space=? AND source=?", p.name, p.tag("source", ev.SourceID))
	if err != nil {
		return err
	}
	for _, row := range rows {
		if slices.Contains(keys, row[0]) {
			continue
		}
		r, _, err := p.get(row[0])
		if err != nil {
			return err
		}
		if r.pruneRevision(ev) {
			if err := p.savePruned(r, ev.SourceID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *partition) factID(kind, key string) string {
	return p.tag("fact", []string{kind, normalize(key)})
}

func (p *partition) resolveKey(id string) (string, error) {
	rows, err := p.Query("SELECT id FROM m1_fact_keys WHERE space=? AND key_id=?", p.name, id)
	if err != nil || len(rows) == 0 {
		return id, err
	}
	return rows[0][0], nil
}

func (p *partition) bindPreference(r record, value string) error {
	if r.Kind != "preference" || r.Key != "偏好" && !strings.HasPrefix(r.Key, "偏好.") ||
		!preference.MatchString("我喜欢"+value) {
		return nil
	}
	key := p.factID(r.Kind, "偏好."+value)
	target, err := p.resolveKey(key)
	if err != nil || target == r.ID {
		return err
	}
	if target != key {
		return ErrConflict
	}
	if _, state, err := p.get(key); err != nil {
		return err
	} else if state != "" {
		return ErrConflict
	}
	_, err = p.Exec("INSERT INTO m1_fact_keys(space,key_id,id) VALUES(?,?,?)", p.name, key, r.ID)
	return err
}

func (e *Engine) Ingest(ctx context.Context, s Scope, ev Event) ([]Fact, error) {
	if !ev.valid(s, e.now()) {
		return nil, ErrDenied
	}
	candidates := extract(ev.Text)
	var out []Fact
	err := e.within(ctx, s, "memory.write", true, func(p *partition) error {
		if !ev.RetainUntil.After(p.now) {
			return ErrDenied
		}
		if err := p.sourceOK(ev.SourceID); err != nil {
			return err
		}
		revised, err := p.checkRevision(ev)
		if err != nil {
			return err
		}
		fresh, err := p.begin("ingest", ev.EventID, ev)
		if err != nil {
			return err
		}

		keys := make([]string, len(candidates))
		for i, c := range candidates {
			keys[i] = p.factID(c.kind, c.key)
			if strings.HasPrefix(c.key, "偏好.") {
				keys[i], err = p.resolveKey(keys[i])
				if err != nil {
					return err
				}
			}
			if fresh {
				if err = p.apply(ev, c, keys[i], revised); err != nil {
					return err
				}
			}
		}
		if revised {
			p.invalidate = true
			if err := p.dropOmittedEvidence(ev, keys); err != nil {
				return err
			}
		}
		// A second assertion in the same event can make the first ambiguous.
		for i, id := range keys {
			if slices.Contains(keys[:i], id) {
				continue
			}
			r, state, err := p.get(id)
			if err != nil {
				return err
			}
			if state != "live" || r.Value != candidates[i].value {
				continue
			}
			if fact, ok := r.visible(p, false); ok {
				out = append(out, fact)
			}
		}
		if fresh {
			return p.quota()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
