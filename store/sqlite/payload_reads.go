package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	core "github.com/oines/astral-core"
)

// Keep runtime reads independent of the frozen hydrate used by schema 12.
type pageHydration struct {
	packs     []packed12
	blobs     map[string][]byte
	remaining map[string]int
}

// Prepare hydration for only the selected page. One indexed query per bounded hash batch avoids
// a database round trip for every field. Callers close their initial rows first
// and keep this lookup in the same read snapshot.
func prepareHydration(ctx context.Context, tx *sql.Tx, values []packedValue) (*pageHydration, error) {
	packs := make([]packed12, len(values))
	remaining := map[string]int{}
	for i, value := range values {
		if len(value.raw) == 0 {
			continue
		}
		if json.Unmarshal(value.raw, &packs[i]) != nil || len(packs[i].Body) == 0 {
			return nil, core.ErrCorrupt
		}
		for _, ref := range packs[i].Refs {
			remaining[ref.Hash]++
		}
	}
	blobs := make(map[string][]byte, len(remaining))
	keys := make([]any, 0, len(remaining))
	for hash := range remaining {
		keys = append(keys, hash)
	}
	for start := 0; start < len(keys); start += 200 {
		end := min(start+200, len(keys))
		args := keys[start:end]
		rows, err := tx.QueryContext(ctx, `SELECT hash,byte_length,bytes FROM payloads WHERE hash IN (`+strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var hash string
			var length int
			var raw []byte
			if err = rows.Scan(&hash, &length, &raw); err != nil {
				rows.Close()
				return nil, err
			}
			if length != len(raw) || hash12(raw) != hash {
				rows.Close()
				return nil, fmt.Errorf("%w: invalid payload bytes", core.ErrCorrupt)
			}
			blobs[hash] = raw
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	if len(blobs) != len(remaining) {
		return nil, fmt.Errorf("%w: missing payload", core.ErrCorrupt)
	}
	return &pageHydration{packs: packs, blobs: blobs, remaining: remaining}, nil
}

func (h *pageHydration) decode(index int, shape *field12) ([]byte, error) {
	pack := h.packs[index]
	h.packs[index] = packed12{}
	if len(pack.Body) == 0 {
		return nil, nil
	}
	raw, err := decode12(pack, shape, h.blobs)
	if err != nil {
		return nil, err
	}
	// The current item is fully decoded. A shared blob remains live only
	// until the last field in the selected page has read it.
	for _, ref := range pack.Refs {
		if count := h.remaining[ref.Hash]; count == 1 {
			delete(h.remaining, ref.Hash)
			delete(h.blobs, ref.Hash)
		} else {
			h.remaining[ref.Hash] = count - 1
		}
	}
	return raw, nil
}

func hydrateRuntime(ctx context.Context, tx *sql.Tx, values ...packedValue) ([][]byte, error) {
	h, err := prepareHydration(ctx, tx, values)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, len(values))
	for i, value := range values {
		raw, err := h.decode(i, value.shape)
		if err != nil {
			return nil, err
		}
		out[i] = raw
	}
	return out, nil
}

func decodeRuntimeValue(ctx context.Context, tx *sql.Tx, raw []byte, shape *field12, value any) error {
	decoded, err := hydrateRuntime(ctx, tx, packedValue{raw, shape})
	if err != nil {
		return err
	}
	if err = json.Unmarshal(decoded[0], value); err != nil {
		return core.ErrCorrupt
	}
	return nil
}

func readRuntimeState(ctx context.Context, tx *sql.Tx, raw []byte, id string) (core.RuntimeState, error) {
	decoded, err := hydrateRuntime(ctx, tx, packedValue{raw, state12})
	if err != nil {
		return core.RuntimeState{}, err
	}
	return decodeState(decoded[0], id)
}
