package postgres

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	core "github.com/oines/astral-core"
)

//go:generate env ASTRAL_GENERATE_POSTGRES_CODEC=1 go test . -run ^TestFrozenPayloadCodec$ -count=1

// changes is per write, never a persistent cache. A new owner contributes
// once per distinct hash per encoded field group. Removing an owner subtracts
// exactly the persisted array, including any shared entry/projection hashes.
type changes struct {
	delta  map[string]int64
	bodies map[string][]byte
}

func newChanges() *changes { return &changes{make(map[string]int64), make(map[string][]byte)} }
func (c *changes) encode(value any, shape *field12, hashes *[]string) ([]byte, int, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, 0, err
	}
	packed, blobs, err := encode12(raw, shape)
	if err != nil {
		return nil, 0, err
	}
	for hash, data := range blobs {
		c.delta[hash]++
		c.bodies[hash] = data
		*hashes = append(*hashes, hash)
	}
	return packed, len(raw), nil
}

func (c *changes) remove(hashes []string) {
	for _, hash := range hashes {
		c.delta[hash]--
	}
}

// Only transfer bodies that are not already present. Lock existing keys in
// sorted order, including the last reference on deletion. Concurrent first
// writers of a missing key converge via ON CONFLICT. Repairs and failed
// transactions cannot expose references separately from their bytes.
func (c *changes) apply(ctx context.Context, tx pgx.Tx) error {
	keys := slices.Sorted(maps.Keys(c.delta))
	if len(keys) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, "SELECT hash,refs FROM payloads WHERE hash=ANY($1) ORDER BY hash FOR UPDATE", keys)
	if err != nil {
		return err
	}
	defer rows.Close()
	var remove, update []string
	var counts []int64
	for rows.Next() {
		var hash string
		var n int64
		if err = rows.Scan(&hash, &n); err != nil {
			return err
		}
		change := c.delta[hash]
		delete(c.delta, hash)
		switch {
		case n+change < 0:
			return core.ErrCorrupt
		case n+change == 0:
			remove = append(remove, hash)
		case change != 0:
			update = append(update, hash)
			counts = append(counts, n+change)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	var b pgx.Batch
	if len(remove) > 0 {
		b.Queue("DELETE FROM payloads WHERE hash=ANY($1)", remove)
	}
	if len(update) > 0 {
		b.Queue("UPDATE payloads p SET refs=c.n FROM unnest($1::text[],$2::bigint[]) c(hash,n) WHERE p.hash=c.hash", update, counts)
	}
	for _, hash := range keys {
		if n, missing := c.delta[hash]; missing {
			data := c.bodies[hash]
			if n <= 0 || len(data) == 0 {
				return core.ErrCorrupt
			}
			b.Queue("INSERT INTO payloads(hash,refs,data) VALUES($1,$2,$3) ON CONFLICT(hash) DO UPDATE SET refs=payloads.refs+EXCLUDED.refs", hash, n, data)
		}
	}
	if b.Len() == 0 {
		return nil
	}
	return tx.SendBatch(ctx, &b).Close()
}

// Decode a whole logical page with a single payload lookup in the same snapshot.
func hydrate(ctx context.Context, tx pgx.Tx, packs []packed12) (map[string][]byte, error) {
	blobs := map[string][]byte{}
	var keys []string
	for i := range packs {
		for _, r := range packs[i].Refs {
			if _, ok := blobs[r.Hash]; !ok {
				keys = append(keys, r.Hash)
				blobs[r.Hash] = nil
			}
		}
	}
	if len(keys) == 0 {
		return blobs, nil
	}
	rows, err := tx.Query(ctx, "SELECT hash,data FROM payloads WHERE hash=ANY($1)", keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := 0
	for rows.Next() {
		var hash string
		var data []byte
		if err = rows.Scan(&hash, &data); err != nil {
			return nil, err
		}
		if hash12(data) != hash {
			return nil, core.ErrCorrupt
		}
		blobs[hash] = data
		found++
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if found != len(keys) {
		return nil, core.ErrCorrupt
	}
	return blobs, nil
}

func unpack(raw []byte) (packed12, error) {
	var p packed12
	if json.Unmarshal(raw, &p) != nil || len(p.Body) == 0 {
		return p, core.ErrCorrupt
	}
	return p, nil
}

func decode(p packed12, shape *field12, blobs map[string][]byte, target any) (int, error) {
	raw, err := decode12(p, shape, blobs)
	if err != nil || json.Unmarshal(raw, target) != nil {
		return 0, core.ErrCorrupt
	}
	return len(raw), nil
}

func readValue(ctx context.Context, tx pgx.Tx, raw []byte, shape *field12, value any) error {
	p, err := unpack(raw)
	if err != nil {
		return err
	}
	blobs, err := hydrate(ctx, tx, []packed12{p})
	if err != nil {
		return err
	}
	_, err = decode(p, shape, blobs, value)
	return err
}
