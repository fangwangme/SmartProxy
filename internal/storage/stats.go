package storage

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/fangwangme/SmartProxy/internal/domain"
	"github.com/jackc/pgx/v5"
)

type MinuteRecord struct {
	Minute  time.Time
	Source  string
	Success int64
	Failure int64
}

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

func (d *DB) GetTimeseriesStats(ctx context.Context, source string, start, end time.Time) ([]domain.MinuteStat, error) {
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
	var result []domain.MinuteStat
	for rows.Next() {
		var row domain.MinuteStat
		row.Source = source
		if err := rows.Scan(&row.Minute, &row.Success, &row.Failure); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (d *DB) GetOverviewStats(ctx context.Context, start, end time.Time) ([]domain.MinuteStat, error) {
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
	var result []domain.MinuteStat
	for rows.Next() {
		var row domain.MinuteStat
		if err := rows.Scan(&row.Source, &row.Minute, &row.Success, &row.Failure); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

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
