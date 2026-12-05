-- This script sets up the required tables for the Intelligent Proxy Service.
-- It is the schema, not a migration: re-running it DROPS and recreates every
-- table. There is no migration path and the binary never changes the schema.
-- Run it once on an empty database.

-- Drop the tables if they exist to ensure a clean setup.
DROP TABLE IF EXISTS feedback_flush_commits;
DROP TABLE IF EXISTS proxy_source_fetch_state;
DROP TABLE IF EXISTS source_stats_by_minute;
DROP TABLE IF EXISTS proxies CASCADE;

-- =================================================================
-- Table to store the physical attributes and validation status of each proxy.
-- =================================================================
CREATE TABLE proxies (
    -- Unique identifier for the proxy record.
    id SERIAL PRIMARY KEY,

    -- The protocol of the proxy (e.g., 'http', 'socks5').
    protocol VARCHAR(10) NOT NULL,

    -- The IP address of the proxy. Indexed for fast lookups.
    ip VARCHAR(45) NOT NULL,

    -- The port number of the proxy.
    port INT NOT NULL,

    -- The last measured latency in milliseconds. Null if never successfully validated.
    latency_ms INT,

    -- The anonymity level determined during validation. Null under HTTPS targets.
    anonymity_level VARCHAR(20),

    -- The geographical country of the proxy. Can be populated by an IP lookup service.
    country VARCHAR(50),

    -- A boolean flag indicating if the proxy is currently considered alive and usable.
    -- This is a signal for ranking, never an admission test for serving.
    is_active BOOLEAN DEFAULT false,

    -- Timestamp of when the proxy was first added to the database.
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    -- Timestamp of the last validation attempt, pass or fail.
    last_validated_at TIMESTAMPTZ,

    validation_attempts_in_window INT NOT NULL DEFAULT 0,
    window_start_time TIMESTAMPTZ,

    -- Consecutive failed validation checks; cleared by a pass.
    consecutive_failures INT NOT NULL DEFAULT 0,

    -- Exponential backoff: the next time this failed proxy may be checked again.
    next_validate_after TIMESTAMPTZ,

    -- Last time a fetched list still contained this proxy.
    last_seen_at TIMESTAMPTZ,

    -- Ensures that each proxy (protocol, ip, port combination) is unique in the table.
    UNIQUE (protocol, ip, port)
);

-- Never-validated queue: oldest discovery first.
CREATE INDEX idx_proxies_new_queue ON proxies (created_at, id)
    WHERE last_validated_at IS NULL;
-- Live-set revalidation queue: stalest checks first.
CREATE INDEX idx_proxies_revalidate_queue ON proxies (last_validated_at, id)
    WHERE is_active AND last_validated_at IS NOT NULL;
-- Failed queue: due backoff first, then most recently seen, then stalest check.
CREATE INDEX idx_proxies_failed_queue ON proxies (next_validate_after NULLS FIRST, last_seen_at DESC, last_validated_at, id)
    WHERE NOT is_active AND last_validated_at IS NOT NULL;
-- Serves the reserve page: the non-active rows the router falls back on
-- when nothing has been validated yet, never-validated ones first.
CREATE INDEX idx_proxies_reserve_pool ON proxies (is_active, last_validated_at ASC NULLS FIRST, id);

COMMENT ON TABLE proxies IS 'Stores physical attributes and validation status of all discovered proxies.';
COMMENT ON COLUMN proxies.is_active IS 'True if the proxy passed the last validation, false otherwise.';
COMMENT ON COLUMN proxies.consecutive_failures IS 'Consecutive failed checks; a pass clears it.';
COMMENT ON COLUMN proxies.next_validate_after IS 'Failed proxies are not checked again before this instant.';
COMMENT ON COLUMN proxies.last_seen_at IS 'Last fetched-list sighting, stamped at most once an hour.';

CREATE TABLE proxy_source_fetch_state (
    source_name VARCHAR(100) PRIMARY KEY,
    failure_count INT NOT NULL,
    next_attempt_at TIMESTAMPTZ NOT NULL,
    failure_class VARCHAR(20) NOT NULL
);

COMMENT ON TABLE proxy_source_fetch_state IS 'Bounded source-fetch backoff retained across process restarts.';


-- =================================================================
-- Table to store aggregated minute-level feedback statistics.
-- =================================================================
CREATE TABLE source_stats_by_minute (
    -- The absolute minute (a timestamptz instant).
    minute TIMESTAMPTZ NOT NULL,

    -- The name of the target source (e.g., 'insolvencydirect').
    source_name VARCHAR(50) NOT NULL,

    -- The total number of successful requests in this minute.
    success_count INT NOT NULL DEFAULT 0,

    -- The total number of failed requests in this minute.
    failure_count INT NOT NULL DEFAULT 0,

    PRIMARY KEY (minute, source_name)
);

CREATE INDEX idx_source_stats_minute ON source_stats_by_minute (minute);
CREATE INDEX idx_source_stats_by_minute_source_minute ON source_stats_by_minute (source_name, minute);

COMMENT ON TABLE source_stats_by_minute IS 'Stores aggregated success/failure counts for each source per minute.';
COMMENT ON COLUMN source_stats_by_minute.minute IS 'Absolute minute instant; dashboard days are computed in the process time zone.';

CREATE TABLE feedback_flush_commits (
    flush_id UUID PRIMARY KEY,
    committed_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_feedback_flush_commits_committed_at ON feedback_flush_commits (committed_at);

COMMENT ON TABLE feedback_flush_commits IS 'Idempotency ledger for retryable aggregate flush transactions.';

-- Grant permissions to your application's user if necessary.
-- Example: GRANT ALL ON ALL TABLES IN SCHEMA public TO my_proxy_user;
-- Example: GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO my_proxy_user;
