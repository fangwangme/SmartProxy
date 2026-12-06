// Package storage owns every SQL statement and the PostgreSQL pool.
package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Options is the database connection and retry policy.
type Options struct {
	Host            string
	Port            int
	DBName          string
	User            string
	Password        string
	MinConnections  int
	MaxConnections  int
	WriteMaxRetries int
	WriteRetryBase  time.Duration
	QueryTimeout    time.Duration
}

// DSN returns a URL connection string. User, password and database are
// escaped, so a password containing spaces or URL punctuation works.
func (o Options) DSN() string {
	host := strings.Trim(o.Host, "[]")
	return (&url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(o.User, o.Password),
		Host:   net.JoinHostPort(host, strconv.Itoa(o.Port)),
		Path:   o.DBName,
	}).String()
}

// DB is the PostgreSQL access layer.
type DB struct {
	pool   *pgxpool.Pool
	logger *slog.Logger

	queryTimeout atomic.Int64
	maxRetries   atomic.Int64
	retryBase    atomic.Int64
}

// Open connects the pool and verifies the connection.
func Open(ctx context.Context, cfg Options, logger *slog.Logger) (*DB, error) {
	poolConfig, err := pgxpool.ParseConfig(cfg.DSN())
	if err != nil {
		return nil, err
	}
	poolConfig.MinConns = int32(cfg.MinConnections)
	poolConfig.MaxConns = int32(cfg.MaxConnections)
	poolConfig.MaxConnIdleTime = 5 * time.Minute
	poolConfig.MaxConnLifetime = time.Hour
	poolConfig.HealthCheckPeriod = 30 * time.Second
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, err
	}
	db := &DB{pool: pool, logger: logger}
	db.queryTimeout.Store(int64(cfg.QueryTimeout))
	db.maxRetries.Store(int64(cfg.WriteMaxRetries))
	db.retryBase.Store(int64(cfg.WriteRetryBase))
	pingCtx, cancel := context.WithTimeout(ctx, cfg.QueryTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, err
	}
	return db, nil
}

// Close releases the pool.
func (d *DB) Close() {
	d.pool.Close()
}

// Now returns the database clock. Validation uses it as the batch timestamp
// so the idempotency guard and the NOW() writes that follow compare values
// from one clock, even when the service and PostgreSQL are on different hosts.
func (d *DB) Now(ctx context.Context) (time.Time, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	var now time.Time
	if err := d.pool.QueryRow(queryCtx, `SELECT NOW()`).Scan(&now); err != nil {
		return time.Time{}, err
	}
	return now, nil
}

// Ping checks the database with the configured query timeout.
func (d *DB) Ping(ctx context.Context) error {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	return d.pool.Ping(queryCtx)
}

// SetWritePolicy applies the hot-reloadable database tunables.
func (d *DB) SetWritePolicy(maxRetries int, retryBase, queryTimeout time.Duration) {
	d.maxRetries.Store(int64(maxRetries))
	d.retryBase.Store(int64(retryBase))
	d.queryTimeout.Store(int64(queryTimeout))
}

func (d *DB) query(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Duration(d.queryTimeout.Load()))
}

// withRetry runs one transaction with the configured retry policy for
// transaction conflicts.
func (d *DB) withRetry(ctx context.Context, operation string, callback func(context.Context, pgx.Tx) error) error {
	attempts := int(d.maxRetries.Load()) + 1
	if attempts < 1 {
		attempts = 1
	}
	base := time.Duration(d.retryBase.Load())
	for attempt := 0; attempt < attempts; attempt++ {
		err := d.runTransaction(ctx, callback)
		if err == nil {
			return nil
		}
		if !retryable(err) || attempt+1 >= attempts {
			return fmt.Errorf("%s: %w", operation, err)
		}
		delay := time.Duration(float64(base) * math.Pow(2, float64(attempt)))
		delay += time.Duration(rand.Float64() * float64(delay) * 0.25)
		d.logger.Warn("retrying database mutation", "operation", operation, "attempt", attempt+1, "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return nil
}

func (d *DB) runTransaction(parent context.Context, callback func(context.Context, pgx.Tx) error) error {
	ctx, cancel := d.query(parent)
	defer cancel()
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return err
	}
	if err := callback(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

func retryable(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "40001" || pgErr.Code == "40P01"
	}
	return false
}

// CheckSchema reports whether the rebuilt-from-SQL schema is present.
func (d *DB) CheckSchema(ctx context.Context) (bool, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	var columns int
	err := d.pool.QueryRow(queryCtx, `
		SELECT COUNT(*) FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = 'proxies'
		  AND column_name IN ('consecutive_failures', 'next_validate_after', 'last_seen_at')`).Scan(&columns)
	if err != nil {
		return false, err
	}
	var tables int
	err = d.pool.QueryRow(queryCtx, `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = current_schema()
		  AND table_name IN ('proxies', 'proxy_source_fetch_state', 'source_stats_by_minute', 'feedback_flush_commits')`).Scan(&tables)
	if err != nil {
		return false, err
	}
	return columns == 3 && tables == 4, nil
}

// exec runs one statement with the configured retry policy for transaction
// conflicts.
func (d *DB) exec(ctx context.Context, operation, query string, args ...any) error {
	attempts := int(d.maxRetries.Load()) + 1
	if attempts < 1 {
		attempts = 1
	}
	base := time.Duration(d.retryBase.Load())
	for attempt := 0; attempt < attempts; attempt++ {
		_, err := d.pool.Exec(ctx, query, args...)
		if err == nil {
			return nil
		}
		if !retryable(err) || attempt+1 >= attempts {
			return err
		}
		delay := time.Duration(float64(base) * math.Pow(2, float64(attempt)))
		delay += time.Duration(rand.Float64() * float64(delay) * 0.25)
		d.logger.Warn("retrying database mutation", "operation", operation, "attempt", attempt+1, "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return nil
}
