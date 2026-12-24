package memory

import (
	"context"
	"strconv"
)

type Cleanup struct {
	CleanupID string `json:"cleanup_id"`
	Watermark int64  `json:"watermark"`
	State     string `json:"state"`
}

// Cleanup looks up a Forget receipt by its original request ID in the caller's
// private management scope. A committed receipt is pending until there is
// evidence of cleanup beyond the authority's live data.
func (e *Engine) Cleanup(ctx context.Context, s Scope, requestID string) (Cleanup, error) {
	if !ids(requestID) {
		return Cleanup{}, ErrInvalid
	}
	var watermark int64
	err := e.within(ctx, s, "memory.manage", false, func(p *partition) error {
		rows, err := p.Query("SELECT watermark FROM m1_cleanup WHERE space=? AND request=?", p.name, p.tag("forget", requestID))
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return ErrDenied
		}
		watermark, err = strconv.ParseInt(rows[0][0], 10, 64)
		return err
	})
	if err != nil {
		return Cleanup{}, err
	}
	return Cleanup{CleanupID: requestID, Watermark: watermark, State: "pending"}, nil
}

// VerifyLocalDeletion lets a restore host check an original Forget from its
// trusted deletion list before admitting the restored partition. It only proves
// the local logical tombstone and index state, never backup or peer erasure.
func (e *Engine) VerifyLocalDeletion(ctx context.Context, s Scope, d Deletion) error {
	return e.within(ctx, s, "memory.manage", false, func(p *partition) error {
		rows, err := p.Query(`SELECT 1 FROM m1_cleanup c JOIN m1_requests r
 ON c.space=r.space AND c.request=r.request
 WHERE c.space=? AND c.request=? AND r.digest=? AND c.watermark<=?`,
			p.name, p.tag("forget", d.RequestID), p.tag("input", d), p.seq)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return ErrConflict
		}
		if d.FactID != "" {
			rows, err = p.Query(`SELECT 1 FROM m1_records r
 WHERE space=? AND id=? AND state='forgotten' AND blob=''
 AND NOT EXISTS(SELECT 1 FROM m1_words WHERE space=r.space AND id=r.id)
 AND NOT EXISTS(SELECT 1 FROM m1_sources WHERE space=r.space AND id=r.id)`, p.name, d.FactID)
		} else {
			rows, err = p.Query(`SELECT 1 FROM m1_revoked r
 WHERE space=? AND source=?
 AND NOT EXISTS(SELECT 1 FROM m1_sources WHERE space=r.space AND source=r.source)`, p.name, p.tag("source", d.SourceID))
		}
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return ErrConflict
		}
		return nil
	})
}
