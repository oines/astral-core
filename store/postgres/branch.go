package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/internal/branchdelete"
)

// Lock a target even before it has a session row. This serializes retries and
// maintenance across different handles (and processes) sharing the namespace.
func (s *Store) lockTarget(ctx context.Context, tx pgx.Tx, id string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,1))", s.schema+":"+id)
	return err
}

func (s *Store) Fork(ctx context.Context, r core.ForkRequest) (state core.RuntimeState, err error) {
	if err = core.ValidateFork(r); err != nil {
		return
	}
	err = s.write(ctx, func(tx pgx.Tx) error {
		if err := s.lockTarget(ctx, tx, r.TargetID); err != nil {
			return err
		}
		var raw []byte
		err := tx.QueryRow(ctx, "SELECT state FROM sessions WHERE id=$1", r.TargetID).Scan(&raw)
		if err == nil {
			state, err = readState(ctx, tx, r.TargetID, raw)
			if err != nil {
				return err
			}
			digest, err := r.Digest()
			if err != nil {
				return err
			}
			if state.Creation.ForkDigest != digest {
				return core.ErrConflict
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		rollout, seq, err := lockRollout(ctx, tx, r.SourceID)
		if err != nil {
			return err
		}
		if rollout != r.SourceRolloutID {
			return core.ErrNotFound
		}
		// Recheck the source after locking its rollout. Another owner could
		// have deleted the branch while leaving sibling cursors untouched.
		var head core.Record
		head.Entry.ID = r.HeadID
		err = tx.QueryRow(ctx, `SELECT e.seq,e.projection FROM sessions s JOIN entries e ON e.rollout=s.rollout
			WHERE s.id=$1 AND s.rollout=$2 AND e.id=$3 AND e.projection IS NOT NULL`, r.SourceID, rollout, r.HeadID).Scan(&head.Entry.Sequence, &raw)
		if err != nil {
			return err
		}
		if err = readValue(ctx, tx, raw, projection12, &head.Projection); err != nil {
			return err
		}
		if r.Mode == core.ForkDetached {
			seq = head.Entry.Sequence
		}
		commit, next, records, receipt, err := core.PrepareFork(r, head, seq+1)
		if err != nil {
			return err
		}
		changes := newChanges()
		if r.Mode == core.ForkDetached {
			if _, err = tx.Exec(ctx, "INSERT INTO rollouts(id,seq) VALUES($1,$2)", next.RolloutID, seq); err != nil {
				return err
			}
			// Copy the immutable ancestor chain entirely inside PostgreSQL.
			// No intermediate cursor is visible, even if the client dies.
			if err = changes.count(ctx, tx, `WITH RECURSIVE path AS (
				SELECT id,parent,seq FROM entries WHERE rollout=$1 AND id=$2
				UNION ALL
				SELECT e.id,e.parent,e.seq FROM path p CROSS JOIN LATERAL (SELECT id,parent,seq FROM entries WHERE rollout=$1 AND id=p.parent AND seq<p.seq LIMIT 1) e
			), copied AS (
				INSERT INTO entries(rollout,id,seq,writer,parent,kind,reference,payload,projection,logical_size,hashes,links)
				SELECT $3,e.id,e.seq,e.writer,e.parent,e.kind,e.reference,e.payload,e.projection,e.logical_size,e.hashes,e.links
				FROM path p JOIN entries e ON e.rollout=$1 AND e.id=p.id RETURNING hashes
			) SELECT unnest(hashes),count(*) FROM copied GROUP BY 1`, rollout, r.HeadID, next.RolloutID); err != nil {
				return err
			}
		}
		if err = persist(ctx, tx, changes, next, commit, records, receipt); err != nil {
			return err
		}
		state = next
		return nil
	})
	return
}

func (c *changes) count(ctx context.Context, tx pgx.Tx, query string, args ...any) error {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var n int64
		if err = rows.Scan(&key, &n); err != nil {
			return err
		}
		c.delta[key] += n
	}
	return rows.Err()
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	return s.write(ctx, func(tx pgx.Tx) error {
		if err := s.lockTarget(ctx, tx, id); err != nil {
			return err
		}
		rollout, _, err := lockRollout(ctx, tx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var current, shared bool
		if err = tx.QueryRow(ctx, `SELECT bool_or(id=$2),bool_or(id<>$2) FROM sessions WHERE rollout=$1`, rollout, id).Scan(&current, &shared); err != nil {
			return err
		}
		if !current {
			return nil
		}
		if shared {
			return core.ErrConflict
		}
		return remove(ctx, tx, rollout, nil, nil)
	})
}

// DeleteBranch reads structural metadata only. The same dependency visitor
// used by SQLite populated links when the records were inserted.
func (s *Store) DeleteBranch(ctx context.Context, r core.BranchDeleteRequest) (result core.BranchDeleteResult, err error) {
	if err = branchdelete.Validate(r); err != nil {
		return
	}
	err = s.write(ctx, func(tx pgx.Tx) error {
		rollout := r.RolloutID
		if r.SessionID != "" {
			if err := s.lockTarget(ctx, tx, r.SessionID); err != nil {
				return err
			}
			var err error
			rollout, _, err = lockRollout(ctx, tx, r.SessionID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		} else {
			result.RolloutID = rollout
			var id string
			err := tx.QueryRow(ctx, "SELECT id FROM rollouts WHERE id=$1 FOR UPDATE", rollout).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		states := map[string]core.RuntimeState{}
		rows, err := tx.Query(ctx, "SELECT id,state FROM sessions WHERE rollout=$1", rollout)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var raw []byte
			if err = rows.Scan(&id, &raw); err != nil {
				return err
			}
			p, err := unpack(raw)
			var state core.RuntimeState
			if err != nil || json.Unmarshal(p.Body, &state) != nil || state.SessionID != id || state.RolloutID != rollout {
				return core.ErrCorrupt
			}
			states[id] = state
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if r.SessionID != "" {
			if _, ok := states[r.SessionID]; !ok {
				return nil
			}
		}
		rows, err = tx.Query(ctx, "SELECT id,parent,writer,projection IS NOT NULL FROM entries WHERE rollout=$1", rollout)
		if err != nil {
			return err
		}
		nodes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[branchdelete.Node])
		if err != nil {
			return err
		}
		plan, err := branchdelete.Build(r, rollout, states, nodes)
		if err != nil {
			return err
		}
		result = plan.Result()
		if plan.Entire {
			return remove(ctx, tx, rollout, nil, nil)
		}
		if len(plan.Entries)+len(plan.Sessions) == 0 {
			return nil
		}
		for id, state := range states {
			if !plan.Sessions[id] {
				if err = plan.State(state); err != nil {
					return err
				}
			}
		}
		entries := slices.Collect(maps.Keys(plan.Entries))
		if entries == nil {
			entries = []string{}
		}
		sessions := result.SessionIDs
		var used bool
		err = tx.QueryRow(ctx, `WITH survivors AS (SELECT id FROM sessions WHERE rollout=$1 AND NOT (id=ANY($2)))
			SELECT EXISTS(
				SELECT FROM entries WHERE rollout=$1 AND NOT (id=ANY($3)) AND links && $3
				UNION ALL SELECT FROM attempts WHERE session_id IN (SELECT id FROM survivors) AND links && $3
				UNION ALL SELECT FROM pending WHERE session_id IN (SELECT id FROM survivors) AND entry_id=ANY($3)
				UNION ALL SELECT FROM inputs WHERE session_id IN (SELECT id FROM survivors) AND (queue_id=ANY($3) OR entry_id=ANY($3))
			)`, rollout, sessions, entries).Scan(&used)
		if err != nil {
			return err
		}
		if used {
			return core.ErrConflict
		}
		return remove(ctx, tx, rollout, sessions, entries)
	})
	if err != nil {
		return core.BranchDeleteResult{}, err
	}
	return result, nil
}

// nil IDs select the entire rollout; empty arrays select no rows. Explicit
// session deletes cascade to receipts, inputs, pending and attempts.
func remove(ctx context.Context, tx pgx.Tx, rollout string, sessions, entries []string) error {
	changes := newChanges()
	if err := changes.count(ctx, tx, `WITH targets AS (
		SELECT id,hashes FROM sessions WHERE rollout=$1 AND ($2::text[] IS NULL OR id=ANY($2))
	), owners AS (
		SELECT hashes FROM entries WHERE rollout=$1 AND ($3::text[] IS NULL OR id=ANY($3))
		UNION ALL SELECT hashes FROM targets
		UNION ALL SELECT hashes FROM attempts WHERE session_id IN (SELECT id FROM targets)
	) SELECT unnest(hashes),-count(*) FROM owners GROUP BY 1`, rollout, sessions, entries); err != nil {
		return err
	}
	if err := changes.apply(ctx, tx); err != nil {
		return err
	}
	if sessions == nil {
		_, err := tx.Exec(ctx, "DELETE FROM rollouts WHERE id=$1", rollout)
		return err
	}
	var b pgx.Batch
	b.Queue("DELETE FROM entries WHERE rollout=$1 AND id=ANY($2)", rollout, entries)
	b.Queue("DELETE FROM sessions WHERE rollout=$1 AND id=ANY($2)", rollout, sessions)
	return tx.SendBatch(ctx, &b).Close()
}
