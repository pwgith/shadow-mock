package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/pwgith/shadow-mock/internal/store/postgres"
	"github.com/pwgith/shadow-mock/internal/store/postgres/pgtest"
)

// A shared database gives the engine a login that owns its schema and may create nothing else in the database.
func TestMigratesAsALoginThatMayNotCreateSchemas(t *testing.T) {
	admin := pgtest.Connect(t)
	if !admin.SupportsNotify() {
		t.Skip("needs a Postgres server: PGlite has one database and one session")
	}
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	name := "engine_login_" + hex.EncodeToString(b)
	raw(t, admin, "CREATE ROLE "+name+" LOGIN PASSWORD 'test'")
	t.Cleanup(func() { drop(t, admin, "DROP ROLE "+name) })
	raw(t, admin, "CREATE DATABASE "+name)
	t.Cleanup(func() { drop(t, admin, "DROP DATABASE "+name+" WITH (FORCE)") })

	dsn, err := url.Parse(admin.DSN)
	if err != nil {
		t.Fatal(err)
	}
	dsn.Path = "/" + name
	owner, err := pgx.Connect(t.Context(), dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	// The set-up made by hand before the engine first starts: its schema, owned by it.
	if _, err = owner.Exec(t.Context(), "CREATE SCHEMA engine AUTHORIZATION "+name); err != nil {
		t.Fatal(err)
	}
	_ = owner.Close(t.Context())

	dsn.User = url.UserPassword(name, "test")
	db, err := postgres.Open(t.Context(), dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	for range 2 {
		if err = db.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// drop runs a clean-up statement, which happens after the test's context has ended.
func drop(t *testing.T, db *pgtest.DB, sql string) {
	t.Helper()
	if err := db.Exec(context.WithoutCancel(t.Context()), sql); err != nil {
		t.Errorf("%s: %v", sql, err)
	}
}
