package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/piwi3910/nexora/e2e/harness"
	"github.com/piwi3910/nexora/mgmt/internal/store"
	"github.com/piwi3910/nexora/mgmt/migrations"
)

// Catches: kw 2026-12-01, where migration 01307 (an ALTER TABLE filter_categories) never committed,
// logged nothing and kept the migrate init container running until the Deployment's progress deadline
// expired. A blocked ALTER must fail with an error that names the cause, and the migration must be
// retryable once the blocker is gone.
func TestMigrateFailsLoudlyWhenAStatementIsBlockedByALock(t *testing.T) {
	pg := harness.New(t).StartPostgres()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	st, err := store.Open(ctx, pg.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.MigrateLockTimeout = time.Second

	db := stdlib.OpenDBFromPool(st.Pool)
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(ctx, 1306); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Another session sits idle in a transaction that has read filter_categories: its ACCESS SHARE
	// lock conflicts with the ACCESS EXCLUSIVE lock of migration 01307's ALTER TABLE.
	blocker, err := pgx.Connect(ctx, pg.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Close(context.WithoutCancel(ctx)) }()
	tx, err := blocker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "select count(*) from filter_categories"); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	err = st.Migrate(ctx)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("Migrate succeeded while its ALTER TABLE was blocked")
	}
	if elapsed > 20*time.Second {
		t.Fatalf("Migrate took %s to fail, want it bounded by the %s lock timeout", elapsed, st.MigrateLockTimeout)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("err = %v, want it to wrap SQLSTATE 55P03 (lock_not_available)", err)
	}
	for _, want := range []string{"migrate:", "waited more than 1s", "lock held by another session", "pg_stat_activity"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}

	// The failed migration rolled back and left the advisory lock free: once the blocker is gone the
	// same call succeeds, and the schema change landed.
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate after the blocker ended: %v", err)
	}
	var mode bool
	if err := st.Pool.QueryRow(ctx, `select exists(select 1 from information_schema.columns where table_name = 'filter_categories' and column_name = 'mode')`).Scan(&mode); err != nil || !mode {
		t.Fatalf("migration 01307 did not apply: %v %v", mode, err)
	}
}

// A replica queued behind another migrating instance waits, but only up to MigrateAdvisoryWait, and
// then says which lock it was waiting for. The pooled session it used is left clean.
func TestMigrateAdvisoryLockWaitIsBoundedAndClear(t *testing.T) {
	pg := harness.New(t).StartPostgres()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	st, err := store.Open(ctx, pg.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.MigrateAdvisoryWait = time.Second

	holder, err := pgx.Connect(ctx, pg.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close(context.WithoutCancel(ctx)) }()
	if _, err := holder.Exec(ctx, "select pg_advisory_lock(hashtext('nexora:migrate'))"); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	err = st.Migrate(ctx)
	if err == nil || time.Since(started) > 20*time.Second {
		t.Fatalf("err = %v after %s, want a bounded failure", err, time.Since(started))
	}
	for _, want := range []string{"migrate:", "advisory lock", "more than 1s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	// No pooled session keeps the short advisory timeout (or the lock) for later queries.
	for range 4 {
		var timeout string
		if err := st.Pool.QueryRow(ctx, "show lock_timeout").Scan(&timeout); err != nil || timeout != "0" {
			t.Fatalf("pooled session lock_timeout = %q (%v), want the server default 0", timeout, err)
		}
	}

	if _, err := holder.Exec(ctx, "select pg_advisory_unlock(hashtext('nexora:migrate'))"); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate after the lock holder finished: %v", err)
	}
}
