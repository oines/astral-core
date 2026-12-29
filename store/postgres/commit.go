package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	core "github.com/oines/astral-core"
	"github.com/oines/astral-core/store/internal/branchdelete"
	"github.com/oines/astral-core/store/internal/pending"
)

// Writers serialize only within a rollout. Read state in the next statement
// (READ COMMITTED): a concurrent writer may have committed while we waited.
const lockRolloutSQL = `SELECT id,seq FROM astral_core.rollouts WHERE namespace_key=$2 AND
	id=(SELECT rollout FROM astral_core.sessions WHERE namespace_key=$2 AND id=$1) FOR UPDATE`

func lockRollout(ctx context.Context, tx scopedTx, session string) (string, uint64, error) {
	var id string
	var seq uint64
	err := tx.QueryRow(ctx, lockRolloutSQL, session, tx.key).Scan(&id, &seq)
	return id, seq, err
}

func (s *Store) Commit(ctx context.Context, id string, c core.Commit) (receipt core.Receipt, err error) {
	if id == "" || c.ID == core.ForkCommitID || len(c.Entries)+len(c.Attempts) == 0 {
		return receipt, core.ErrInvalid
	}

	// READ COMMITTED takes a new snapshot for each statement in the
	// batch, so the second read sees any writer we waited for.
	b := s.begin(pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	var lock *pgx.QueuedQuery
	if len(c.Entries) > 0 && c.Entries[0].Created != nil {
		created := c.Entries[0].Created
		if created.Projection != nil || created.RolloutID == "" {
			return receipt, core.ErrCorrupt
		}
		b.Queue("INSERT INTO astral_core.rollouts(namespace_key,id,seq) VALUES($1,$2,0) ON CONFLICT DO NOTHING", s.key, created.RolloutID)
		lock = b.Queue("SELECT id,seq FROM astral_core.rollouts WHERE namespace_key=$1 AND id=$2 FOR UPDATE", s.key, created.RolloutID)
	} else {
		lock = b.Queue(lockRolloutSQL, id, s.key)
	}
	var rollout string
	var seq uint64
	lock.QueryRow(func(row pgx.Row) error {
		err := row.Scan(&rollout, &seq)
		if errors.Is(err, pgx.ErrNoRows) {
			return core.ErrCorrupt
		}
		return err
	})
	var raw []byte
	var hashes []string
	var old core.Receipt
	b.Queue(`SELECT s.rollout,s.state,s.hashes,s.version,coalesce(c.version,0),coalesce(c.digest,''),coalesce(c.first_seq,0),coalesce(c.last_seq,0)
			FROM astral_core.sessions s LEFT JOIN astral_core.receipts c ON c.namespace_key=s.namespace_key AND c.session_id=s.id AND c.id=$3
			WHERE s.namespace_key=$1 AND s.id=$2`, s.key, id, c.ID).QueryRow(func(row pgx.Row) error {
		var owner string
		err := row.Scan(&owner, &raw, &hashes, &old.CurrentVersion, &old.Version, &old.Digest, &old.FirstSequence, &old.LastSequence)
		if errors.Is(err, pgx.ErrNoRows) {
			if seq == 0 {
				return nil
			}
			return core.ErrConflict
		}
		if err == nil && owner != rollout {
			return core.ErrConflict
		}
		return err
	})
	queued := queuePending(b, s.key, id, c.Entries)
	err = s.transaction(ctx, b, func(tx scopedTx) error {
		var state core.RuntimeState
		changes := newChanges()
		if seq != 0 {
			if old.Version != 0 {
				digest, err := c.Digest()
				if err != nil {
					return err
				}
				if old.Digest != digest {
					return core.ErrConflict
				}
				old.CommitID = c.ID
				receipt = old
				return nil
			}
			var err error
			state, err = readState(ctx, tx, id, raw)
			if err != nil {
				return err
			}
			if state.Version != old.CurrentVersion || state.RolloutID != rollout {
				return core.ErrCorrupt
			}
			changes.remove(hashes)
		}
		if c.ExpectedVersion != state.Version {
			return core.ErrConflict
		}
		confirmed, r, err := core.AssignCommit(c, seq+1)
		if err != nil {
			return err
		}
		next, records, err := core.ReduceBorrowed(state, confirmed)
		if err != nil {
			return err
		}
		if next.SessionID != id || next.RolloutID != rollout {
			return core.ErrCorrupt
		}
		if err = validatePending(ctx, tx, id, confirmed.Entries, queued); err != nil {
			return err
		}
		receipt = r
		return persist(ctx, tx, changes, next, confirmed, records, r)
	})
	return
}

// Preload only touched identities in the initial batch, after the rollout
// lock. The backend-independent validator runs after Reduce has verified
// all entry payloads and queue counts.
func queuePending(b *pgx.Batch, key []byte, id string, entries []core.Entry) map[string]core.InputKind {
	var ids []string
	for _, e := range entries {
		if e.Input != nil {
			ids = append(ids, e.Input.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	values := make(map[string]core.InputKind, len(ids))
	b.Queue(`SELECT key,input_kind FROM astral_core.pending
		WHERE namespace_key=$1 AND session_id=$2 AND kind=$3 AND key=ANY($4)`, key, id, string(core.EntryInputQueued), ids).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var key string
			var kind core.InputKind
			if err := rows.Scan(&key, &kind); err != nil {
				return err
			}
			values[key] = kind
		}
		return rows.Err()
	})
	return values
}

func validatePending(ctx context.Context, tx scopedTx, id string, entries []core.Entry, values map[string]core.InputKind) error {
	for _, e := range entries {
		if e.Compaction != nil {
			var ok bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM astral_core.entries e JOIN astral_core.sessions s ON e.namespace_key=s.namespace_key AND e.rollout=s.rollout
				WHERE s.namespace_key=$3 AND s.id=$1 AND e.id=$2 AND e.projection IS NOT NULL)`, id, e.Compaction.ThroughID, tx.key).Scan(&ok)
			if err != nil {
				return err
			}
			if !ok {
				return core.ErrCorrupt
			}
		}
	}
	if values == nil {
		return nil
	}
	return pending.Validate(entries, func(key string) (core.InputKind, bool, error) {
		kind, ok := values[key]
		return kind, ok, nil
	})
}

func persist(ctx context.Context, tx scopedTx, changes *changes, state core.RuntimeState, c core.Commit, records []core.Record, r core.Receipt) error {
	var batch pgx.Batch
	id, rollout := state.SessionID, state.RolloutID
	hashes := []string{}
	raw, _, err := changes.encode(state, state12, &hashes)
	if err != nil {
		return err
	}
	var lastRun []byte
	if state.LastRun != nil {
		lastRun, err = project(state.LastRun, run12)
		if err != nil {
			return err
		}
	}
	if c.ExpectedVersion == 0 {
		batch.Queue(`INSERT INTO astral_core.sessions(namespace_key,id,rollout,version,state,hashes,head,config,unresolved,approval,last_run)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, tx.key, id, rollout, state.Version, raw, hashes, state.Branch.HeadID, state.Branch.ConfigurationID, len(state.Branch.Unresolved) > 0, state.HasPendingApproval(), lastRun)
	} else {
		batch.Queue(`UPDATE astral_core.sessions SET version=$3,state=$4,hashes=$5,head=$6,config=$7,unresolved=$8,approval=$9,last_run=$10
			WHERE namespace_key=$1 AND id=$2`, tx.key, id, state.Version, raw, hashes, state.Branch.HeadID, state.Branch.ConfigurationID, len(state.Branch.Unresolved) > 0, state.HasPendingApproval(), lastRun)
	}
	if r.LastSequence != 0 {
		batch.Queue("UPDATE astral_core.rollouts SET seq=$2 WHERE namespace_key=$3 AND id=$1", rollout, r.LastSequence, tx.key)
	}
	batch.Queue("INSERT INTO astral_core.receipts(namespace_key,session_id,id,version,digest,first_seq,last_seq) VALUES($7,$1,$2,$3,$4,$5,$6)", id, r.CommitID, r.Version, r.Digest, r.FirstSequence, r.LastSequence, tx.key)
	// A message clears all approvals. Coalesce repeated clears until a
	// later entry in this commit can introduce another pending approval.
	clearApprovals := true
	for _, record := range records {
		e := record.Entry
		hashes := []string{}
		payload, size, err := changes.encode(e, entry12, &hashes)
		if err != nil {
			return err
		}
		logicalSize := len(`{"entry":}`) + size
		var projection, selection []byte
		var stamp any
		if record.Projection != nil {
			stamp = e.Time.Format(time.RFC3339Nano)
			projection, size, err = changes.encode(record.Projection, projection12, &hashes)
			if err != nil {
				return err
			}
			logicalSize += len(`,"projection":`) + size
		}
		if e.Configuration != nil {
			selection, err = project(e.Configuration.Selection, selection12)
			if err != nil {
				return err
			}
		}
		batch.Queue(`INSERT INTO astral_core.entries(namespace_key,rollout,id,seq,writer,parent,kind,reference,payload,projection,logical_size,hashes,links,entry_time,selection)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`, tx.key, rollout, e.ID, e.Sequence, e.SessionID, e.ParentID, string(e.Kind), core.Reference(e), payload, projection, logicalSize, hashes, branchdelete.RecordLinks(record), stamp, selection)
		if e.Kind == core.EntryApprovalRequested {
			clearApprovals = true
		} else if e.Kind == core.EntryMessage && clearApprovals {
			batch.Queue("DELETE FROM astral_core.pending WHERE namespace_key=$1 AND session_id=$2 AND kind=$3", tx.key, id, string(core.EntryApprovalRequested))
			clearApprovals = false
		}
		queueEntry(&batch, tx.key, e)
	}
	seen := map[string]bool{}
	for _, m := range c.Attempts {
		if seen[m.ID] {
			return core.ErrCorrupt
		}
		seen[m.ID] = true
		if err = saveAttempt(ctx, tx, &batch, changes, state, m, records, c.Entries); err != nil {
			return err
		}
	}
	if err = changes.apply(ctx, tx, &batch); err != nil {
		return err
	}
	return tx.finish(ctx, &batch)
}

func saveAttempt(ctx context.Context, tx scopedTx, b *pgx.Batch, changes *changes, s core.RuntimeState, m core.AttemptMutation, records []core.Record, entries []core.Entry) error {
	var previous *core.ModelAttempt
	if m.Create == nil {
		var raw []byte
		var hashes []string
		err := tx.QueryRow(ctx, "SELECT payload,hashes FROM astral_core.attempts WHERE namespace_key=$3 AND session_id=$1 AND id=$2", s.SessionID, m.ID, tx.key).Scan(&raw, &hashes)
		if errors.Is(err, pgx.ErrNoRows) {
			return core.ErrCorrupt
		}
		if err != nil {
			return err
		}
		if err = readValue(ctx, tx, raw, attempt12, &previous); err != nil {
			return err
		}
		changes.remove(hashes)
	}
	a, err := core.ApplyAttemptMutation(previous, m, entries)
	if err != nil {
		return err
	}
	if a.SessionID != s.SessionID || a.Input.RolloutID != s.RolloutID {
		return core.ErrCorrupt
	}
	if m.Create != nil {
		var head *core.Projection
		for _, r := range records {
			if r.Entry.ID == a.Input.HeadID {
				head = r.Projection
				break
			}
		}
		if head == nil {
			var raw []byte
			err := tx.QueryRow(ctx, "SELECT projection FROM astral_core.entries WHERE namespace_key=$3 AND rollout=$1 AND id=$2", s.RolloutID, a.Input.HeadID, tx.key).Scan(&raw)
			if errors.Is(err, pgx.ErrNoRows) {
				return core.ErrCorrupt
			}
			if err != nil {
				return err
			}
			p, err := unpack(raw)
			if err != nil || json.Unmarshal(p.Body, &head) != nil {
				return core.ErrCorrupt
			}
		}
		if head == nil || !head.Complete() || head.ConfigurationID != a.Input.ConfigurationID {
			return core.ErrCorrupt
		}
	}
	hashes := []string{}
	raw, n, err := changes.encode(a, attempt12, &hashes)
	if err != nil {
		return err
	}
	links := branchdelete.AttemptLinks(a, s.RolloutID)
	if m.Create != nil {
		b.Queue("INSERT INTO astral_core.attempts(namespace_key,session_id,id,version,purpose,payload,logical_size,hashes,links) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)", tx.key, a.SessionID, a.ID, a.Version, a.Purpose, raw, n, hashes, links)
	} else {
		b.Queue("UPDATE astral_core.attempts SET payload=$3,logical_size=$4,hashes=$5,links=$6 WHERE namespace_key=$7 AND session_id=$1 AND id=$2", a.SessionID, a.ID, raw, n, hashes, links, tx.key)
	}
	return nil
}

// Queue transitions are ordered with their immutable entries in one batch.
func queueEntry(b *pgx.Batch, key []byte, e core.Entry) {
	id := e.SessionID
	queued, approval := string(core.EntryInputQueued), string(core.EntryApprovalRequested)
	if e.InputID != "" && (e.Kind == core.EntryMessage || e.Kind == core.EntryContext) {
		b.Queue("UPDATE astral_core.inputs SET entry_id=$4 WHERE namespace_key=$1 AND session_id=$2 AND id=$3 AND (entry_id='' OR $5)", key, id, e.InputID, e.ID, e.Kind == core.EntryMessage)
	}
	switch e.Kind {
	case core.EntryInputQueued, core.EntryInputRequeued:
		if e.Kind == core.EntryInputQueued {
			b.Queue("INSERT INTO astral_core.inputs(namespace_key,session_id,id,kind,queue_id,state,accepted_at) VALUES($1,$2,$3,$4,$5,$6,$7)", key, id, e.Input.ID, string(e.Input.Kind), e.ID, string(core.InputPending), e.Time.Format(time.RFC3339Nano))
		} else {
			b.Queue("UPDATE astral_core.inputs SET kind=$4,queue_id=$5,state=$6 WHERE namespace_key=$1 AND session_id=$2 AND id=$3", key, id, e.Input.ID, string(e.Input.Kind), e.ID, string(core.InputPending))
		}
		b.Queue("INSERT INTO astral_core.pending(namespace_key,session_id,kind,key,input_kind,owner_id,seq,entry_id) VALUES($1,$2,$3,$4,$5,'',$6,$7)", key, id, queued, e.Input.ID, string(e.Input.Kind), e.Sequence, e.ID)
	case core.EntryApprovalRequested:
		b.Queue("INSERT INTO astral_core.pending(namespace_key,session_id,kind,key,input_kind,owner_id,seq,entry_id) VALUES($1,$2,$3,$4,'',$5,$6,$7)", key, id, approval, e.Approval.ID, e.Approval.ExecutionID, e.Sequence, e.ID)
	case core.EntryInputCleared, core.EntryInputConsumed:
		if e.Input == nil {
			for _, kind := range e.Clear.Kinds {
				b.Queue("UPDATE astral_core.inputs SET state=$5 WHERE namespace_key=$1 AND session_id=$2 AND kind=$3 AND state=$4", key, id, string(kind), string(core.InputPending), string(core.InputCleared))
				b.Queue("DELETE FROM astral_core.pending WHERE namespace_key=$1 AND session_id=$2 AND kind=$3 AND input_kind=$4", key, id, queued, string(kind))
			}
			return
		}
		state := core.InputCleared
		if e.Kind == core.EntryInputConsumed {
			state = core.InputApplied
		}
		b.Queue("UPDATE astral_core.inputs SET state=$4 WHERE namespace_key=$1 AND session_id=$2 AND id=$3", key, id, e.Input.ID, string(state))
		b.Queue("DELETE FROM astral_core.pending WHERE namespace_key=$1 AND session_id=$2 AND kind=$3 AND key=$4", key, id, queued, e.Input.ID)
	case core.EntryApprovalDecided:
		b.Queue("DELETE FROM astral_core.pending WHERE namespace_key=$1 AND session_id=$2 AND kind=$3 AND key=$4", key, id, approval, e.Approval.ID)
	case core.EntryToolResult, core.EntryToolResolution, core.EntryToolControl, core.EntryToolUnresolved:
		b.Queue("DELETE FROM astral_core.pending WHERE namespace_key=$1 AND session_id=$2 AND kind=$3 AND owner_id=$4", key, id, approval, e.Tool.Invocation.ExecutionID)
	}
}
