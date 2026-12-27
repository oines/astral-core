package postgres

import (
	"context"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	core "github.com/oines/astral-core"
)

func readState(ctx context.Context, tx pgx.Tx, id string, raw []byte) (core.RuntimeState, error) {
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
func (s *Store) LoadState(ctx context.Context, id string) (state core.RuntimeState, err error) {
	err = s.read(ctx, func(tx pgx.Tx) error {
		var raw []byte
		if err := tx.QueryRow(ctx, "SELECT state FROM sessions WHERE id=$1", id).Scan(&raw); err != nil {
			return err
		}
		state, err = readState(ctx, tx, id, raw)
		return err
	})
	return
}
func (s *Store) LookupCommit(ctx context.Context, id, key string) (r core.Receipt, err error) {
	r.CommitID = key
	err = s.read(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT c.version,c.digest,c.first_seq,c.last_seq,s.version
			FROM receipts c JOIN sessions s ON c.session_id=s.id WHERE c.session_id=$1 AND c.id=$2`, id, key).Scan(&r.Version, &r.Digest, &r.FirstSequence, &r.LastSequence, &r.CurrentVersion)
	})
	return
}
func (s *Store) LookupInput(ctx context.Context, id, key string) (r core.InputReceipt, err error) {
	err = s.read(ctx, func(tx pgx.Tx) error {
		var raw []byte
		var accepted string
		if err := tx.QueryRow(ctx, `SELECT e.payload,i.accepted_at,i.state,i.entry_id
			FROM inputs i JOIN sessions s ON s.id=i.session_id LEFT JOIN entries e ON e.rollout=s.rollout AND e.id=i.queue_id
			WHERE i.session_id=$1 AND i.id=$2`, id, key).Scan(&raw, &accepted, &r.State, &r.EntryID); err != nil {
			return err
		}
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
	err = s.read(ctx, func(tx pgx.Tx) error {
		var raw []byte
		if err := tx.QueryRow(ctx, "SELECT payload FROM attempts WHERE session_id=$1 AND id=$2", id, key).Scan(&raw); err != nil {
			return err
		}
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
func (q pageQuery) selectPage(ctx context.Context, tx pgx.Tx, limit, maxBytes int) ([]packed12, bool, error) {
	limit, maxBytes = core.PageLimits(limit, maxBytes)
	order := " ASC"
	if q.reverse {
		order = " DESC"
	}
	q.args["limit"] = int64(min(limit, math.MaxInt-1) + 1)
	q.args["budget"] = int64(maxBytes)
	stmt := `WITH candidates AS (` + q.sql + ` ORDER BY seq` + order + ` LIMIT @limit),
	bounded AS (SELECT payload,projection,seq,
		sum(logical_size) OVER w <= @budget::bigint AND row_number() OVER w < @limit AS fits
		FROM candidates WINDOW w AS (ORDER BY seq` + order + `))
	SELECT CASE WHEN fits THEN payload END, CASE WHEN fits THEN projection END, fits
	FROM bounded ORDER BY seq` + order
	rows, err := tx.Query(ctx, stmt, q.args)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	more := false
	var packs []packed12
	for rows.Next() {
		var payload, projection []byte
		var fits bool
		if err = rows.Scan(&payload, &projection, &fits); err != nil {
			return nil, false, err
		}
		if !fits {
			if len(packs) == 0 {
				return nil, false, core.ErrBudget
			}
			more = true
			break
		}
		p, err := unpack(payload)
		if err != nil {
			return nil, false, err
		}
		var branch packed12
		if projection != nil {
			branch, err = unpack(projection)
			if err != nil {
				return nil, false, err
			}
		}
		packs = append(packs, p, branch)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	if len(packs) == 0 {
		if q.path {
			return nil, false, core.ErrNotFound
		}
		table := "rollouts"
		if q.session {
			table = "sessions"
		}
		var present bool
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM "+table+" WHERE id=$1)", q.args["id"]).Scan(&present); err != nil {
			return nil, false, err
		}
		if !present {
			return nil, false, core.ErrNotFound
		}
	}
	return packs, more, nil
}

func (s *Store) ScanAttempts(ctx context.Context, id string, q core.AttemptQuery) (page core.AttemptPage, err error) {
	query := pageQuery{sql: `SELECT payload,NULL::bytea AS projection,logical_size,seq FROM
		(SELECT *,version AS seq FROM attempts WHERE session_id=@id) a WHERE true`, args: pgx.NamedArgs{"id": id}, session: true, reverse: q.Reverse}
	if q.Purpose != "" {
		query.sql += " AND purpose=@purpose"
		query.args["purpose"] = q.Purpose
	}
	if err = query.cursor(q.Cursor); err != nil {
		return
	}
	err = s.read(ctx, func(tx pgx.Tx) error {
		packs, more, err := query.selectPage(ctx, tx, q.Limit, q.MaxBytes)
		if err != nil {
			return err
		}
		blobs, err := hydrate(ctx, tx, packs)
		if err != nil {
			return err
		}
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
func readRecord(ctx context.Context, tx pgx.Tx, id, key string) (core.Record, int, error) {
	var payload, projection []byte
	var r core.Record
	if err := tx.QueryRow(ctx, `SELECT payload,projection FROM entries WHERE rollout=$1 AND id=$2`, id, key).Scan(&payload, &projection); err != nil {
		return r, 0, err
	}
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
	err = s.read(ctx, func(tx pgx.Tx) error {
		r, n, err = readRecord(ctx, tx, id, key)
		return err
	})
	return
}

func (s *Store) scanRecords(ctx context.Context, q pageQuery, limit, maxBytes int) (page core.Page, n int, err error) {
	err = s.read(ctx, func(tx pgx.Tx) error {
		packs, more, err := q.selectPage(ctx, tx, limit, maxBytes)
		if err != nil {
			return err
		}
		blobs, err := hydrate(ctx, tx, packs)
		if err != nil {
			return err
		}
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
	query := pageQuery{sql: "SELECT payload, projection, logical_size, seq FROM entries WHERE rollout=@id", args: pgx.NamedArgs{"id": id}, reverse: q.Reverse}
	if q.PathHead != "" {
		query.path, query.reverse = true, true
		head := q.PathHead
		if q.Cursor != "" {
			head = q.Cursor
		}
		query.args["head"], query.args["stop"] = head, q.StopID
		// Keep the parent lookup parameterized. A cached plan made on a
		// small rollout can otherwise rescan its entire history per hop.
		query.sql = `WITH RECURSIVE chain AS (
			SELECT id,parent,seq,1::bigint AS depth FROM entries WHERE rollout=@id AND id=@head AND projection IS NOT NULL
			UNION ALL
			SELECT e.id,e.parent,e.seq,c.depth+1 FROM chain c
			CROSS JOIN LATERAL (SELECT id,parent,seq FROM entries WHERE rollout=@id AND id=c.parent AND projection IS NOT NULL LIMIT 1) e
			WHERE c.id<>@stop AND c.depth<@limit::bigint AND e.seq<c.seq
		) SELECT e.payload,e.projection,e.logical_size,e.seq FROM chain c
			CROSS JOIN LATERAL (SELECT payload,projection,logical_size,seq FROM entries WHERE rollout=@id AND id=c.id LIMIT 1) e`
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
			query.sql += " AND reference=@reference"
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
		FROM pending p JOIN sessions s ON s.id=p.session_id JOIN entries e ON e.rollout=s.rollout AND e.id=p.entry_id
		WHERE p.session_id=@id`, args: pgx.NamedArgs{"id": id}, session: true}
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
