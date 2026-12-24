package memory

import (
	"context"
	"slices"
	"strconv"
)

const maxRecords = 1024
const maxEncodedBytes = 4 << 20

func (p *partition) quota() error {
	rows, err := p.Query("SELECT count(*)>?,coalesce(sum(length(blob)),0)>? FROM m1_records WHERE space=? AND state!='forgotten'", maxRecords, maxEncodedBytes, p.name)
	if err != nil {
		return err
	}
	if rows[0][0] == "1" || rows[0][1] == "1" {
		return ErrCapacity
	}
	return nil
}

type Inventory struct {
	Hot, Cold, Protected, Expired int
	EncodedBytes                  int64
}

// Compact removes expired evidence and cools a verified, redundant record by
// releasing only its search postings. The encrypted authority remains on the
// same disk. No capacity rule deletes evidence or bypasses retention.
func (e *Engine) Compact(ctx context.Context, s Scope, hotLimit int) (Inventory, error) {
	if hotLimit < 1 || hotLimit > maxRecords {
		return Inventory{}, ErrInvalid
	}
	var stats Inventory
	err := e.within(ctx, s, "memory.manage", true, func(p *partition) error {
		rows, err := p.Query("SELECT id,version,blob FROM m1_records WHERE space=? AND state!='forgotten' ORDER BY written,id", p.name)
		if err != nil {
			return err
		}
		for _, row := range rows {
			r, err := p.unseal(row[0], row[1], row[2])
			if err != nil {
				return err
			}
			before := len(r.Sources)
			r.Sources = slices.DeleteFunc(r.Sources, func(src evidence) bool { return !src.Until.After(p.now) })
			if len(r.Sources) == before {
				continue
			}
			stats.Expired += before - len(r.Sources)
			p.seq++
			if err = p.save(r); err != nil {
				return err
			}
		}
		if stats.Expired > 0 {
			p.invalidate = true
			if _, err = p.Exec("UPDATE m1_spaces SET seq=? WHERE space=?", p.seq, p.name); err != nil {
				return err
			}
		}
		rows, err = p.Query("SELECT id,hot,protected,length(blob) FROM m1_records WHERE space=? AND state!='forgotten' ORDER BY written,id", p.name)
		if err != nil {
			return err
		}
		var removable []string
		for _, row := range rows {
			size, err := strconv.ParseInt(row[3], 10, 64)
			if err != nil {
				return err
			}
			stats.EncodedBytes += size
			if row[2] == "1" {
				stats.Protected++
			}
			if row[1] == "0" {
				stats.Cold++
				continue
			}
			stats.Hot++
			if row[2] == "0" {
				removable = append(removable, row[0])
			}
		}
		if stats.Hot*100 < 85*hotLimit {
			return nil
		}
		for _, id := range removable {
			if stats.Hot*100 <= 65*hotLimit {
				break
			}
			if _, err = p.Exec("DELETE FROM m1_words WHERE space=? AND id=?", p.name, id); err != nil {
				return err
			}
			if _, err = p.Exec("UPDATE m1_records SET hot=0 WHERE space=? AND id=?", p.name, id); err != nil {
				return err
			}
			stats.Cold++
			stats.Hot--
		}
		return nil
	})
	if err != nil {
		return Inventory{}, err
	}
	if stats.Expired > 0 {
		e.resetWindows(s)
	}
	return stats, nil
}

func (e *Engine) Warm(ctx context.Context, s Scope, id string) error {
	return e.within(ctx, s, "memory.manage", true, func(p *partition) error {
		r, state, err := p.get(id)
		if err != nil {
			return err
		}
		if _, visible := r.visible(p, false); !visible || state != "live" {
			return ErrDenied
		}
		changed, err := p.Exec("UPDATE m1_records SET hot=1 WHERE space=? AND id=? AND hot=0", p.name, id)
		if err != nil || changed == 0 {
			return err
		}
		return p.index(r)
	})
}
