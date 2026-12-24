package memory

import (
	"context"
	"slices"
	"strings"
)

func (e *Engine) Correct(ctx context.Context, s Scope, c Correction) (Fact, error) {
	if !ids(c.RequestID, c.FactID) || c.ExpectedVersion < 1 || !isText(c.Value, 256) || !strings.Contains(c.Event.Text, c.Value) || sensitive.MatchString(c.Event.Text) || tentative.MatchString(c.Event.Text) {
		return Fact{}, ErrInvalid
	}
	if !c.Event.valid(s, e.now()) {
		return Fact{}, ErrDenied
	}
	var out Fact
	var held, publish, disputed bool
	err := e.within(ctx, s, "memory.manage", true, func(p *partition) error {
		if !c.Event.RetainUntil.After(p.now) {
			return ErrDenied
		}
		if err := p.sourceOK(c.Event.SourceID); err != nil {
			return err
		}
		fresh, err := p.begin("correct", c.RequestID, c)
		if err != nil {
			return err
		}
		r, state, err := p.get(c.FactID)
		if err != nil {
			return err
		}
		fact, visible := r.visible(p, false)
		request := p.tag("correct", c.RequestID)
		pending := !fresh && r.Pending == request
		// A revision can remove the last old source after the hold was accepted.
		if !visible && !(pending && len(r.Sources) == 0) {
			return ErrDenied
		}
		if !fresh {
			if pending {
				publish = true
				return nil
			}
			if state != "live" || r.Version != c.ExpectedVersion+1 || r.Value != c.Value {
				return ErrConflict
			}
			out = fact
			return nil
		}
		if r.Version != c.ExpectedVersion {
			if r.Blocked {
				return ErrConflict
			}
			r.Blocked = true
			p.invalidate = true
			held, disputed = true, true
			return p.save(r)
		}
		r.Blocked, r.Pending = true, request
		p.invalidate = true
		held, publish = true, true
		return p.saveHold(r)
	})
	if err != nil {
		return Fact{}, err
	}
	if held {
		e.resetWindows(s)
	}
	if disputed {
		return Fact{}, ErrConflict
	}
	if !publish {
		return out, nil
	}
	published := false
	err = e.within(ctx, s, "memory.manage", true, func(p *partition) error {
		if !c.Event.RetainUntil.After(p.now) {
			return ErrDenied
		}
		if err := p.sourceOK(c.Event.SourceID); err != nil {
			return err
		}
		r, state, err := p.get(c.FactID)
		if err != nil {
			return err
		}
		fact, visible := r.visible(p, false)
		pending := r.Pending == p.tag("correct", c.RequestID)
		if !visible && !(pending && len(r.Sources) == 0) {
			return ErrDenied
		}
		if state == "live" && r.Version == c.ExpectedVersion+1 && r.Value == c.Value {
			out = fact
			return nil
		}
		if r.Version != c.ExpectedVersion || !pending {
			return ErrConflict
		}
		if err := p.bindPreference(r, c.Value); err != nil {
			return err
		}
		r.Value = c.Value
		if strings.HasPrefix(r.Key, "偏好.") {
			r.Key = "偏好"
		}
		r.Corrected = true
		r.Blocked = false
		// The old statement is not evidence for the new value.
		r.Sources = []evidence{support(c.Event, c.Value)}
		if err := p.save(r); err != nil {
			return err
		}
		r.Version++
		out, _ = r.visible(p, false)
		published = true
		return nil
	})
	if err != nil {
		return Fact{}, err
	}
	if published {
		e.resetWindows(s)
	}
	return out, nil
}

func (e *Engine) Forget(ctx context.Context, s Scope, d Deletion) error {
	if !ids(d.RequestID) || (d.SourceID == "") == (d.FactID == "") {
		return ErrInvalid
	}
	if d.SourceID != "" && (!ids(d.SourceID) || d.ExpectedVersion != 0) || d.FactID != "" && (!ids(d.FactID) || d.ExpectedVersion <= 0) {
		return ErrInvalid
	}
	changed := false
	err := e.within(ctx, s, "memory.manage", true, func(p *partition) error {
		fresh, err := p.begin("forget", d.RequestID, d)
		if err != nil || !fresh {
			return err
		}
		if err := p.forget(d); err != nil {
			return err
		}
		if _, err := p.Exec("INSERT INTO m1_cleanup(space,request,watermark) VALUES(?,?,?)", p.name, p.tag("forget", d.RequestID), p.seq); err != nil {
			return err
		}
		changed = true
		p.invalidate = true
		return nil
	})
	if err == nil && changed {
		e.resetWindows(s)
	}
	return err
}

func (p *partition) forget(d Deletion) error {
	if d.FactID != "" {
		r, _, err := p.get(d.FactID)
		if err != nil {
			return err
		}
		if _, ok := r.visible(p, false); !ok {
			return ErrDenied
		}
		if r.Version != d.ExpectedVersion {
			return ErrConflict
		}
		r.Sources = nil
		return p.save(r)
	}
	if !slices.Contains(p.scope.Sources, d.SourceID) {
		return ErrDenied
	}
	root := p.tag("source", d.SourceID)
	if _, err := p.Exec("INSERT OR IGNORE INTO m1_revoked(space,source) VALUES(?,?)", p.name, root); err != nil {
		return err
	}
	rows, err := p.Query("SELECT id FROM m1_sources WHERE space=? AND source=?", p.name, root)
	if err != nil {
		return err
	}
	for _, row := range rows {
		r, _, err := p.get(row[0])
		if err != nil {
			return err
		}
		r.Sources = slices.DeleteFunc(r.Sources, func(src evidence) bool { return src.SourceID == d.SourceID || !src.Until.After(p.now) })
		if err := p.save(r); err != nil {
			return err
		}
	}
	return nil
}

// Inspect returns the currently usable evidence to the authenticated owner.
// Missing, inaccessible and expired records are not distinguishable here.
func (e *Engine) Inspect(ctx context.Context, s Scope) ([]Fact, error) {
	var out []Fact
	err := e.within(ctx, s, "memory.manage", false, func(p *partition) error {
		rows, err := p.Query("SELECT id,version,blob,hot FROM m1_records WHERE space=? AND state='live' ORDER BY written DESC,id", p.name)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			r, err := p.unseal(row[0], row[1], row[2])
			if err != nil {
				return err
			}
			if f, ok := r.visible(p, row[3] == "0"); ok {
				out = append(out, f)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	now := e.now()
	return slices.DeleteFunc(out, func(f Fact) bool { return !f.RetainUntil.After(now) }), nil
}

// Pending returns opaque conflict handles for a private management view.
// An unresolved value must never appear as a usable fact in Recall.
func (e *Engine) Pending(ctx context.Context, s Scope) (map[string]int64, error) {
	pending := map[string]int64{}
	err := e.within(ctx, s, "memory.manage", false, func(p *partition) error {
		rows, err := p.Query("SELECT id,version,blob FROM m1_records WHERE space=? AND state='blocked'", p.name)
		if err != nil {
			return err
		}
		for _, row := range rows {
			r, err := p.unseal(row[0], row[1], row[2])
			if err != nil {
				return err
			}
			if _, ok := r.visible(p, false); ok {
				pending[r.ID] = r.Version
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return pending, nil
}
