package storage

import (
	"context"
	"time"
)

type BackoffState struct {
	FailureCount  int
	NextAttemptAt time.Time
	FailureClass  string
}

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

func (d *DB) ClearSourceBackoff(ctx context.Context, source string) error {
	queryCtx, cancel := d.query(ctx)
	defer cancel()
	return d.exec(queryCtx, "clear_source_backoff", `DELETE FROM proxy_source_fetch_state WHERE source_name = $1`, source)
}
