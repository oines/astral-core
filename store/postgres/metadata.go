package postgres

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"

	core "github.com/oines/astral-core"
)

var _ core.SessionMetadataReader = (*Store)(nil)

// Projections belong to the same physical row as the source field. Reuse
// its exact grammar and hashes, so projections never own a second body.
var selection12 = entry12.fields["configuration"].fields["selection"]

func project(value any, shape *field12) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	packed, _, err := encode12(raw, shape)
	return packed, err
}

// ReadSessionMetadata reads a directory page at one snapshot. Neither join
// selects entry payloads. Only the selection and last run can require bodies.
func (s *Store) ReadSessionMetadata(ctx context.Context, ids []string) (map[string]core.SessionMetadata, error) {
	out := make(map[string]core.SessionMetadata, len(ids))
	b := s.begin(pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	var keys []string
	var packs []packed12
	b.Queue(`SELECT s.id,s.rollout,s.version,s.head,s.config,s.unresolved,s.approval,
			COALESCE(h.entry_time,''),c.selection,s.last_run
			FROM astral_core.sessions s
			LEFT JOIN astral_core.entries h ON h.namespace_key=s.namespace_key AND h.rollout=s.rollout AND h.id=s.head
			LEFT JOIN astral_core.entries c ON c.namespace_key=s.namespace_key AND c.rollout=s.rollout AND c.id=s.config
			WHERE s.namespace_key=$1 AND s.id=ANY($2)`, s.key, ids).Query(func(rows pgx.Rows) error {
		var err error
		for rows.Next() {
			var id, stamp string
			var selection, run []byte
			var m core.SessionMetadata
			if err := rows.Scan(&id, &m.RolloutID, &m.Version, &m.HeadID, &m.ConfigurationID, &m.HasUnresolved, &m.HasPendingApproval, &stamp, &selection, &run); err != nil {
				return err
			}
			m.HeadTime, err = time.Parse(time.RFC3339Nano, stamp)
			if err != nil || m.RolloutID == "" || m.Version == 0 || m.HeadID == "" || m.ConfigurationID == "" {
				m.Err = core.ErrCorrupt
			}
			choice, err := unpack(selection)
			if err != nil {
				m.Err = err
			}
			var last packed12
			if run != nil {
				last, err = unpack(run)
				if err != nil {
					m.Err = err
				}
			}
			if m.Err == nil {
				keys = append(keys, id)
				packs = append(packs, choice, last)
			}
			out[id] = m
		}
		return rows.Err()
	})
	err := s.transaction(ctx, b, func(tx scopedTx) error {
		blobs, err := hydrate(ctx, tx, packs)
		if err != nil {
			return err
		}
		for i, id := range keys {
			m := out[id]
			if _, err := decode(packs[i*2], selection12, blobs, &m.Selection); err != nil || m.Selection.Validate() != nil {
				m.Err = core.ErrCorrupt
			} else if last := packs[i*2+1]; len(last.Body) > 0 {
				_, m.Err = decode(last, run12, blobs, &m.LastRun)
			}
			out[id] = m
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
