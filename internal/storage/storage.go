// Package storage owns every SQL statement and the PostgreSQL pool.
package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"sort"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/domain"
)

// ProxyRow is one proxies row.
type ProxyRow struct {
	ID       int64
	Protocol string
	IP       string
	Port     int
}

// URL renders the row's proxy URL.
func (r ProxyRow) URL() string {
	return domain.Proxy{Protocol: r.Protocol, IP: r.IP, Port: r.Port}.URL()
}

// SuccessResult is one passing validation.
type SuccessResult struct {
	ID      int64
	Latency int
}

// MinuteRecord is one source-minute aggregate to persist.
type MinuteRecord struct {
	Minute  time.Time
	Source  string
	Success int64
	Failure int64
}

// MinuteStat is one stored source-minute row read for the dashboard.
type MinuteStat struct {
	Minute  time.Time
	Source  string
	Success int64
	Failure int64
}

// BackoffState is a persisted fetch backoff.
type BackoffState struct {
	FailureCount  int
	NextAttemptAt time.Time
	FailureClass  string
}

// DB is the PostgreSQL access layer.
type DB struct {
	pool   *pgxpool.Pool
	cfg    config.DatabaseConfig
	logger *slog.Logger

	queryTimeout atomic.Int64
	maxRetries   atomic.Int64
	retryBase    atomic.Int64
}

// Open connects the pool and verifies the connection.
func Open(ctx context.Context, cfg config.DatabaseConfig, logger *slog.Logger) (*DB, error) {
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
	db := &DB{pool: pool, cfg: cfg, logger: logger}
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

// Ping checks the database with the configured query timeout.
func (d *DB) Ping(ctx context.Context) error {
	queryCtx, cancel := d.withTimeout(ctx)
	defer cancel()
	return d.pool.Ping(queryCtx)
}

// SetWritePolicy applies the hot-reloadable database tunables.
func (d *DB) SetWritePolicy(maxRetries int, retryBase, queryTimeout time.Duration) {
	d.maxRetries.Store(int64(maxRetries))
	d.retryBase.Store(int64(retryBase))
	d.queryTimeout.Store(int64(queryTimeout))
}

func (d *DB) withTimeout(parent context.Context) (context.Context, context.CancelFunc) {
	if _, ok := parent.Deadline(); ok {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, time.Duration(d.queryTimeout.Load()))
}

func (d *DB) query(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Duration(d.queryTimeout.Load()))
}

// InsertProxies commits one source's rows. New rows are immediately servable;
// an existing row's last_seen_at is stamped at most once an hour.
func (d *DB) InsertProxies(ctx context.Context, proxies []domain.Proxy) error {
	if len(proxies) == 0 {
		return nil
	}
	sort.Slice(proxies, func(i, j int) bool {
		if proxies[i].Protocol != proxies[j].Protocol {
			return proxies[i].Protocol < proxies[j].Protocol
		}
		if proxies[i].IP != proxies[j].IP {
			return proxies[i].IP < proxies[j].IP
		}
		return proxies[i].Port < proxies[j].Port
	})
	protocols := make([]string, len(proxies))
	ips := make([]string, len(proxies))
	ports := make([]int32, len(proxies))
	for index, proxy := range proxies {
		protocols[index] = proxy.Protocol
		ips[index] = proxy.IP
		ports[index] = int32(proxy.Port)
	}
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	err := d.exec(queryCtx, "insert_proxies", `
		INSERT INTO proxies (protocol, ip, port, last_seen_at)
		SELECT protocol, ip, port, NOW()
		FROM unnest($1::varchar[], $2::varchar[], $3::int[]) AS t(protocol, ip, port)
		ON CONFLICT (protocol, ip, port) DO UPDATE SET last_seen_at = NOW()
		WHERE proxies.last_seen_at IS NULL
		   OR proxies.last_seen_at < NOW() - interval '1 hour'`,
		protocols, ips, ports)
	if err != nil {
		return fmt.Errorf("insert proxies: %w", err)
	}
	return nil
}

// GetNewProxiesToValidate returns never-validated rows, oldest discovery first.
func (d *DB) GetNewProxiesToValidate(ctx context.Context, limit int) ([]ProxyRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		SELECT id, protocol, ip, port
		FROM proxies
		WHERE last_validated_at IS NULL
		ORDER BY created_at ASC, id ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return scanRows(rows)
}

// GetActiveProxiesToRevalidate returns live rows whose check has gone stale.
func (d *DB) GetActiveProxiesToRevalidate(ctx context.Context, intervalMinutes, limit int) ([]ProxyRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		SELECT id, protocol, ip, port
		FROM proxies
		WHERE is_active = true
		  AND last_validated_at IS NOT NULL
		  AND last_validated_at < NOW() - make_interval(mins => $1)
		ORDER BY last_validated_at ASC, id ASC
		LIMIT $2`, intervalMinutes, limit)
	if err != nil {
		return nil, err
	}
	return scanRows(rows)
}

// GetEligibleFailedProxies returns failed rows whose backoff has expired,
// most recently seen first.
func (d *DB) GetEligibleFailedProxies(ctx context.Context, windowMinutes, maxAttempts, limit int, excludeIDs []int64) ([]ProxyRow, error) {
	if limit <= 0 {
		return nil, nil
	}
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		SELECT id, protocol, ip, port
		FROM proxies
		WHERE is_active = false
		  AND last_validated_at IS NOT NULL
		  AND (next_validate_after IS NULL OR next_validate_after <= NOW())
		  AND (
		      window_start_time IS NULL OR
		      NOW() > window_start_time + make_interval(mins => $1) OR
		      validation_attempts_in_window < $2
		  )
		  AND ($4::int[] IS NULL OR NOT (id = ANY($4::int[])))
		ORDER BY last_seen_at DESC NULLS LAST, last_validated_at ASC, id ASC
		LIMIT $3`, windowMinutes, maxAttempts, limit, excludeIDs)
	if err != nil {
		return nil, err
	}
	return scanRows(rows)
}

func scanRows(rows pgx.Rows) ([]ProxyRow, error) {
	defer rows.Close()
	var result []ProxyRow
	for rows.Next() {
		var row ProxyRow
		var port int32
		if err := rows.Scan(&row.ID, &row.Protocol, &row.IP, &port); err != nil {
			return nil, err
		}
		row.Port = int(port)
		result = append(result, row)
	}
	return result, rows.Err()
}

// GetActiveProxies returns the live set as canonical proxy URLs.
func (d *DB) GetActiveProxies(ctx context.Context) (map[string]struct{}, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `SELECT protocol, ip, port FROM proxies WHERE is_active = true`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	active := map[string]struct{}{}
	for rows.Next() {
		var protocol, ip string
		var port int32
		if err := rows.Scan(&protocol, &ip, &port); err != nil {
			return nil, err
		}
		active[domain.Proxy{Protocol: protocol, IP: ip, Port: int(port)}.URL()] = struct{}{}
	}
	return active, rows.Err()
}

// GetReserveProxies returns the non-active page in fallback order:
// never-validated first, then the stalest checks.
func (d *DB) GetReserveProxies(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		SELECT protocol, ip, port
		FROM proxies
		WHERE is_active = false
		ORDER BY last_validated_at ASC NULLS FIRST, id ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var protocol, ip string
		var port int32
		if err := rows.Scan(&protocol, &ip, &port); err != nil {
			return nil, err
		}
		result = append(result, domain.Proxy{Protocol: protocol, IP: ip, Port: int(port)}.URL())
	}
	return result, rows.Err()
}

// GetExistingProxies returns which URLs are still rows.
func (d *DB) GetExistingProxies(ctx context.Context, proxyURLs []string) (map[string]struct{}, error) {
	if len(proxyURLs) == 0 {
		return map[string]struct{}{}, nil
	}
	type key struct {
		protocol string
		ip       string
		port     int32
	}
	unique := map[key]struct{}{}
	for _, raw := range proxyURLs {
		proxy, ok := domain.SplitProxyURL(raw)
		if !ok {
			continue
		}
		unique[key{protocol: proxy.Protocol, ip: proxy.IP, port: int32(proxy.Port)}] = struct{}{}
	}
	if len(unique) == 0 {
		return map[string]struct{}{}, nil
	}
	protocols := make([]string, 0, len(unique))
	ips := make([]string, 0, len(unique))
	ports := make([]int32, 0, len(unique))
	for item := range unique {
		protocols = append(protocols, item.protocol)
		ips = append(ips, item.ip)
		ports = append(ports, item.port)
	}
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		SELECT protocol, ip, port
		FROM proxies
		JOIN unnest($1::varchar[], $2::varchar[], $3::int[]) AS wanted(protocol, ip, port)
		USING (protocol, ip, port)`, protocols, ips, ports)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]struct{}{}
	for rows.Next() {
		var protocol, ip string
		var port int32
		if err := rows.Scan(&protocol, &ip, &port); err != nil {
			return nil, err
		}
		found[domain.Proxy{Protocol: protocol, IP: ip, Port: int(port)}.URL()] = struct{}{}
	}
	return found, rows.Err()
}

// GetSourceBackoffStates loads the persisted fetch backoff table.
func (d *DB) GetSourceBackoffStates(ctx context.Context) (map[string]BackoffState, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		SELECT source_name, failure_count, next_attempt_at, failure_class
		FROM proxy_source_fetch_state
		ORDER BY source_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := map[string]BackoffState{}
	for rows.Next() {
		var name string
		var state BackoffState
		if err := rows.Scan(&name, &state.FailureCount, &state.NextAttemptAt, &state.FailureClass); err != nil {
			return nil, err
		}
		states[name] = state
	}
	return states, rows.Err()
}

// UpsertSourceBackoff persists one source's failure state.
func (d *DB) UpsertSourceBackoff(ctx context.Context, source string, failures int, nextAttempt time.Time, class string) error {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	err := d.exec(queryCtx, "upsert_source_backoff", `
		INSERT INTO proxy_source_fetch_state (source_name, failure_count, next_attempt_at, failure_class)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (source_name) DO UPDATE SET
		    failure_count = EXCLUDED.failure_count,
		    next_attempt_at = EXCLUDED.next_attempt_at,
		    failure_class = EXCLUDED.failure_class`, source, failures, nextAttempt, class)
	return err
}

// ClearSourceBackoff removes a source's failure state after a success.
func (d *DB) ClearSourceBackoff(ctx context.Context, source string) error {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	return d.exec(queryCtx, "clear_source_backoff", `DELETE FROM proxy_source_fetch_state WHERE source_name = $1`, source)
}

// CommitValidationSuccesses applies one chunk of passing checks. The
// last_validated_at guard makes a retried chunk a no-op.
func (d *DB) CommitValidationSuccesses(ctx context.Context, batchStart time.Time, windowMinutes int, results []SuccessResult) error {
	if len(results) == 0 {
		return nil
	}
	sort.Slice(results, func(i, j int) bool { return results[i].ID < results[j].ID })
	ids := make([]int64, len(results))
	latencies := make([]int32, len(results))
	for index, result := range results {
		ids[index] = result.ID
		latencies[index] = int32(result.Latency)
	}
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	err := d.exec(queryCtx, "commit_validation_successes", `
		UPDATE proxies AS p SET
		    validation_attempts_in_window = CASE
		        WHEN p.window_start_time IS NULL
		          OR NOW() > p.window_start_time + make_interval(mins => $3)
		        THEN 1 ELSE p.validation_attempts_in_window + 1 END,
		    window_start_time = CASE
		        WHEN p.window_start_time IS NULL
		          OR NOW() > p.window_start_time + make_interval(mins => $3)
		        THEN NOW() ELSE p.window_start_time END,
		    is_active = true,
		    latency_ms = data.latency_ms,
		    anonymity_level = NULL,
		    last_validated_at = NOW(),
		    consecutive_failures = 0,
		    next_validate_after = NULL
		FROM unnest($1::bigint[], $2::int[]) AS data(id, latency_ms)
		WHERE p.id = data.id
		  AND (p.last_validated_at IS NULL OR p.last_validated_at < $4)`,
		ids, latencies, windowMinutes, batchStart)
	if err != nil {
		return fmt.Errorf("commit validation successes: %w", err)
	}
	return nil
}

// CommitValidationFailures applies one chunk of failed checks. It records the
// measurement only; the backoff advances at batch end when the target quorum
// is healthy.
func (d *DB) CommitValidationFailures(ctx context.Context, batchStart time.Time, windowMinutes int, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	err := d.exec(queryCtx, "commit_validation_successes", `
		UPDATE proxies AS p SET
		    validation_attempts_in_window = CASE
		        WHEN p.window_start_time IS NULL
		          OR NOW() > p.window_start_time + make_interval(mins => $2)
		        THEN 1 ELSE p.validation_attempts_in_window + 1 END,
		    window_start_time = CASE
		        WHEN p.window_start_time IS NULL
		          OR NOW() > p.window_start_time + make_interval(mins => $2)
		        THEN NOW() ELSE p.window_start_time END,
		    is_active = false,
		    latency_ms = NULL,
		    anonymity_level = NULL,
		    last_validated_at = NOW()
		WHERE p.id = ANY($1)
		  AND (p.last_validated_at IS NULL OR p.last_validated_at < $3)`,
		ids, windowMinutes, batchStart)
	if err != nil {
		return fmt.Errorf("commit validation failures: %w", err)
	}
	return nil
}

// CommitValidationBackoff advances the failure streak and schedule for a
// batch's failures, guarded so a retried batch does not count twice.
func (d *DB) CommitValidationBackoff(ctx context.Context, batchStart time.Time, ids []int64, maxBackoff time.Duration) error {
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	if maxBackoff <= 0 {
		return d.exec(queryCtx, "commit_validation_backoff", `
			UPDATE proxies
			SET consecutive_failures = consecutive_failures + 1
			WHERE id = ANY($1)
			  AND (next_validate_after IS NULL OR next_validate_after < $2)`,
			ids, batchStart)
	}
	maxMinutes := int(maxBackoff.Minutes())
	err := d.exec(queryCtx, "commit_validation_backoff", `
		UPDATE proxies SET
		    consecutive_failures = consecutive_failures + 1,
		    next_validate_after = NOW() + make_interval(mins => LEAST($2::int, (30 * power(2, LEAST(consecutive_failures, 10)))::int))
		WHERE id = ANY($1)
		  AND (next_validate_after IS NULL OR next_validate_after < $3)`,
		ids, maxMinutes, batchStart)
	if err != nil {
		return fmt.Errorf("commit validation backoff: %w", err)
	}
	return nil
}

// FlushFeedbackStats writes one acknowledged batch of minute aggregates. The
// ledger row makes a retried flush with the same id a no-op.
func (d *DB) FlushFeedbackStats(ctx context.Context, records []MinuteRecord, flushID string) error {
	if len(records) == 0 {
		return nil
	}
	sort.Slice(records, func(i, j int) bool {
		if !records[i].Minute.Equal(records[j].Minute) {
			return records[i].Minute.Before(records[j].Minute)
		}
		return records[i].Source < records[j].Source
	})
	minutes := make([]time.Time, len(records))
	sources := make([]string, len(records))
	successes := make([]int32, len(records))
	failures := make([]int32, len(records))
	for index, record := range records {
		minutes[index] = record.Minute
		sources[index] = record.Source
		successes[index] = int32(record.Success)
		failures[index] = int32(record.Failure)
	}
	return d.withRetry(ctx, "flush_feedback_stats", func(ctx context.Context, tx pgx.Tx) error {
		var returned string
		err := tx.QueryRow(ctx, `
			INSERT INTO feedback_flush_commits (flush_id)
			VALUES ($1::uuid)
			ON CONFLICT (flush_id) DO NOTHING
			RETURNING flush_id::text`, flushID).Scan(&returned)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already committed
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO source_stats_by_minute (minute, source_name, success_count, failure_count)
			SELECT * FROM unnest($1::timestamptz[], $2::varchar[], $3::int[], $4::int[])
			ON CONFLICT (minute, source_name) DO UPDATE SET
			    success_count = source_stats_by_minute.success_count + EXCLUDED.success_count,
			    failure_count = source_stats_by_minute.failure_count + EXCLUDED.failure_count`,
			minutes, sources, successes, failures); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM feedback_flush_commits WHERE committed_at < NOW() - interval '7 days'`)
		return err
	})
}

// GetDailyStats returns one source's totals over [start, end).
func (d *DB) GetDailyStats(ctx context.Context, source string, start, end time.Time) (int64, int64, bool, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	var success, failure int64
	err := d.pool.QueryRow(queryCtx, `
		SELECT COALESCE(SUM(success_count), 0), COALESCE(SUM(failure_count), 0)
		FROM source_stats_by_minute
		WHERE source_name = $1 AND minute >= $2 AND minute < $3`, source, start, end).Scan(&success, &failure)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, false, nil
	}
	if err != nil {
		return 0, 0, false, err
	}
	return success, failure, true, nil
}

// GetTimeseriesStats returns per-minute rows for one source over [start, end).
func (d *DB) GetTimeseriesStats(ctx context.Context, source string, start, end time.Time) ([]MinuteStat, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		SELECT minute, success_count, failure_count
		FROM source_stats_by_minute
		WHERE source_name = $1 AND minute >= $2 AND minute < $3
		ORDER BY minute`, source, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []MinuteStat
	for rows.Next() {
		var row MinuteStat
		row.Source = source
		if err := rows.Scan(&row.Minute, &row.Success, &row.Failure); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// GetOverviewStats returns every source's minute rows over [start, end).
func (d *DB) GetOverviewStats(ctx context.Context, start, end time.Time) ([]MinuteStat, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		SELECT source_name, minute, success_count, failure_count
		FROM source_stats_by_minute
		WHERE minute >= $1 AND minute < $2
		ORDER BY source_name, minute`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []MinuteStat
	for rows.Next() {
		var row MinuteStat
		if err := rows.Scan(&row.Source, &row.Minute, &row.Success, &row.Failure); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// GetDistinctSources uses a recursive skip-scan so it reads one index entry
// per source instead of scanning every minute row.
func (d *DB) GetDistinctSources(ctx context.Context) ([]string, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		WITH RECURSIVE t AS (
		    (SELECT source_name FROM source_stats_by_minute ORDER BY source_name LIMIT 1)
		    UNION ALL
		    SELECT (SELECT source_name FROM source_stats_by_minute
		            WHERE source_name > t.source_name ORDER BY source_name LIMIT 1)
		    FROM t WHERE t.source_name IS NOT NULL
		)
		SELECT source_name FROM t WHERE source_name IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sources []string
	for rows.Next() {
		var source string
		if err := rows.Scan(&source); err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, rows.Err()
}

// exec runs one mutation with the configured retry policy for transaction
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
		time.Sleep(delay)
	}
	return nil
}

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
		time.Sleep(delay)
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

// DatabaseTarget reports the connected settings, for doctor.
func (d *DB) DatabaseTarget() config.Target {
	return d.cfg.Target()
}

// CheckSchema reports whether the rebuilt-from-SQL schema is present.
func (d *DB) CheckSchema(ctx context.Context) (bool, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	var columns int
	err := d.pool.QueryRow(queryCtx, `
		SELECT COUNT(*) FROM information_schema.columns
		WHERE table_name = 'proxies'
		  AND column_name IN ('consecutive_failures', 'next_validate_after', 'last_seen_at')`).Scan(&columns)
	if err != nil {
		return false, err
	}
	var tables int
	err = d.pool.QueryRow(queryCtx, `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_name IN ('proxies', 'proxy_source_fetch_state', 'source_stats_by_minute', 'feedback_flush_commits')`).Scan(&tables)
	if err != nil {
		return false, err
	}
	return columns == 3 && tables == 4, nil
}
