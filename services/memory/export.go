package memory

import (
	"context"
	"encoding/json"
	"slices"
)

const maxExportBytes = 256 << 10

// Export returns the owner's current visible facts as an in-memory JSON array.
// Exports larger than 256 KiB return ErrCapacity without a partial result.
func (e *Engine) Export(ctx context.Context, s Scope) ([]byte, error) {
	if !slices.Contains(s.Actions, "memory.export") {
		return nil, ErrDenied
	}
	// Inspect checks the management grant before and after its partition read.
	if check := s.Check; check != nil {
		s.Check = func(action string) error {
			if err := check(action); err != nil {
				return err
			}
			return check("memory.export")
		}
	}
	facts, err := e.Inspect(ctx, s)
	if err != nil {
		return nil, err
	}
	if facts == nil {
		facts = []Fact{}
	}
	data, err := json.Marshal(facts)
	if err != nil {
		return nil, ErrStorage
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) > maxExportBytes {
		return nil, ErrCapacity
	}
	return data, nil
}
