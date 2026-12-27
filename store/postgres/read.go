package postgres

import (
	"context"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	core "github.com/oines/astral-core"
)

func readState(ctx context.Context, tx scopedTx, id string, raw []byte) (core.RuntimeState, error) {
	var s core.RuntimeState
	if err := readValue(ctx, tx, raw, state12, &s); err != nil {
		return s, err
	}
	if !core.SupportsFormat(s.FormatVersion) {
		return s, core.ErrUnsupportedFormat
	}
	if s.SessionID != id || s.RolloutID == "" || s.Version == 0 {
		return s, core.ErrCorrupt
	}
	return s, nil
}

// The first query shares a round trip with BEGIN. Keep the snapshot for
// optional hydration, including when the last payload reference is removed.
func (s *Store) readRow(ctx context.Context, query string, args, dest []any, decode func(scopedTx) error) error {
	b := s.begin(pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	// A missing input is the normal case on admission. Returning ErrNoRows
	// from a pgx batch callback invalidates the whole batch's statement cache.
	var scanErr error
	b.Queue(query, args...).QueryRow(func(row pgx.Row) error {
		scanErr = row.Scan(dest...)
		return nil
	})
	if decode == nil {
		b.Queue("COMMIT")
	}
	return s.transaction(ctx, b, func(tx scopedTx) error {
		if scanErr != nil || decode == nil {
			return scanErr
		}
		return decode(tx)
	})
}

func (s *Store) LoadState(ctx context.Context, id string) (state core.RuntimeState, err error) {
	var raw []byte
	err = s.readRow(ctx, "SELECT state FROM astral_core.sessions WHERE namespace_key=$2 AND id=$1", []any{id, s.key}, []any{&raw}, func(tx scopedTx) error {
		state, err = readState(ctx, tx, id, raw)
		return err
	})
	return
}
func (s *Store) LookupCommit(ctx context.Context, id, key string) (r core.Receipt, err error) {
	r.CommitID = key
	err = s.readRow(ctx, `SELECT c.version,c.digest,c.first_seq,c.last_seq,s.version
		FROM astral_core.receipts c JOIN astral_core.sessions s ON s.namespace_key=c.namespace_key AND c.session_id=s.id
		WHERE c.namespace_key=$1 AND c.session_id=$2 AND c.id=$3`,
		[]any{s.key, id, key}, []any{&r.Version, &r.Digest, &r.FirstSequence, &r.LastSequence, &r.CurrentVersion}, nil)
	return
}
func (s *Store) LookupInput(ctx context.Context, id, key string) (r core.InputReceipt, err error) {
	var raw []byte
	var accepted string
	err = s.readRow(ctx, `SELECT e.payload,i.accepted_at,i.state,i.entry_id
			FROM astral_core.inputs i JOIN astral_core.sessions s ON s.namespace_key=i.namespace_key AND s.id=i.session_id LEFT JOIN astral_core.entries e ON e.namespace_key=s.namespace_key AND e.rollout=s.rollout AND e.id=i.queue_id
			WHERE i.namespace_key=$3 AND i.session_id=$1 AND i.id=$2`, []any{id, key, s.key}, []any{&raw, &accepted, &r.State, &r.EntryID}, func(tx scopedTx) error {
		var e core.Entry
		if err := readValue(ctx, tx, raw, entry12, &e); err != nil {
			return err
		}
		if e.Input == nil || e.SessionID != id || e.Input.ID != key {
			return core.ErrCorrupt
		}
		r.InputRecord = *e.Input
		r.AcceptedAt, err = time.Parse(time.RFC3339Nano, accepted)
		return err
	})
	return
}

func (s *Store) GetAttempt(ctx context.Context, id, key string) (a core.ModelAttempt, err error) {
	var raw []byte
	err = s.readRow(ctx, "SELECT payload FROM astral_core.attempts WHERE namespace_key=$3 AND session_id=$1 AND id=$2", []any{id, key, s.key}, []any{&raw}, func(tx scopedTx) error {
		if err := readValue(ctx, tx, raw, attempt12, &a); err != nil {
			return err
		}
		if a.SessionID != id || a.ID != key {
			return core.ErrCorrupt
		}
		return nil
	})
	return
}

// pageQuery always selects in immutable sequence order. For attempts, use the
// creation version as sequence. Path cursors name the next ancestor directly.
type pageQuery struct {
	sql     string
	args    pgx.NamedArgs
	reverse bool
	path    bool
	session bool
}

func (q *pageQuery) cursor(raw string) error {
	if raw == "" {
		return nil
	}
	v, err := strconv.ParseUint(raw, 10, 63)
	if err != nil {
		return core.ErrInvalid
	}
	q.args["cursor"] = int64(v)
	if q.reverse {
		q.sql += " AND seq < @cursor"
	} else {
		q.sql += " AND seq > @cursor"
	}
	return nil
}

// Size selection happens on the database side before transferring bytea.
// NULL signals an item beyond either limit, including an oversized first row.
func (s *Store) readPage(ctx context.Context, q pageQuery, limit, maxBytes int, consume func([]packed12, bool, map[string][]byte) error) error {
	limit, maxBytes = core.PageLimits(limit, maxBytes)
	order := " ASC"
	if q.reverse {
		order = " DESC"
	}
	q.args["limit"] = int64(min(limit, math.MaxInt-1) + 1)
	q.args["budget"] = int64(maxBytes)
	q.args["namespace"] = s.key
	stmt := `WITH candidates AS (` + q.sql + ` ORDER BY seq` + order + ` LIMIT @limit),
	bounded AS (SELECT payload,projection,seq,
		sum(logical_size) OVER w <= @budget::bigint AND row_number() OVER w < @limit AS fits
		FROM candidates WINDOW w AS (ORDER BY seq` + order + `))
	SELECT CASE WHEN fits THEN payload END, CASE WHEN fits THEN projection END, fits
	FROM bounded ORDER BY seq` + order
	b := s.begin(pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	var packs []packed12
	more := false
	b.Queue(stmt, q.args).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var payload, projection []byte
			var fits bool
			if err := rows.Scan(&payload, &projection, &fits); err != nil {
				return err
			}
			if !fits {
				if len(packs) == 0 {
					return core.ErrBudget
				}
				more = true
				break
			}
			p, err := unpack(payload)
			if err != nil {
				return err
			}
			var branch packed12
			if projection != nil {
				branch, err = unpack(projection)
				if err != nil {
					return err
				}
			}
			packs = append(packs, p, branch)
		}

		return rows.Err()
	})
	return s.transaction(ctx, b, func(tx scopedTx) error {
		if len(packs) == 0 {
			if q.path {
				return core.ErrNotFound
			}
			table := "astral_core.rollouts"
			if q.session {
				table = "astral_core.sessions"
			}
			var present bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM "+table+" WHERE namespace_key=$2 AND id=$1)", q.args["id"], tx.key).Scan(&present); err != nil {
				return err
			}
			if !present {
				return core.ErrNotFound
			}
		}

		blobs, err := hydrate(ctx, tx, packs)
		if err != nil {
			return err
		}
		return consume(packs, more, blobs)
	})
}

func (s *Store) ScanAttempts(ctx context.Context, id string, q core.AttemptQuery) (page core.AttemptPage, err error) {
	query := pageQuery{sql: `SELECT payload,NULL::bytea AS projection,logical_size,seq FROM
		(SELECT *,version AS seq FROM astral_core.attempts WHERE namespace_key=@namespace AND session_id=@id) a WHERE true`, args: pgx.NamedArgs{"id": id}, session: true, reverse: q.Reverse}
	if q.Purpose != "" {
		query.sql += " AND purpose=@purpose"
		query.args["purpose"] = q.Purpose
	}
	if err = query.cursor(q.Cursor); err != nil {
		return
	}
	err = s.readPage(ctx, query, q.Limit, q.MaxBytes, func(packs []packed12, more bool, blobs map[string][]byte) error {
		for i := 0; i < len(packs); i += 2 {
			var a core.ModelAttempt
			if _, err = decode(packs[i], attempt12, blobs, &a); err != nil || a.SessionID != id {
				return core.ErrCorrupt
			}
			page.Attempts = append(page.Attempts, a)
		}
		if more {
			page.Next = strconv.FormatUint(page.Attempts[len(page.Attempts)-1].Version, 10)
		}
		return nil
	})
	return
}

func (s *Store) Get(ctx context.Context, id, key string) (core.Record, error) {
	r, _, err := s.GetSized(ctx, id, key)
	return r, err
}

func readRecord(ctx context.Context, tx scopedTx, payload, projection []byte) (core.Record, int, error) {
	var r core.Record
	p, err := unpack(payload)
	if err != nil {
		return r, 0, err
	}
	var branch packed12
	if projection != nil {
		branch, err = unpack(projection)
		if err != nil {
			return r, 0, err
		}
	}
	blobs, err := hydrate(ctx, tx, []packed12{p, branch})
	if err != nil {
		return r, 0, err
	}
	return decodeRecord(p, branch, blobs)
}

func decodeRecord(p, branch packed12, blobs map[string][]byte) (core.Record, int, error) {
	var r core.Record
	size, err := decode(p, entry12, blobs, &r.Entry)
	if err == nil && len(branch.Body) > 0 {
		_, err = decode(branch, projection12, blobs, &r.Projection)
	}
	return r, size, err
}

// GetSized reports the encoded Entry bytes, excluding its branch projection.
func (s *Store) GetSized(ctx context.Context, id, key string) (r core.Record, n int, err error) {
	var payload, projection []byte
	err = s.readRow(ctx, `SELECT payload,projection FROM astral_core.entries WHERE namespace_key=$1 AND rollout=$2 AND id=$3`, []any{s.key, id, key}, []any{&payload, &projection}, func(tx scopedTx) error {
		r, n, err = readRecord(ctx, tx, payload, projection)
		return err
	})
	return
}

func (s *Store) scanRecords(ctx context.Context, q pageQuery, limit, maxBytes int) (page core.Page, n int, err error) {
	err = s.readPage(ctx, q, limit, maxBytes, func(packs []packed12, more bool, blobs map[string][]byte) error {
		for i := 0; i < len(packs); i += 2 {
			r, size, err := decodeRecord(packs[i], packs[i+1], blobs)
			if err != nil {
				return err
			}
			page.Records = append(page.Records, r)
			n += size
		}
		if more {
			last := page.Records[len(page.Records)-1].Entry
			if q.path {
				page.Next = last.ParentID
			} else {
				page.Next = strconv.FormatUint(last.Sequence, 10)
			}
		}
		return nil
	})
	return
}

func (s *Store) Scan(ctx context.Context, id string, q core.Query) (core.Page, error) {
	p, _, err := s.ScanSized(ctx, id, q)
	return p, err
}

// ScanSized reports the total encoded Entry bytes, excluding projections.
// StopID is inclusive. The path always walks from child to ancestor.
func (s *Store) ScanSized(ctx context.Context, id string, q core.Query) (core.Page, int, error) {
	query := pageQuery{sql: "SELECT payload, projection, logical_size, seq FROM astral_core.entries WHERE namespace_key=@namespace AND rollout=@id", args: pgx.NamedArgs{"id": id}, reverse: q.Reverse}
	if q.PathHead != "" {
		query.path, query.reverse = true, true
		head := q.PathHead
		if q.Cursor != "" {
			head = q.Cursor
		}
		query.args["head"], query.args["stop"] = head, q.StopID
		// Seek by the ordered primary key, then require an exact match.
		// Equality alone can choose a sibling index which scans the entire
		// rollout per ancestor when the planner has not seen its growth.
		query.sql = `WITH RECURSIVE chain AS (
			SELECT e.*,1::bigint AS depth FROM (
				SELECT id,parent,seq,payload,projection,logical_size FROM astral_core.entries
				WHERE namespace_key=@namespace AND rollout=@id AND id>=@head ORDER BY id LIMIT 1
			) e WHERE e.id=@head AND e.projection IS NOT NULL
			UNION ALL
			SELECT e.*,c.depth+1 FROM chain c CROSS JOIN LATERAL (
				SELECT id,parent,seq,payload,projection,logical_size FROM astral_core.entries
				WHERE namespace_key=@namespace AND rollout=@id AND id>=c.parent ORDER BY id LIMIT 1
			) e WHERE c.id<>@stop AND c.depth<@limit::bigint AND e.id=c.parent AND e.projection IS NOT NULL AND e.seq<c.seq
		) SELECT payload,projection,logical_size,seq FROM chain`
	} else {
		if q.SessionID != "" {
			query.sql += " AND writer=@writer"
			query.args["writer"] = q.SessionID
		}
		if q.ParentID != nil {
			query.sql += " AND parent=@parent AND projection IS NOT NULL"
			query.args["parent"] = *q.ParentID
		}
		if q.Kind != "" {
			query.sql += " AND kind=@kind"
			query.args["kind"] = string(q.Kind)
		}
		if q.Reference != "" {
			query.sql += " AND reference<>'' AND reference=@reference"
			query.args["reference"] = q.Reference
		}
		if q.HistoryOnly {
			query.sql += " AND projection IS NOT NULL"
		}
		if err := query.cursor(q.Cursor); err != nil {
			return core.Page{}, 0, err
		}
	}
	return s.scanRecords(ctx, query, q.Limit, q.MaxBytes)
}

func (s *Store) Pending(ctx context.Context, id string, q core.PendingQuery) (core.Page, error) {
	query := pageQuery{sql: `SELECT e.payload,NULL::bytea AS projection,e.logical_size,p.seq
		FROM astral_core.pending p JOIN astral_core.sessions s ON s.namespace_key=p.namespace_key AND s.id=p.session_id JOIN astral_core.entries e ON e.namespace_key=s.namespace_key AND e.rollout=s.rollout AND e.id=p.entry_id
		WHERE p.namespace_key=@namespace AND p.session_id=@id`, args: pgx.NamedArgs{"id": id}, session: true}
	if q.Kind != "" {
		query.sql += " AND p.kind=@kind"
		query.args["kind"] = string(q.Kind)
	}
	if q.InputKind != "" {
		query.sql += " AND p.input_kind=@inputkind"
		query.args["inputkind"] = string(q.InputKind)
	}
	if q.InputID != "" {
		query.sql += " AND p.kind=@queued AND p.key=@key"
		query.args["queued"] = string(core.EntryInputQueued)
		query.args["key"] = q.InputID
	}
	query.sql = "SELECT * FROM (" + query.sql + ") queue WHERE true"
	if err := query.cursor(q.Cursor); err != nil {
		return core.Page{}, err
	}
	p, _, err := s.scanRecords(ctx, query, q.Limit, q.MaxBytes)
	return p, err
}
