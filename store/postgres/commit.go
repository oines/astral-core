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
func lockRollout(ctx context.Context, tx pgx.Tx, session string) (string, uint64, error) {
	var id string
	var seq uint64
	err := tx.QueryRow(ctx, `SELECT id,seq FROM rollouts WHERE id=(SELECT rollout FROM sessions WHERE id=$1) FOR UPDATE`, session).Scan(&id, &seq)
	return id, seq, err
}

func (s *Store) Commit(ctx context.Context, id string, c core.Commit) (receipt core.Receipt, err error) {
	if id == "" || c.ID == core.ForkCommitID || len(c.Entries)+len(c.Attempts) == 0 {
		return receipt, core.ErrInvalid
	}
	err = s.write(ctx, func(tx pgx.Tx) error {
		rollout, seq, err := lockRollout(ctx, tx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			if len(c.Entries) == 0 || c.Entries[0].Created == nil || c.Entries[0].Created.Projection != nil || c.Entries[0].Created.RolloutID == "" {
				return core.ErrCorrupt
			}
			rollout = c.Entries[0].Created.RolloutID
			if _, err = tx.Exec(ctx, "INSERT INTO rollouts(id,seq) VALUES($1,0) ON CONFLICT DO NOTHING", rollout); err != nil {
				return err
			}
			// A concurrent initial commit may have claimed the same rollout.
			err = tx.QueryRow(ctx, "SELECT seq FROM rollouts WHERE id=$1 FOR UPDATE", rollout).Scan(&seq)
		}
		if err != nil {
			return err
		}
		var state core.RuntimeState
		changes := newChanges()
		if seq != 0 {
			var raw []byte
			var hashes []string
			var old core.Receipt
			err = tx.QueryRow(ctx, `SELECT s.state,s.hashes,s.version,coalesce(c.version,0),coalesce(c.digest,''),coalesce(c.first_seq,0),coalesce(c.last_seq,0)
			FROM sessions s LEFT JOIN receipts c ON c.session_id=s.id AND c.id=$2 WHERE s.id=$1 AND s.rollout=$3`, id, c.ID, rollout).Scan(&raw, &hashes, &old.CurrentVersion, &old.Version, &old.Digest, &old.FirstSequence, &old.LastSequence)
			if errors.Is(err, pgx.ErrNoRows) {
				return core.ErrConflict
			}
			if err != nil {
				return err
			}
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
		if err = validatePending(ctx, tx, id, confirmed.Entries); err != nil {
			return err
		}
		receipt = r
		return persist(ctx, tx, changes, next, confirmed, records, r)
	})
	return
}

// Fetch only touched pending identities, then let the same validator as the
// other stores check ordered consume, clear and requeue transitions.
func validatePending(ctx context.Context, tx pgx.Tx, id string, entries []core.Entry) error {
	var keys []string
	for _, e := range entries {
		if e.Input != nil {
			keys = append(keys, e.Input.ID)
		}
		if e.Compaction != nil {
			var ok bool
			err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM entries e JOIN sessions s ON e.rollout=s.rollout
				WHERE s.id=$1 AND e.id=$2 AND e.projection IS NOT NULL)`, id, e.Compaction.ThroughID).Scan(&ok)
			if err != nil {
				return err
			}
			if !ok {
				return core.ErrCorrupt
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT key,input_kind FROM pending WHERE session_id=$1 AND kind=$2 AND key=ANY($3)`, id, string(core.EntryInputQueued), keys)
	if err != nil {
		return err
	}
	defer rows.Close()
	values := map[string]core.InputKind{}
	for rows.Next() {
		var key string
		var kind core.InputKind
		if err = rows.Scan(&key, &kind); err != nil {
			return err
		}
		values[key] = kind
	}
	if err = rows.Err(); err != nil {
		return err
	}
	return pending.Validate(entries, func(key string) (core.InputKind, bool, error) {
		kind, ok := values[key]
		return kind, ok, nil
	})
}

func persist(ctx context.Context, tx pgx.Tx, changes *changes, state core.RuntimeState, c core.Commit, records []core.Record, r core.Receipt) error {
	var batch pgx.Batch
	id, rollout := state.SessionID, state.RolloutID
	hashes := []string{}
	raw, _, err := changes.encode(state, state12, &hashes)
	if err != nil {
		return err
	}
	if c.ExpectedVersion == 0 {
		batch.Queue("INSERT INTO sessions(id,rollout,version,state,hashes) VALUES($1,$2,$3,$4,$5)", id, rollout, state.Version, raw, hashes)
	} else {
		batch.Queue("UPDATE sessions SET version=$2,state=$3,hashes=$4 WHERE id=$1", id, state.Version, raw, hashes)
	}
	if r.LastSequence != 0 {
		batch.Queue("UPDATE rollouts SET seq=$2 WHERE id=$1", rollout, r.LastSequence)
	}
	batch.Queue("INSERT INTO receipts(session_id,id,version,digest,first_seq,last_seq) VALUES($1,$2,$3,$4,$5,$6)", id, r.CommitID, r.Version, r.Digest, r.FirstSequence, r.LastSequence)
	for _, record := range records {
		e := record.Entry
		hashes := []string{}
		payload, size, err := changes.encode(e, entry12, &hashes)
		if err != nil {
			return err
		}
		logicalSize := len(`{"entry":}`) + size
		var projection []byte
		if record.Projection != nil {
			projection, size, err = changes.encode(record.Projection, projection12, &hashes)
			if err != nil {
				return err
			}
			logicalSize += len(`,"projection":`) + size
		}
		batch.Queue(`INSERT INTO entries(rollout,id,seq,writer,parent,kind,reference,payload,projection,logical_size,hashes,links)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, rollout, e.ID, e.Sequence, e.SessionID, e.ParentID, string(e.Kind), core.Reference(e), payload, projection, logicalSize, hashes, branchdelete.RecordLinks(record))
		queueEntry(&batch, e)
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
	if err = changes.apply(ctx, tx); err != nil {
		return err
	}
	return tx.SendBatch(ctx, &batch).Close()
}

func saveAttempt(ctx context.Context, tx pgx.Tx, b *pgx.Batch, changes *changes, s core.RuntimeState, m core.AttemptMutation, records []core.Record, entries []core.Entry) error {
	var previous *core.ModelAttempt
	if m.Create == nil {
		var raw []byte
		var hashes []string
		err := tx.QueryRow(ctx, "SELECT payload,hashes FROM attempts WHERE session_id=$1 AND id=$2", s.SessionID, m.ID).Scan(&raw, &hashes)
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
			err := tx.QueryRow(ctx, "SELECT projection FROM entries WHERE rollout=$1 AND id=$2", s.RolloutID, a.Input.HeadID).Scan(&raw)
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
		b.Queue("INSERT INTO attempts(session_id,id,version,purpose,payload,logical_size,hashes,links) VALUES($1,$2,$3,$4,$5,$6,$7,$8)", a.SessionID, a.ID, a.Version, a.Purpose, raw, n, hashes, links)
	} else {
		b.Queue("UPDATE attempts SET payload=$3,logical_size=$4,hashes=$5,links=$6 WHERE session_id=$1 AND id=$2", a.SessionID, a.ID, raw, n, hashes, links)
	}
	return nil
}

// Queue transitions are ordered with their immutable entries in one batch.
func queueEntry(b *pgx.Batch, e core.Entry) {
	id := e.SessionID
	queued, approval := string(core.EntryInputQueued), string(core.EntryApprovalRequested)
	if e.InputID != "" && (e.Kind == core.EntryMessage || e.Kind == core.EntryContext) {
		b.Queue("UPDATE inputs SET entry_id=$3 WHERE session_id=$1 AND id=$2 AND (entry_id='' OR $4)", id, e.InputID, e.ID, e.Kind == core.EntryMessage)
	}
	switch e.Kind {
	case core.EntryInputQueued, core.EntryInputRequeued:
		if e.Kind == core.EntryInputQueued {
			b.Queue("INSERT INTO inputs(session_id,id,kind,queue_id,state,accepted_at) VALUES($1,$2,$3,$4,$5,$6)", id, e.Input.ID, string(e.Input.Kind), e.ID, string(core.InputPending), e.Time.Format(time.RFC3339Nano))
		} else {
			b.Queue("UPDATE inputs SET kind=$3,queue_id=$4,state=$5 WHERE session_id=$1 AND id=$2", id, e.Input.ID, string(e.Input.Kind), e.ID, string(core.InputPending))
		}
		b.Queue("INSERT INTO pending(session_id,kind,key,input_kind,owner_id,seq,entry_id) VALUES($1,$2,$3,$4,'',$5,$6)", id, queued, e.Input.ID, string(e.Input.Kind), e.Sequence, e.ID)
	case core.EntryApprovalRequested:
		b.Queue("INSERT INTO pending(session_id,kind,key,input_kind,owner_id,seq,entry_id) VALUES($1,$2,$3,'',$4,$5,$6)", id, approval, e.Approval.ID, e.Approval.ExecutionID, e.Sequence, e.ID)
	case core.EntryInputCleared, core.EntryInputConsumed:
		if e.Input == nil {
			for _, kind := range e.Clear.Kinds {
				b.Queue("UPDATE inputs SET state=$4 WHERE session_id=$1 AND kind=$2 AND state=$3", id, string(kind), string(core.InputPending), string(core.InputCleared))
				b.Queue("DELETE FROM pending WHERE session_id=$1 AND kind=$2 AND input_kind=$3", id, queued, string(kind))
			}
			return
		}
		state := core.InputCleared
		if e.Kind == core.EntryInputConsumed {
			state = core.InputApplied
		}
		b.Queue("UPDATE inputs SET state=$3 WHERE session_id=$1 AND id=$2", id, e.Input.ID, string(state))
		b.Queue("DELETE FROM pending WHERE session_id=$1 AND kind=$2 AND key=$3", id, queued, e.Input.ID)
	case core.EntryApprovalDecided:
		b.Queue("DELETE FROM pending WHERE session_id=$1 AND kind=$2 AND key=$3", id, approval, e.Approval.ID)
	case core.EntryToolResult, core.EntryToolResolution, core.EntryToolControl, core.EntryToolUnresolved:
		b.Queue("DELETE FROM pending WHERE session_id=$1 AND kind=$2 AND owner_id=$3", id, approval, e.Tool.Invocation.ExecutionID)
	case core.EntryMessage:
		b.Queue("DELETE FROM pending WHERE session_id=$1 AND kind=$2", id, approval)
	}
}
