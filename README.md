# SmartProxy

SmartProxy maintains a pool of free proxies for scrapers. It fetches proxy
lists, checks proxy liveness, hands proxies out per use case ("source"), and
learns from client feedback which proxies actually work for each source.

- **Always answers.** `/get-proxy` returns a proxy whenever PostgreSQL holds
  any, including on a cold start with nothing validated or scored yet.
- **Learns per source.** Each source maintains independent proxy scores.
- **Concentrates on what works.** Traffic is drawn by score, with a fixed share
  reserved for trying newcomers and proxies that may have recovered.

## How it works

1. **Fetch.** Each `[proxy_source_*]` list is downloaded on its own interval
   and stored in PostgreSQL. Fetched rows become servable as soon as they
   commit.
2. **Validate.** A background cycle checks proxies against
   `validation_targets` (HTTPS by default), splitting its budget between
   never-checked proxies and live re-checks. The result is `is_active` — a
   tie-breaking signal, never an admission gate. Failed proxies back off
   exponentially, and the backoff does not advance while the targets themselves
   are unhealthy.
3. **Score.** Every `/feedback` report updates the proxy's score for that
   source: `score = 100 × min(slow, fast)`, two moving averages starting at a
   5% prior and decaying back toward it over time (24 h half-life).
4. **Select.** Each source keeps a candidate pool of 300 proxies, rebuilt every
   60 s: 270 ranked by current score and 30 exploration slots rotating over
   everything else, longest-untried first (scaled proportionally in smaller
   pools). Handouts draw uniformly from exploration 10% of the time and
   otherwise from the ranked slots weighted by score (softmax).

Scores live in memory and are saved to a compact JSON backup (`scoring_version
= 2`) every five minutes and on shutdown. On startup the backup is restored if
its recorded timestamp is at most 12 hours old; otherwise proxies start from
the prior.

For a step-by-step walkthrough from `git clone` to production operations, see
[docs/usage.md](docs/usage.md). Design rationale and scoring rules are in
[docs/specs/proxy-quality-scoring.md](docs/specs/proxy-quality-scoring.md);
runtime behavior, HTTP hardening, and the v3.3.8 compatibility matrix are in
[docs/specs/service-runtime.md](docs/specs/service-runtime.md).

## Quick start

Requirements: **Go 1.26+**, **PostgreSQL**, and **Bun** (for the dashboard).

```bash
go build -o smartproxy ./cmd/smartproxy

cp config/config.example.toml config/config.toml   # set [database], port, allowed_ips

# First-time database setup (create role, database, and schema):
sudo -u postgres createuser -P <user>              # on macOS: createuser -P <user>
sudo -u postgres createdb -O <user> <db>           # on macOS: createdb -O <user> <db>
psql -h localhost -U <user> -d <db> -f config/database_setup.sql

(cd dashboard && bun install && bun run build)     # builds .local/dist for /
./smartproxy serve                                 # foreground; or `./smartproxy start`
```

The service listens on port `6942` by default, with the dashboard at
`http://localhost:6942/`. The binary locates the checkout from its own path or
the working directory; set `SMARTPROXY_ROOT` if you move it elsewhere.

**Database schema.** `config/database_setup.sql` is idempotent and incremental:
run it on an empty database to initialize the schema, or on an existing one to
apply additive columns and indexes in place. The binary never modifies the
schema and refuses to start if required tables or columns are missing. Only
releases marked destructive in [CHANGELOG.md](CHANGELOG.md) require dropping
and recreating the database (reputation survives in the JSON backup).

### Upgrading from v3.3.8

v3.3.9 replaces the Python service with a single Go binary and switches
configuration from INI to TOML:

```bash
go build -o smartproxy ./cmd/smartproxy
./smartproxy config migrate                        # config/config.ini -> config/config.toml
psql -h localhost -U <user> -d <db> -f config/database_setup.sql
(cd dashboard && bun install && bun run build)
./smartproxy start
```

Inspect the generated `config/config.toml` and run `./smartproxy doctor` before
starting. Existing v3.3.8 JSON backups restore directly.

## Client integration

One handout, one report:

1. `GET /get-proxy?source=<name>` returns a proxy and a `handout_id`.
2. Use it for one task.
3. `POST /feedback` with the outcome and, optionally, the `handout_id`.

```python
import time, requests

BASE = "http://127.0.0.1:6942"
SOURCE = "insolvencydirect"

handout = requests.get(f"{BASE}/get-proxy", params={"source": SOURCE}, timeout=5).json()
proxies = {"http": handout["http"], "https": handout["https"]}

started = time.monotonic()
try:
    page = requests.get(url, proxies=proxies, timeout=20)
    page.raise_for_status()
    status = 100 if parse(page.text) else 7     # fetched / fetched but no data
except Exception:
    status = 4                                  # request failed

requests.post(f"{BASE}/feedback", timeout=5, json={
    "source": handout["source"],
    "proxy": handout["http"],
    "status": status,
    "response_time_ms": int((time.monotonic() - started) * 1000),
    "handout_id": handout["handout_id"],
})
```

### GET /get-proxy

| Parameter | Description |
|---|---|
| `source` (required) | One of `[sources] predefined_sources`. Unknown names are served from `default_source`. |

```json
{"http": "http://192.0.2.10:8080", "https": "http://192.0.2.10:8080", "protocol": "http", "source": "insolvencydirect", "handout_id": "..."}
```

- `https` repeats the proxy URL so the response works directly as a `requests`
  proxies dict.
- Send `source` back unchanged in `/feedback`.
- `404` means the `proxies` table is empty, never that quality is low.

### POST /feedback

| Field | Description |
|---|---|
| `source` (string, required) | The `source` from the handout, at most 50 characters. |
| `proxy` (string, required) | The proxy URL as handed out. |
| `status` (integer, required) | Task outcome (see table below). |
| `response_time_ms` (number, optional) | Diagnostics only; never affects scoring. Finite, ≥ 0, ≤ `max_feedback_latency_ms` (default 1 day), truncated to whole ms. |
| `failure_kind` (string, optional) | `timeout`, `proxy_error`, `dead`, `blocked`, `slow`, or `content_error`. `dead` applies the failure to every source tracking the proxy (skipping paused sources). |
| `handout_id` (string, optional) | The id from the handout. |

**Status codes**

| `status` | Meaning | Scored as |
|---|---|---|
| `100` | Page fetched and parsed. | success |
| `7` | Page fetched, expected data missing (the proxy delivered). | success |
| `4` | Request failed (connection, timeout, proxy/TLS, non-2xx). | failure |
| anything else | Outside the protocol (e.g. `0`, `1`–`3`, `10`, `200`). | **not scored** |

An unknown status is still accepted (`{"message": "Feedback received; status
not scored.", "scored": false, ...}`): it closes the handout, leaves scores and
minute statistics unchanged, and increments
`smartproxy_feedback_accepted_total{outcome="unscored"}`.

**Handout matching**

- **With `handout_id`**: a repeated report answers
  `{"message": "Feedback already processed.", "duplicate": true}` and scores
  nothing; an id naming a different source or proxy returns `400` and scores
  nothing; an unknown/expired id is scored normally and counted as unmatched.
- **Without `handout_id`**: closes the oldest unexpired lease for that
  `(source, proxy)`. Any report with no open lease (duplicate, late past
  `proxy_inflight_timeout_seconds`, or wrong source) is still scored and
  counted in `smartproxy_feedback_unmatched_total` (for both scored and
  unscored statuses).

### GET /get-premium-proxy

Returns one of the top active proxies across all sources for callers that
prefer `404` over an unproven proxy. Qualifying requires `is_active = true`, at
least `premium_min_usage_count` (50) reports, and a score above the prior.

## Operations

### CLI

```bash
./smartproxy serve                   # run in the foreground
./smartproxy start                   # detach; logs to .local/logs/
./smartproxy stop                    # SIGTERM; writes one final backup
./smartproxy restart                 # stop, then start
./smartproxy status                  # PID, uptime, URL, logs, /health summary
./smartproxy logs                    # follow today's log (-n N prints tail and exits)
./smartproxy backup                  # trigger /backup-stats now
./smartproxy reload                  # hot reload config and sources (/reload-sources)
./smartproxy doctor                  # check config, DB/schema, dashboard, backup, port
./smartproxy config migrate          # convert legacy config.ini to config.toml
./smartproxy version                 # print version (appends " (test)" in a worktree)
./smartproxy help
```

Common flags: `--config PATH` (default `config/config.toml`), `--debug`, and
`--no-restore` (skips restore and writes to a `.no-restore` sibling backup for
experiments). `config migrate` also accepts `--output PATH` and `--force`; it
validates the output with the runtime loader and replaces the target
atomically.

`start` writes `.smart_proxy.pid` (refusing to overwrite a live foreign PID);
`stop` verifies PID ownership, sends `SIGTERM`, waits
`shutdown_deadline_seconds + 2`, re-verifies ownership, and sends `SIGKILL` if
needed. Run only one process per deployment — leases and scores live in
process memory.

### Internal & status endpoints

Internal endpoints are localhost-only and reject any request carrying
forwarding headers (`X-Forwarded-For`, `Forwarded`, `X-Real-IP`,
`X-Forwarded-Host`, `X-Forwarded-Proto`, `X-Forwarded-Port`, `X-Forwarded-By`).
Call them directly on the service port, never through a reverse proxy. Requests
carrying `Origin` or `Sec-Fetch-Site: cross-site` are rejected with `403` on
internal routes and `POST /feedback`.

| Endpoint | Access | Description |
|---|---|---|
| `GET /live` | internal | Process is serving HTTP. |
| `GET /ready` | internal | `200` when DB, scheduler, validation, feedback flush, and usable pool are healthy; else `503`. |
| `GET /health` | internal | `/ready` plus pool counts and `version` (`200` healthy / `503` degraded). |
| `GET /metrics` | internal | Prometheus text exposition. |
| `POST /reload-sources` | internal | Atomically reloads `config.toml`; unchanged fetch jobs keep their schedules. |
| `POST /backup-stats` | internal | Writes the score backup immediately. |
| `GET /api/status` | external | Read-only operational view: `version`, pool counts, `is_validating`, outage guards, `unmatched_feedback_total`. |

CORS headers are emitted only on `/api/*` for origins listed in
`[server] cors_allowed_origins` (empty by default; never `*`).

**Prometheus metrics**

- **Pool**: `smartproxy_active_proxies`, `smartproxy_reserve_proxies`,
  `smartproxy_premium_proxies`, `smartproxy_sources_total`,
  `smartproxy_is_validating`
- **Feedback**: `smartproxy_feedback_accepted_total{outcome=success|failure|unscored}`,
  `smartproxy_success_rate_percent`, `smartproxy_feedback_unmatched_total`,
  `smartproxy_feedback_duplicate_total`, `smartproxy_feedback_mismatch_total`,
  `smartproxy_feedback_dedup_evictions_total`
- **Outage & validation**: `smartproxy_source_outage_guard_active`,
  `smartproxy_source_outage_guard_paused_updates_total`,
  `smartproxy_validation_target_failures_total`
- **Runtime & buffer**: `smartproxy_backup_duration_seconds`,
  `smartproxy_manager_lock_hold_seconds`,
  `smartproxy_plan_refresh_duration_seconds`,
  `smartproxy_scheduler_pending_jobs{job=...}`,
  `smartproxy_feedback_buffer_entries`,
  `smartproxy_feedback_buffer_oldest_age_seconds`,
  `smartproxy_feedback_buffer_dropped_{entries,success,failure}_total`

### Dashboard

`/` serves the React dashboard from `.local/dist`: success rate (solid line)
and request volume (dashed line) per source, one day at a time. It reads
`/api/sources` (cached, never `503`) and `/api/stats/*` (`503` when PostgreSQL
is unavailable). See [dashboard/README.md](dashboard/README.md) for frontend
development.

## Configuration

The service reads `config/config.toml` (TOML only).
[config/config.example.toml](config/config.example.toml) documents every key
and its code default; startup and `doctor` report config drift against it. List
keys (`predefined_sources`, `allowed_ips`, `trusted_proxy_ips`,
`cors_allowed_origins`, `validation_targets`) accept TOML arrays or
comma-separated strings.

**Restart-only settings** (all other settings hot-reload via `./smartproxy reload`):
`[server]` `port`, `connection_limit`; `[database]` connection & pool size
(`host`, `port`, `dbname`, `user`, `password`, `min_connections`,
`max_connections`); `[logging]` `log_dir`, `log_file_base_name`,
`log_retention_days`; `[source_pool]` `proxy_inflight_timeout_seconds`;
`[backup]` `stats_restore_max_age_hours`.

Key sections:

- **`[server]`**: `port` (6942), `connection_limit` (1000), `allowed_ips`,
  `trust_proxy_headers` / `trusted_proxy_ips`, `cors_allowed_origins`,
  `shutdown_deadline_seconds` (20), and `readiness_*` thresholds
  (`readiness_validation_max_age_seconds` default 2400 must exceed
  `validation_window_minutes + validation_interval_seconds`). Legacy
  `production_threads` and `background_workers` are accepted with deprecation
  warnings and ignored.
- **`[database]`**: connection info, pool bounds, `query_timeout_seconds` (15),
  and conflict retry settings (`write_max_retries`, `write_retry_base_ms`).
- **`[logging]`**: `log_dir` (`./.local/logs`), `log_file_base_name` (`proxy`),
  `log_retention_days` (3, including today). Completed daily files are gzipped;
  background stderr goes to `smartproxy.stderr.log` (rotates to `.1` at 10 MiB).
- **`[sources]`**: `predefined_sources` and `default_source`.
- **`[source_pool]`**: `candidate_pool_size` (300), `pool_refresh_seconds` (60),
  `exploration_slots` (30), `selection_strategy` (`softmax`, `weighted`,
  `tiered`, `uniform`), `softmax_temperature` (14), `reliability_*` scoring
  parameters, `proxy_inflight_timeout_seconds` (120), `premium_*`, and
  `outage_guard_*`. Legacy `weighted_selection_enabled` only maps `uniform` to
  `tiered` with a warning.
- **`[source_pool.<source>]`**: per-source overrides for `candidate_pool_size`,
  `exploration_slots`, and `softmax_temperature`. `<source>` must exist in
  `predefined_sources`; unknown names, keys, or out-of-range values fail config
  load.
- **`[validator]`**: `validation_targets` (default `["https://httpbin.org/get"]`,
  leaving `anonymity_level` empty), `validation_workers` (200),
  `validation_batch_limit` (2000), `validation_new_proxy_ratio` (0.5),
  `validation_supplement_threshold` (500), `validation_timeout_s` (10),
  `validation_connect_timeout_s` (2.5), `validation_tls_insecure_skip_verify`
  (false), `validation_window_minutes` (30), `max_validations_per_window` (5),
  and `failed_backoff_max_hours` (24; `0` disables backoff).
- **`[scheduler]`**: `validation_interval_seconds` (120),
  `stats_flush_interval_seconds` (60), `source_refresh_interval_seconds` (300).
- **`[fetcher]`**: timeouts, `curl_retries` / `curl_retry_delay_s`, backoff
  caps (transient 300 s, persistent 1800 s), and `max_response_bytes` (20 MiB).
  Honours `http_proxy` / `https_proxy` / `no_proxy`; the validator never does.
- **`[backup]`**: `stats_backup_enabled` (true),
  `stats_backup_interval_seconds` (300), `stats_backup_path`, and
  `stats_restore_max_age_hours` (12, judged by the JSON timestamp).
- **`[proxy_source_<name>]`**: `url`, `update_interval_minutes`, and optional
  `default_protocol` for bare `ip:port` lines. IP literals only (IPv6 stored
  bracketed).

## Development

```bash
go test -race -count=1 ./...
(cd dashboard && bun run test && bun run typecheck && bun run lint && bun run build)
```

Integration tests run against the throwaway PostgreSQL cluster documented in
[AGENTS.md](AGENTS.md) ("Test Environment"):

```bash
SMARTPROXY_TEST_DSN="host=$PWD/.local/pg/run port=55432 user=smartproxy_test dbname=smartproxy_test" \
  go test -race -count=1 -tags=integration ./...
```

A checkout in a git worktree runs as the test version: its version ends in
` (test)` and startup refuses to connect to the production database. Branching,
worktree, and test conventions are in [AGENTS.md](AGENTS.md).
