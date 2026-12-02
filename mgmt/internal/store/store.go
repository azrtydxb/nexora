// Package store owns the PostgreSQL pool, schema migrations, transactions and error mapping.
package store

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/piwi3910/nexora/mgmt/migrations"
)

// Sentinel errors every caller maps to API responses.
var (
	ErrNotFound    = errors.New("not found")
	ErrConflict    = errors.New("conflict")
	ErrUnavailable = errors.New("database unavailable")
)

const txAttempts = 3

// Store is the management plane's database handle.
type Store struct {
	Pool *pgxpool.Pool
	// MigrateLockTimeout bounds each lock wait of a migration statement and MigrateAdvisoryWait the wait
	// for the replica-serialising advisory lock. Zero selects DefaultMigrateLockTimeout and
	// DefaultMigrateAdvisoryWait; tests shorten them.
	MigrateLockTimeout, MigrateAdvisoryWait time.Duration
}

// Open creates the connection pool. It does not require the database to be reachable yet.
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	cfg.MaxConns = 16
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	// A pooled session that sits idle holds up a PostgreSQL failover: CloudNativePG shuts the old primary
	// down smartly first, waiting for client sessions to end. pgx's defaults keep an idle connection for
	// 30 minutes and check every minute; these close it within 45 seconds, and recycle a long-lived one
	// well inside a maintenance window. Reconnecting costs one TLS handshake on the next query.
	cfg.MaxConnIdleTime = 30 * time.Second
	cfg.HealthCheckPeriod = 15 * time.Second
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnLifetimeJitter = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, MapError(err)
	}
	return &Store{Pool: pool}, nil
}

// InstallationID returns the id the installation's first migration generated.
func (s *Store) InstallationID(ctx context.Context) (string, error) {
	var id string
	if err := s.Pool.QueryRow(ctx, "select id::text from installation").Scan(&id); err != nil {
		return "", MapError(err)
	}
	return id, nil
}

// Close closes the pool.
func (s *Store) Close() { s.Pool.Close() }

// Lock waits during migrations. A migration statement that cannot get its lock (an ALTER TABLE queued
// behind a long or idle-in-transaction session) must fail with an error, not wait forever: on kw
// 2026-12-01 a blocked ALTER of migration 01307 kept the init container silently running until the
// Deployment's progress deadline expired, with no log line saying why.
//
// The two waits are deliberately different. A migration statement gets DefaultMigrateLockTimeout:
// contention on a table lock is an anomaly and a short bound surfaces it quickly. The advisory lock
// that serialises replicas gets the longer DefaultMigrateAdvisoryWait: a replica queued behind
// another instance that is legitimately applying a large migration is healthy and must keep
// waiting, but not forever (a leader that hangs, or whose session leaked, would otherwise hold every
// other replica indefinitely).
const (
	DefaultMigrateLockTimeout  = 30 * time.Second
	DefaultMigrateAdvisoryWait = 10 * time.Minute
)

// sqlstateLockNotAvailable is raised when lock_timeout expires.
const sqlstateLockNotAvailable = "55P03"

// Migrate applies every pending migration. Concurrent instances serialise on an advisory lock,
// waiting at most MigrateAdvisoryWait; every lock a migration statement needs is waited for at most
// MigrateLockTimeout. Both expire with a clear error rather than a hang.
func (s *Store) Migrate(ctx context.Context) error {
	lockTimeout := s.MigrateLockTimeout
	if lockTimeout <= 0 {
		lockTimeout = DefaultMigrateLockTimeout
	}
	advisoryWait := s.MigrateAdvisoryWait
	if advisoryWait <= 0 {
		advisoryWait = DefaultMigrateAdvisoryWait
	}
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return MapError(err)
	}
	defer conn.Release()
	defer func() {
		// Runs before Release: drop the advisory lock and the session setting. A connection that
		// cannot be cleaned is closed so the pool never hands out a session with a stray lock_timeout.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, unlockErr := conn.Exec(cleanup, "select pg_advisory_unlock(hashtext('nexora:migrate'))")
		_, resetErr := conn.Exec(cleanup, "reset lock_timeout")
		if unlockErr != nil || resetErr != nil {
			_ = conn.Conn().Close(cleanup)
		}
	}()
	if _, err := conn.Exec(ctx, fmt.Sprintf("set lock_timeout = %d", advisoryWait.Milliseconds())); err != nil {
		return MapError(err)
	}
	if _, err := conn.Exec(ctx, "select pg_advisory_lock(hashtext('nexora:migrate'))"); err != nil {
		if isLockTimeout(err) {
			return fmt.Errorf("migrate: another instance has held the migration advisory lock for more than %s "+
				"(find it with pg_locks where locktype = 'advisory'; a hung or leaked session keeps every replica waiting): %w", advisoryWait, err)
		}
		return MapError(err)
	}
	if err := checkM8MigrationHistory(ctx, conn); err != nil {
		return err
	}

	// Migrations run on their own connections, every one with lock_timeout set, so a blocked
	// statement fails instead of waiting. The advisory lock above already serialises them.
	db := stdlib.OpenDB(*migrateConnConfig(s.Pool.Config().ConnConfig), stdlib.OptionAfterConnect(setLockTimeout(lockTimeout)))
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		return err
	}
	if _, err := provider.Up(ctx); err != nil {
		if isLockTimeout(err) {
			return fmt.Errorf("migrate: a migration statement waited more than %s for a lock held by another session and was cancelled "+
				"(find the blocker in pg_stat_activity and pg_locks, typically an idle-in-transaction session; the migration was rolled back and can be retried): %w", lockTimeout, err)
		}
		return fmt.Errorf("migrate: %w", MapError(err))
	}
	return nil
}

// migrateConnConfig is the connection config of the migration connections: the pool's, unchanged.
// lock_timeout must NOT travel as a startup parameter: PgBouncer (kw reaches Postgres through
// shared-pg-pooler-session) rejects unknown startup parameters with "FATAL: unsupported startup
// parameter: lock_timeout" (SQLSTATE 08P01), so every migration connection failed on kw 2026-12-02.
func migrateConnConfig(pool *pgx.ConnConfig) *pgx.ConnConfig {
	return pool.Copy()
}

// setLockTimeout sets lock_timeout with a SET right after connecting, which a session-mode pooler
// passes through and keeps for this client session.
func setLockTimeout(d time.Duration) func(context.Context, *pgx.Conn) error {
	return func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, fmt.Sprintf("set lock_timeout = %d", d.Milliseconds()))
		return err
	}
}

func isLockTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == sqlstateLockNotAvailable
}

// InTx runs fn in a READ COMMITTED transaction and commits it. Serialization failures and
// deadlocks are retried up to three attempts. Every error is passed through MapError.
func (s *Store) InTx(ctx context.Context, fn func(pgx.Tx) error) error {
	var err error
	for attempt := 0; attempt < txAttempts; attempt++ {
		err = s.inTxOnce(ctx, fn)
		if !retryable(err) {
			break
		}
	}
	return MapError(err)
}

// InTxOnce runs one READ COMMITTED transaction with the same bounded cleanup as
// InTx, but never retries. The caller must bound ctx and use it for callback IO.
// Success means COMMIT was acknowledged; every error is passed through MapError.
func (s *Store) InTxOnce(ctx context.Context, fn func(pgx.Tx) error) error {
	return MapError(s.inTxOnce(ctx, fn))
}

func (s *Store) inTxOnce(ctx context.Context, fn func(pgx.Tx) error) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var tx pgx.Tx
	defer func() {
		// Cancellation must not skip rollback, but a lost response must not hold
		// shutdown (or the pool's only slot) indefinitely. Match the one-second
		// cleanup budget used by control's secret enqueue transactions.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		var rollbackErr error
		if tx != nil {
			rollbackErr = tx.Rollback(cleanupCtx)
		}
		if (rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed)) || conn.Conn().IsClosed() || conn.Conn().PgConn().IsBusy() || conn.Conn().PgConn().TxStatus() != 'I' {
			// pgx's asynchronous failure cleanup can wait on a separate cancel
			// connection. Hijack releases pool capacity before that cleanup ends.
			// Retire the socket immediately; never reuse an uncertain transaction.
			broken := conn.Hijack()
			transport := broken.PgConn().Conn()
			// tls.Conn.Close writes close_notify, with its own five-second
			// deadline. Only unwrap the known standard-library wrapper; do not
			// invoke arbitrary wrapper methods or manipulate TLS internals.
			for {
				tlsConn, ok := transport.(*tls.Conn)
				if !ok {
					break
				}
				transport = tlsConn.NetConn()
			}
			_ = transport.Close()
			// asyncClose marks pgx closed synchronously before launching its
			// worker. Close then returns without touching its frontend/watcher.
			// Otherwise we still own the idle driver and close it after the
			// transport, so neither PostgreSQL nor TLS writes can block.
			closeCtx, stop := context.WithCancel(context.Background())
			stop()
			_ = broken.Close(closeCtx)
		}
	}()
	tx, err = conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func retryable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "40P01")
}

// MapError converts driver errors into ErrNotFound, ErrConflict or ErrUnavailable (wrapping the
// original message); other errors are returned unchanged.
func MapError(err error) error {
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnavailable) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "23505":
			return fmt.Errorf("%w: %s", ErrConflict, pgErr.Message)
		case strings.HasPrefix(pgErr.Code, "08"), pgErr.Code == "57P01", pgErr.Code == "57P02", pgErr.Code == "57P03":
			return fmt.Errorf("%w: %v", ErrUnavailable, err)
		}
		return err
	}
	var connectErr *pgconn.ConnectError
	var netErr net.Error
	if errors.As(err, &connectErr) || errors.As(err, &netErr) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || pgconn.SafeToRetry(err) || strings.Contains(err.Error(), "closed pool") {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return err
}
