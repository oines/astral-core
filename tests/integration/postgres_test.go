package integration_test

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/oines/astral-core/store/postgres"
)

// The temporary directory doubles as a unique namespace shared with crash
// workers. Reopening creates a new pool; only the parent test runs cleanup.
func postgresStore(t *testing.T, namespace string) *postgres.Store {
	t.Helper()
	dsn := os.Getenv("ASTRAL_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set ASTRAL_TEST_POSTGRES to run the PostgreSQL contracts")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	st, err := postgres.Open(context.Background(), db, namespace)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		st.Close()
		if _, err := db.Exec("DROP SCHEMA IF EXISTS " + st.Schema() + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return st
}

func durableBackends() []string {
	names := []string{"sqlite"}
	if os.Getenv("ASTRAL_TEST_POSTGRES") != "" {
		names = append(names, "postgres")
	}
	return names
}
