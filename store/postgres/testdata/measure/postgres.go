//go:build darwin && cgo

package main

import (
	"context"
	"net"
	"os"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/oines/astral-core/store/postgres"
)

// A flight begins on the first client write after a response. Multiple
// driver writes to flush a large batch are not separate round trips.
type metered struct {
	net.Conn
	sent, received, flights atomic.Uint64
	waiting                 atomic.Bool
}

func (c *metered) Write(b []byte) (int, error) {
	if !c.waiting.Swap(true) {
		c.flights.Add(1)
	}
	n, err := c.Conn.Write(b)
	c.sent.Add(uint64(n))
	return n, err
}
func (c *metered) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.received.Add(uint64(n))
		c.waiting.Store(false)
	}
	return n, err
}

func init() {
	open = func(dir string) run {
		cfg, err := pgx.ParseConfig(os.Getenv("ASTRAL_TEST_POSTGRES"))
		check(err)
		dial := cfg.DialFunc
		var socket *metered
		cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
			c, err := dial(ctx, network, address)
			if err != nil {
				return nil, err
			}
			socket = &metered{Conn: c}
			return socket, nil
		}
		db := stdlib.OpenDB(*cfg)
		db.SetMaxOpenConns(1)
		check(postgres.Initialize(ctx, db))
		st, err := postgres.Open(ctx, db, dir)
		check(err)
		var backend, writer, walwriter, checkpointer int
		check(db.QueryRow(`SELECT pg_backend_pid(),(SELECT pid FROM pg_stat_activity WHERE backend_type='background writer'),(SELECT pid FROM pg_stat_activity WHERE backend_type='walwriter'),(SELECT pid FROM pg_stat_activity WHERE backend_type='checkpointer')`).Scan(&backend, &writer, &walwriter, &checkpointer))
		var start string
		check(db.QueryRow("SELECT pg_current_wal_insert_lsn()::text").Scan(&start))
		return run{store: st, dbPIDs: []int{backend, writer, walwriter, checkpointer}, wire: func() wire { return wire{socket.sent.Load(), socket.received.Load(), socket.flights.Load()} }, sizes: func() size {
			var n size
			tx, err := db.BeginTx(ctx, nil)
			check(err)
			_, err = tx.ExecContext(ctx, `SELECT set_config('astral.namespace_key',encode(sha256(convert_to($1::text,'UTF8')),'hex'),true)`, dir)
			check(err)
			check(tx.QueryRow(`SELECT (SELECT sum(pg_total_relation_size(oid))::bigint FROM pg_class WHERE relnamespace=to_regnamespace($1) AND relkind='r'),
				pg_wal_lsn_diff(pg_current_wal_insert_lsn(),$2::pg_lsn)::bigint,count(*),coalesce(sum(refs),0)::bigint FROM astral_core.payloads WHERE namespace_key=sha256(convert_to($3::text,'UTF8'))`, "astral_core", start, dir).Scan(&n.Data, &n.WAL, &n.Payloads, &n.References))
			check(tx.Commit())
			return n
		}, close: func() {
			check(st.Close())
			check(postgres.DeleteNamespace(ctx, db, dir))
			check(db.Close())
		}}
	}
}
