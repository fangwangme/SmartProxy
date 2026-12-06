package storage

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/jackc/pgx/v5"
)

type SuccessResult struct {
	ID      int64
	Latency int
}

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

func (d *DB) GetNewProxiesToValidate(ctx context.Context, limit int) ([]domain.ValidationCandidate, error) {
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

func (d *DB) GetActiveProxiesToRevalidate(ctx context.Context, intervalMinutes, limit int) ([]domain.ValidationCandidate, error) {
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

// DeleteInactiveProxies removes failed proxies that have not been seen or
// validated since before the cutoff. Active rows are never removed.
func (d *DB) DeleteInactiveProxies(ctx context.Context, before time.Time) (int64, error) {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	tag, err := d.pool.Exec(queryCtx, `
		DELETE FROM proxies
		WHERE NOT is_active
		  AND COALESCE(last_seen_at, last_validated_at, created_at) < $1`, before)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (d *DB) GetEligibleFailedProxies(ctx context.Context, windowMinutes, maxAttempts, limit int, excludeIDs []int64) ([]domain.ValidationCandidate, error) {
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

func scanRows(rows pgx.Rows) ([]domain.ValidationCandidate, error) {
	defer rows.Close()
	var result []domain.ValidationCandidate
	for rows.Next() {
		var row domain.ValidationCandidate
		var port int32
		if err := rows.Scan(&row.ID, &row.Proxy.Protocol, &row.Proxy.IP, &port); err != nil {
			return nil, err
		}
		row.Proxy.Port = int(port)
		result = append(result, row)
	}
	return result, rows.Err()
}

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
	return scanReserveProxies(rows)
}

// GetReserveProxiesExcludingSocks returns reserve rows that a source that
// cannot serve socks proxies can use, so its pool is not under-filled by a
// socks-heavy global page.
func (d *DB) GetReserveProxiesExcludingSocks(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	rows, err := d.pool.Query(queryCtx, `
		SELECT protocol, ip, port
		FROM proxies
		WHERE is_active = false AND protocol NOT IN ('socks4', 'socks5')
		ORDER BY last_validated_at ASC NULLS FIRST, id ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanReserveProxies(rows)
}

func scanReserveProxies(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}) ([]string, error) {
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

func (d *DB) CommitValidationFailures(ctx context.Context, batchStart time.Time, windowMinutes int, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	err := d.exec(queryCtx, "commit_validation_failures", `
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
	maxMinutes := int(math.Ceil(maxBackoff.Minutes()))
	if maxMinutes < 1 {
		maxMinutes = 1
	}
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
