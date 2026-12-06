# SmartProxy

SmartProxy runs a pool of free proxies for scrapers. It fetches proxy lists,
checks which proxies are alive, hands them out per use case ("source"), and
learns from the scrapers' feedback which proxies actually work for that source.

Since v3.3.9 the service is a single Go binary. The React dashboard, the TOML
config format, the HTTP API, the feedback protocol and the
`scoring_version = 2` JSON backup format are the contract.

- **Always answers.** `/get-proxy` returns a proxy whenever the database holds
  any, including on a cold start with nothing validated or scored yet.
- **Learns per source.** The same proxy can be good for one target site and
  blocked by another. Each source keeps its own scores.
- **Concentrates on what works.** Traffic is drawn by score, with a fixed share
  kept for trying newcomers and proxies that may have recovered.

## How it works

1. **Fetch.** Each `[proxy_source_*]` list is downloaded on its own interval
   and stored in PostgreSQL. The first fetch makes its rows servable
   immediately.
2. **Validate.** A background cycle checks proxies against
   `validation_targets` (HTTPS by default), splitting its budget between
   never-checked proxies and re-checks of live ones. The result is `is_active`.
   It decides only what is tried first, never what may be served. Failed
   proxies are re-checked on an exponential backoff that does not advance while
   the targets themselves are unhealthy.
3. **Score.** Every `/feedback` report updates the proxy's score for that
   source: `score = 100 × min(slow, fast)`, two moving averages that start at a
   5% prior. Scores drift back toward the prior over time (24 h half-life).
4. **Select.** Each source keeps a candidate pool of 300 proxies, rebuilt every
   60 s: 270 ranked by current score and 30 exploration slots that rotate over
   everything else, longest-untried first. A small pool keeps a proportional
   exploration share. A handout comes from the exploration slots 10% of the
   time, chosen at random, and otherwise from the ranked slots weighted by
   score (softmax).

Scores live in memory and are saved to a compact JSON backup every five minutes
and on shutdown. On startup the backup is restored if it is at most 12 hours
old; otherwise every proxy starts again from the prior.

The design and the reasons behind it are in
[docs/specs/proxy-quality-scoring.md](docs/specs/proxy-quality-scoring.md);
the HTTP surface, scheduler, shutdown, CLI, logging and the v3.3.8
compatibility matrix are in
[docs/specs/service-runtime.md](docs/specs/service-runtime.md).

## Quick start

Requirements: Go 1.26+, PostgreSQL, and Bun for the dashboard. The project is
distributed as source only: clone it, build it, and run the binary from the
checkout. There is no release binary, installer, systemd unit, or launchd plist.

```bash
go build -o smartproxy ./cmd/smartproxy

cp config/config.example.toml config/config.toml   # then set [database], port, allowed_ips

# First-time database setup (create role, database, and load schema):
sudo -u postgres createuser -P <user>              # on macOS: createuser -P <user>
sudo -u postgres createdb -O <user> <db>           # on macOS: createdb -O <user> <db>
psql -h localhost -U <user> -d <db> -f config/database_setup.sql

(cd dashboard && bun install && bun run build)     # dashboard served at /
./smartproxy serve                                 # foreground; or `./smartproxy start` to detach
```

The service listens on port 6942 by default. The dashboard is at
`http://localhost:6942/` once it has been built. `./smartproxy help` prints
every command. The binary locates the checkout from its own path or the
working directory; set `SMARTPROXY_ROOT` if you move it outside the checkout.

**Database schema.** `config/database_setup.sql` is the only schema definition.
It is idempotent and incremental: run it on an empty database to create the
schema, or on an existing database to apply the current release's added columns
and indexes in place, keeping the data. There is no migration table and the
binary never changes the schema; it refuses to start when the required columns
or tables are missing and names this file. Only a release whose CHANGELOG marks
the change as destructive requires dropping the database (or `dropdb`/`createdb`)
and running the file again; then stored proxies and minute statistics start
over, while scores survive in the JSON backup.

**Test environment.** A run from a git worktree is the test version: its
version string ends in ` (test)`, it refuses to start against the production
database, and AGENTS.md "Test Environment" describes the throwaway PostgreSQL
cluster, the test config and the guard.

## Client integration

One handout, one report:

1. `GET /get-proxy?source=<name>` returns a proxy and a `handout_id`.
2. Use it for one task.
3. `POST /feedback` with the outcome and, optionally, the `handout_id`.

Echoing the id lets the service tell a duplicate report from a first one and
refuse an id that names another source or proxy. A report without it behaves as
before.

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
    status = 4                                  # the request failed

requests.post(f"{BASE}/feedback", timeout=5, json={
    "source": handout["source"],
    "proxy": handout["http"],
    "status": status,
    "response_time_ms": int((time.monotonic() - started) * 1000),
    "handout_id": handout["handout_id"],
})
```

### GET /get-proxy

| Parameter | |
|---|---|
| `source` (required) | One of `[sources] predefined_sources`. An unknown name is served from `default_source`. |

```json
{"http": "http://192.0.2.10:8080", "https": "http://192.0.2.10:8080", "protocol": "http", "source": "insolvencydirect", "handout_id": "..."}
```

- `https` is the same proxy URL, provided so the response can be used directly
  as a `requests` proxies dict.
- Send `source` back unchanged in `/feedback`.
- `404` means the `proxies` table is empty. It never means quality is low.

### POST /feedback

| Field | |
|---|---|
| `source` (string, required) | The `source` from the handout, at most 50 characters. |
| `proxy` (string, required) | The proxy URL as handed out. |
| `status` (integer, required) | The outcome. See the table below. |
| `response_time_ms` (number, optional) | Recorded for diagnostics only; it never affects scoring. Must be finite, ≥ 0 and ≤ `max_feedback_latency_ms` (default one day). |
| `failure_kind` (string, optional) | `timeout`, `proxy_error`, `dead`, `blocked`, `slow` or `content_error`. `dead` applies the failure to every source that tracks the proxy. |
| `handout_id` (string, optional) | The id from the handout. |

**Status codes**

| `status` | Meaning | Scored as |
|---|---|---|
| `100` | Page fetched and parsed. | success |
| `7` | Page fetched, but the expected data was missing. The proxy did its job. | success |
| `4` | The request failed: connection, timeout, proxy, TLS or non-2xx error. | failure |
| anything else | Not part of the protocol (for example `0`, `1`/`2`/`3`, `10`, `200`). | **not scored** |

A status outside the protocol is still accepted. The response is
`{"message": "Feedback received; status not scored.", "scored": false, ...}`.
The handout is closed, the proxy's score and the statistics are left
unchanged, and the report is counted in
`smartproxy_feedback_accepted_total{outcome="unscored"}`.

A `handout_id` already reported answers
`{"message": "Feedback already processed.", "duplicate": true}` and scores
nothing. An id that names another source or proxy is `400` and scores nothing.
An unknown id (expired, evicted, or from before a restart) is treated as a
first report and counted in `smartproxy_feedback_unmatched_total`.

The service records what the client reports and does not check it. A report
that arrives with no outstanding handout (a duplicate, a report later than
`proxy_inflight_timeout_seconds`, or a wrong `source`) is still scored, and is
counted in `smartproxy_feedback_unmatched_total` for scored and unscored
statuses alike.

### GET /get-premium-proxy

Returns one of the best proxies across all sources, for callers that would
rather get nothing than an unproven proxy. A proxy qualifies when it passed
its last validation, has at least `premium_min_usage_count` (50) reports, and
scores above the prior. `404` when none qualifies. This endpoint is opt-in
and, unlike `/get-proxy`, filters by design.

## Operations

### CLI

```bash
./smartproxy serve                   # foreground
./smartproxy start                   # background; logs to .local/logs/
./smartproxy stop                    # SIGTERM; the service writes exactly one final backup
./smartproxy restart
./smartproxy status
./smartproxy logs                    # bare follows; -n N prints recent lines
./smartproxy backup                  # write the score backup now
./smartproxy reload                  # hot reload config and proxy sources
./smartproxy doctor                  # config, database/schema, dashboard, backup, port
./smartproxy config migrate           # legacy config.ini -> config.toml (one shot)
./smartproxy version
./smartproxy help
```

The binary is `smartproxy <command> [--config PATH] [--debug] [--no-restore]`;
with no command it prints help. The default config is `config/config.toml`, and
`--config` must name a TOML file (except `config migrate`, whose input is the
legacy INI). `config migrate` accepts `--output PATH` and `--force` when the
target TOML already exists; it validates the result with the runtime loader and
replaces the target atomically, so a failed conversion leaves the old file
untouched. `start` writes
`.smart_proxy.pid` and refuses to replace a live foreign PID;
`stop` verifies the PID belongs to this binary, sends `SIGTERM`, waits
`shutdown_deadline_seconds + 2`, re-verifies, then `SIGKILL`s.

`start --debug` enables debug logging. `start --no-restore` skips the score
restore and writes to a separate `.no-restore` backup file, for experiments
only. The service is one process: leases and scores are in-process state, so do
not run several copies. The built-in `start`/`stop` are the lifecycle manager;
the repository ships no systemd unit or launchd plist.

### Internal endpoints

These are localhost-only. They also refuse any request that carries a
forwarding header (`X-Forwarded-For`, `Forwarded`, `X-Real-IP`,
`X-Forwarded-Host`, `X-Forwarded-Proto`, `X-Forwarded-Port`,
`X-Forwarded-By`), so call them directly on the service port, never through a
reverse proxy. Browsers are refused too: any request carrying `Origin` or
`Sec-Fetch-Site: cross-site` gets `403` on these routes and on `POST /feedback`.

| Endpoint | |
|---|---|
| `GET /live` | The process is serving HTTP. |
| `GET /ready` | `200` when the database, scheduler, latest validation batch, feedback flush and usable pool are all healthy, otherwise `503`. |
| `GET /health` | `/ready` plus pool counts and `version`; `200` healthy or `503` degraded. |
| `GET /metrics` | Prometheus text. See below. |
| `POST /reload-sources` | Re-reads `config.toml` and applies it atomically. Unchanged fetch jobs keep their schedules; new or changed sources re-fetch at once. Triggerable via `./smartproxy reload`. |
| `POST /backup-stats` | Writes the score backup now. |

`GET /api/status` is the read-only operational view: `version`, active,
reserve and premium counts, `is_validating`, each source's outage-guard state,
and `unmatched_feedback_total`.

CORS headers are sent only on `/api/*`, and only for an `Origin` listed in
`[server] cors_allowed_origins` (empty by default). The dashboard is
same-origin and needs none. No route answers `Access-Control-Allow-Origin: *`.

Metrics: `smartproxy_feedback_accepted_total{outcome=success|failure|unscored}`,
`smartproxy_feedback_unmatched_total`, `smartproxy_feedback_duplicate_total`,
`smartproxy_feedback_mismatch_total`,
`smartproxy_feedback_dedup_evictions_total`, `smartproxy_success_rate_percent`,
`smartproxy_active_proxies`, `smartproxy_premium_proxies`,
`smartproxy_reserve_proxies`, `smartproxy_sources_total`,
`smartproxy_is_validating`, `smartproxy_source_outage_guard_active` and
`..._paused_updates_total`, `smartproxy_validation_target_failures_total`,
`smartproxy_backup_duration_seconds`, `smartproxy_manager_lock_hold_seconds`,
`smartproxy_plan_refresh_duration_seconds`,
`smartproxy_scheduler_pending_jobs{job=...}`,
`smartproxy_feedback_buffer_entries`,
`smartproxy_feedback_buffer_oldest_age_seconds`,
`smartproxy_feedback_buffer_dropped_entries_total`,
`smartproxy_feedback_buffer_dropped_success_total` and
`smartproxy_feedback_buffer_dropped_failure_total`.

### Dashboard

`/` serves the dashboard: success rate (solid line) and request volume (dashed
line) per source, for one day at a time. It reads `/api/sources` (a cache, never
`503`) and `/api/stats/*`, which answer `503` when PostgreSQL is unavailable
rather than reporting zeros. A day with no traffic renders "No traffic
recorded". The build lives in `.local/dist`, which is git-ignored, so every
checkout needs its own `bun run build`. Development: see
[dashboard/README.md](dashboard/README.md).

## Configuration

Everything is in `config/config.toml`. `config/config.example.toml` is the
reference: every key, its default, and a comment. Settings are TOML tables and
scalars; list keys (`predefined_sources`, `allowed_ips`,
`trusted_proxy_ips`, `cors_allowed_origins`, `validation_targets`) accept a
TOML array, while a comma-separated string is still accepted for convenience.
The service reads TOML only. An existing INI deployment is converted once with
`./smartproxy config migrate` (or `--config`/`--output` for another path); the
service then starts from `config/config.toml`. The keys that matter most:

**`[server]`**
- `port` (6942) and `connection_limit` (1000): restart-only.
  `production_threads` and `background_workers` are accepted with deprecation
  warnings and ignored; the Go scheduler sizes itself.
- `allowed_ips`: remote addresses allowed to use the API and dashboard.
  Localhost is always allowed.
- `trust_proxy_headers` and `trusted_proxy_ips`: honour `X-Forwarded-For`
  only from these peers.
- `cors_allowed_origins`: origins allowed to read `/api/*` cross-origin.
- `shutdown_deadline_seconds`: the time allowed to drain, back up and flush on
  stop.
- `readiness_*`: thresholds for `/ready`. `readiness_validation_max_age_seconds`
  (2400) must exceed `validation_window_minutes` plus
  `validation_interval_seconds`.

**`[database]`**: connection settings and pool size; restart-only.
`query_timeout_seconds` (15) bounds every query; `write_max_retries` and
`write_retry_base_ms` retry serialization failures and deadlocks.

**`[logging]`**: `log_dir` (`./.local/logs`), `log_file_base_name`, and
`log_retention_days` (3); restart-only. Completed daily files are gzipped and
older `.log` / `.log.gz` files are deleted. Background crash output goes to
`smartproxy.stderr.log`, which rotates to `.1` at 10 MiB and keeps one backup.

**`[sources]`**
- `predefined_sources`: the source names clients may request.
- `default_source`: the source that serves unknown names.

**`[source_pool]`: routing and scoring**
- `candidate_pool_size` (300), `pool_refresh_seconds` (60),
  `exploration_slots` (30): pool size, rebuild interval, and the rotating
  slots. Exploration gets `exploration_slots / candidate_pool_size` of
  handouts; a pool smaller than `candidate_pool_size` keeps a proportional,
  non-zero share. No value of these can stop the pool from serving.
- `selection_strategy` (`softmax`), `softmax_temperature` (14),
  `selection_weight_floor`, `top_tier_load_percentage`: how the ranked slots
  are weighted. Options are `uniform`, `tiered`, `weighted` and `softmax`.
  The old `weighted_selection_enabled` is accepted with a warning; it only maps
  a `uniform` strategy to `tiered` for legacy compatibility, and does not
  override the default `softmax`.
- `reliability_prior` (0.05), `reliability_slow_alpha` (0.12),
  `reliability_fast_alpha` (0.30), `reliability_decay_half_life_hours` (24):
  the scoring model.
- `proxy_inflight_timeout_seconds` (120): how long a handout waits for its
  report before it is closed; restart-only.
- `premium_pool_size` and `premium_min_usage_count`: the premium endpoint.
- `outage_guard_*`: pauses score updates for a source when nearly every proxy
  fails at once, which points to the target site or the client rather than the
  proxies.
- `max_pool_size`, `top_tier_size`, `stats_pool_max_multiplier`: bound the
  reported tier lists and the retained history of dead proxies.

**`[source_pool.<source>]`: per-source overrides**
- Overrides `candidate_pool_size`, `exploration_slots`, and `softmax_temperature`
  for a specific target source. Unspecified keys and sources without a section
  retain the `[source_pool]` values.
- `<source>` must be declared in `[sources] predefined_sources`; an unknown
  source name, an unrecognized key, or an out-of-range value fails the load
  (startup raises; `/reload-sources` keeps the running config).

**`[validator]`**
- `validation_target` and `validation_targets`: absolute HTTP(S) URLs. The
  default is `https://httpbin.org/get`; through a CONNECT tunnel
  `anonymity_level` is left empty.
- `validation_workers` (200), `validation_batch_limit`,
  `validation_new_proxy_ratio`, `validation_supplement_threshold` (500):
  concurrency, cycle size, the share for never-checked proxies, and the
  threshold below which recent failures supplement a cycle.
- `validation_window_minutes`, `max_validations_per_window` and
  `failed_backoff_max_hours` (24; 0 disables): re-check cadence and the
  exponential backoff for failures.
- `validation_connect_timeout_s` (2.5) and
  `validation_tls_insecure_skip_verify` (false).

**`[scheduler]`**: intervals for validation, stats flush and source refresh.

**`[fetcher]`**: connect/total timeouts, retries and backoff. A transient
failure backs off up to 300 s; a permanent one (for example a 404) backs off up
to 1800 s. A response larger than `max_response_bytes` (20 MiB) is a failure,
never a truncated success. Downloads honour `http_proxy`, `https_proxy` and
`no_proxy`; the validator never does.

**`[backup]`**: `stats_backup_interval_seconds` (300), `stats_backup_path`,
and `stats_restore_max_age_hours` (12). The age is read from the timestamp
inside the file, never from its mtime.

**`[proxy_source_<name>]`**: `url`, `update_interval_minutes`, and
`default_protocol` for lines that are a bare `ip:port`. Hostnames are not
accepted; IPv6 addresses are stored bracketed.

## Development

```bash
go test -race -count=1 ./...
cd dashboard && bun run test && bun run typecheck && bun run lint && bun run build
```

Integration tests need the throwaway PostgreSQL cluster described in AGENTS.md
"Test Environment":

```bash
SMARTPROXY_TEST_DSN="host=$PWD/.local/pg/run port=55432 user=smartproxy_test dbname=smartproxy_test" \
  go test -race -count=1 -tags=integration ./...
```

Branching, worktrees and test conventions are in [AGENTS.md](AGENTS.md).
