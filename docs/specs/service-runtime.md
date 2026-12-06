# Service Runtime

What the SmartProxy process does around the scoring and routing contract of
[proxy-quality-scoring.md](proxy-quality-scoring.md): its HTTP surface, how it
holds state, schedules work, talks to PostgreSQL and the network, shuts down,
logs, and is operated. Since issue #36 the service is a single Go binary; the
last Python release is v3.3.8, and section 13 lists every intentional
difference from it.

## 1. Process

One binary, `smartproxy`, built with `go build -o smartproxy ./cmd/smartproxy`
at the repository root. One process serves HTTP and runs the background work;
there are no worker processes, because leases and reputation live in that
process's memory. The dashboard is the existing Bun/React build, served from
`.local/dist`; `/` answers 404 until it exists.

The project root is the directory holding `config/` and `go.mod`. Every
relative path in the config, the PID file, logs, the backup, and the dashboard
build resolve against it, never against the caller's working directory.

## 2. HTTP surface

The routes, their methods, status codes, and JSON shapes are those of v3.3.8,
with the additions below. Every response carries `X-Server-Time`, the server's
local time in RFC 3339 with seconds and UTC offset.

| Route | Access | Notes |
| --- | --- | --- |
| `GET /live`, `GET /ready`, `GET /health`, `GET /metrics` | internal | `/health` also reports `version` |
| `POST /reload-sources`, `POST /backup-stats` | internal | |
| `GET /get-proxy?source=`, `GET /get-premium-proxy` | external | response adds `handout_id` |
| `POST /feedback` | external | accepts an optional `handout_id` (section 3) |
| `GET /api/sources`, `GET /api/stats/daily`, `GET /api/stats/timeseries`, `GET /api/stats/overview` | external | `/api/sources` reads a cache and never answers 503; `timeseries` and `overview` rows add `ts`, the slot's RFC 3339 start |
| `GET /api/status` | external | new, read-only: `version`, active, reserve and premium counts, `is_validating`, each source's outage-guard state, `unmatched_feedback_total` |
| `GET /`, `GET /{path}` | external | dashboard files; a path that is not a regular file falls back to `index.html` |

Every `GET` route also answers `HEAD`, as Flask did; any other method on a
dashboard path is `405`, not `404`.

**Access.** Internal routes answer only a loopback peer (IPv4, IPv6, and
IPv4-mapped loopback) that sends none of the forwarding headers
`X-Forwarded-For`, `Forwarded`, `X-Real-IP`, `X-Forwarded-Host`,
`X-Forwarded-Proto`, `X-Forwarded-Port`, `X-Forwarded-By`. External routes
answer loopback and `[server] allowed_ips`; behind a trusted reverse proxy
(`trust_proxy_headers`, `trusted_proxy_ips`) the client is the first
`X-Forwarded-For` entry, walking right to left, that is not a trusted proxy,
and a malformed chain is refused. Refusals are `403` with a JSON error.

**Browsers.** A browser on an allowed machine is not a trusted client: any web
page it opens can send requests to the service. Therefore:

- CORS headers are sent only on `/api/*`, and only for an `Origin` listed in
  `[server] cors_allowed_origins` (empty by default). `OPTIONS /api/*` passes
  the same IP allowlist and answers `204` for CORS preflight (emitting
  `Access-Control-Allow-*` headers only for listed origins). The dashboard is
  same-origin and needs none. No route ever answers
  `Access-Control-Allow-Origin: *`.
- Internal routes and `POST /feedback` refuse with `403`, before doing
  anything, any request that carries an `Origin` header or
  `Sec-Fetch-Site: cross-site`. Scrapers, the CLI, and monitoring send
  neither. Without this rule a page could trigger `POST /reload-sources` or
  `POST /backup-stats`, which need no body and so are "simple" requests no
  CORS policy blocks.

**Bounds.** Request bodies are capped at 64 KiB; header size, read-header and
idle timeouts are bounded; concurrent connections are capped by
`[server] connection_limit`.

## 3. Feedback wire contract

`POST /feedback` takes `source` (string, at most 50 characters), `proxy`
(string), `status` (integer, not boolean), and optionally `response_time_ms`
(a finite, non-negative number up to `max_feedback_latency_ms`; it is
truncated to whole milliseconds), `failure_kind`
(string; `dead` fans out, see the scoring spec section 5) and `handout_id`
(string). Anything else of the wrong type is `400`. Status semantics are the
scoring spec's section 1a.

| Case | Response | Scored |
| --- | --- | --- |
| first report | `200 {"message": "Feedback received."}` | yes |
| status outside the protocol | `200 {"message": "...", "scored": false, "hint": "..."}` | no |
| `handout_id` already reported | `200 {"message": "Feedback already processed.", "duplicate": true}` | no; counted in `smartproxy_feedback_duplicate_total` |
| `handout_id` names a handout of another source or proxy | `400` with a JSON error | no; counted in `smartproxy_feedback_mismatch_total` |
| `handout_id` unknown (expired, evicted, or from before a restart) | as a first report | yes; counted as unmatched |

The handout memory keeps an id for at least
`max(proxy_inflight_timeout_seconds, 300)` seconds, within a bounded entry
count; ids evicted early are counted in
`smartproxy_feedback_dedup_evictions_total`. Closing a lease by id is
constant-time. A report without `handout_id` behaves exactly as in v3.3.8.

## 4. State and concurrency

- All reputation state - every source's stats and leases, outage guards and
  their journals, the premium list - is guarded by one lock. Nothing under it
  touches the database or the network (backup file I/O and per-request debug
  logs run after releasing the lock; rare state-transition logs write to the
  log sink).
- Configuration, candidate pools with their cumulative weights, the premium
  list as served, and the active/reserve view are published together as one
  immutable snapshot through an atomic pointer. A handout reads one snapshot,
  then takes the lock only to record the lease.
- Counters are updated under the state lock. Diagnostic maps written by
  background work (validation target failures, the dashboard source list,
  fetch job state) have a single owner or their own lock; none is read and
  written unsynchronized.
- The set of `(source, status)` pairs remembered for the "unscored status"
  warning is bounded (256 entries); beyond it occurrences are only counted.

## 5. Scheduler

Intervals are measured on the monotonic clock. Every periodic job - validation,
feedback flush, backup, source refresh, pool refresh, each fetch job - runs as
a single flight: when it falls due while still running, one follow-up run is
marked pending and no further copies queue. Pending and running jobs are
exported as `smartproxy_scheduler_pending_jobs{job=...}`.

Startup runs restore, the first sync, and the first source refresh itself.
Validation and the feedback flush are due on the scheduler's first tick, as in
v3.3.8, so `/ready` recovers immediately from a warm restore. Backup, source
refresh, and pool refresh keep their full interval from the end of startup, so
the first tick neither repeats that work nor overwrites a backup file the
restore skipped as too old. On a cold start (no active proxies) validation runs
as soon as the first fetches have committed.

## 6. Shutdown

On `SIGINT` or `SIGTERM`, within `shutdown_deadline_seconds`:

1. Stop accepting connections and drain in-flight HTTP requests; requests still
   running when the drain budget ends are closed. After this step no request
   can change reputation or the minute counts.
2. Cancel the scheduler and wait for running jobs within what remains of the
   drain budget.
3. Write the final backup.
4. Flush the feedback buffer, including the current minute.
5. Close the database pool and the log sinks.

A part of the deadline is reserved for steps 3 and 4 (at least one second, at
most eight, about 40% of the deadline). Cancellation is cooperative: a step
checks the deadline between operations but an in-progress `fsync` or rename is
not interrupted; the `stop` command's `SIGKILL` after `shutdown_deadline_seconds + 2`
is the hard bound. A shutdown performs exactly one backup.

## 7. PostgreSQL

Every query and transaction runs under `[database] query_timeout_seconds`
(default 15). Broken connections are evicted by the pool, never returned to
it; an error surfaces as the original driver error, never masked by a failed
rollback. Write transactions retry serialization failures and deadlocks
(`40001`, `40P01`) up to `write_max_retries` with exponential backoff from
`write_retry_base_ms`. Minute aggregates are flushed through the idempotent
commit ledger: a flush is acknowledged only after it commits, and a retried
flush never counts twice. The in-memory aggregate queue holds at most seven
days of minutes: during a longer outage the oldest minutes are dropped, the
loss is logged, and the dropped aggregate/report counters are exported as
`smartproxy_feedback_buffer_dropped_*_total`.

## 8. Time

Minute buckets are keyed by the absolute minute (Unix time / 60), so a
daylight-saving fall-back hour never merges two minutes, and are written as
`timestamptz` instants. Dashboard days, hours, and slot labels are computed in
the process's time zone, not the database session's: a day query covers the
instants from that day's local midnight to the next, and the time-series slots
are generated from those instants, so a day has 23 or 25 hours of slots across
a DST change. The dashboard falls back to its own clock when `X-Server-Time`
is missing.

## 9. Outbound requests

- **Fetcher.** Honours the environment's proxy settings (`https_proxy`,
  `http_proxy`, `no_proxy`), as the `curl` it replaces did; follows redirects;
  retries transient failures. A response larger than
  `[fetcher] max_response_bytes` (default 20 MiB) is a failure, never a
  truncated success.
- **Validator.** Never uses environment proxies - only the proxy under test.
  It connects with `validation_connect_timeout_s` (default 2.5 s) inside the
  overall `validation_timeout_s`, checks multiple targets concurrently and
  stops as soon as the outcome is decided, and reads at most 64 KiB of a
  response; a larger or malformed body is a `malformed_response` failure.
  Protocols: `http`, `https`, `socks4` (with remote hostname resolution) and
  `socks5`.

## 10. Logging

The service writes a daily file `<log_dir>/<base>_YYYY-MM-DD.log`, compresses
completed files to `.gz`, and keeps `log_retention_days` daily files (default
3, including today). Older `.log` / `.log.gz` files are deleted at startup and
at the midnight rollover; a service restarted every day also compresses the
previous files it did not roll over itself. Rollover cleanup and compression
run on a background worker, so a large previous file does not block logging;
shutdown waits for that worker. When started in the background,
anything the runtime writes outside the logger - panics, fatal runtime errors -
goes to `<log_dir>/smartproxy.stderr.log`. That file rotates to a single `.1`
backup at 10 MiB and is not part of the daily retention; `status` and `doctor`
show its path and size.

The operator debugs production by reading these logs, so the log is part of
the contract. At the default level it records, each on one line with
`key=value` fields:

- startup and shutdown, step by step, with timings;
- each validation batch: size by origin (new, active, failed), pass rate and
  failure kinds per target, the target-health verdict, and duration;
- each pool rebuild: per source, visible, ranked, and exploration counts and
  the top score;
- outage-guard transitions with the window's ratio, baseline, distinct proxies
  and rolled-back count;
- reload results, backup and flush outcomes with timings, and fetch results
  per source.

At debug level it also records each handout and each feedback decision
(scored, unscored, duplicate, mismatch, unmatched) with the score change.

## 11. Operation

`./smartproxy <command> [--config <path>] [--debug] [--no-restore]`; with no
command it prints help. The default config is `config/config.toml`; the
service reads no other format. `serve` runs in the foreground, and `start`
detaches.

| Command | Behaviour |
| --- | --- |
| `serve` | foreground |
| `start` | detach, write the PID file (refusing to replace a live foreign PID), wait for the child's readiness pipe after it binds the listener, report |
| `stop` | verify the PID belongs to this binary, `SIGTERM`, wait `shutdown_deadline_seconds + 2`, re-verify, then `SIGKILL`; no separate backup request |
| `restart` | `stop`, aborting with its exit code if it fails, then `start` |
| `status` | PID, uptime, URL, log and stderr paths, `/health` summary |
| `logs [-n N] [-f]` | tail the current log file; a bare `logs` follows, `-n N` prints recent lines and exits, `-f` follows |
| `backup`, `reload` | call the endpoint, parse the JSON reply, print the summary |
| `doctor` | config syntax and drift, database reachability and schema, dashboard build, backup readability and snapshot age (mtime fallback), port |
| `config migrate [--config PATH] [--output PATH] [--force]` | convert a legacy INI file to TOML offline; the runtime loader validates the result and the target is replaced atomically |
| `version`, `help` | |

Every command exits `0` on success and non-zero on any failure, timeout, or
unexpected reply. The built-in `start`/`stop` commands manage the service
lifecycle directly.

The schema is created by running `config/database_setup.sql` on an empty
database, documented in `help` and the README. The file is idempotent and
incremental: on an existing database the same command applies added columns
and indexes in place, keeping the data. Only a change the CHANGELOG marks as
destructive requires dropping the database or its tables first. The binary
never changes the schema.

## 12. Test environment

A run from a worktree is the test version. It reports its version with a
` (test)` suffix in `version`, `/health`, `/api/status`, and the dashboard
footer; the version source itself is unchanged. It reads a separate test
config naming only local resources - a throwaway PostgreSQL instance and a
port other than the production one - and at startup it refuses to run when
its database target matches the production config's. The recipe is
`AGENTS.md` "Test Environment".

## 13. Compatibility with v3.3.8

**Unchanged:** the HTTP routes, methods, status codes, and response fields;
the feedback status protocol; the two-speed scoring formulas and defaults; the
candidate pool, its strategies, the premium contract, and the outage guard's
thresholds; every existing setting; the `scoring_version = 2` backup format,
readable in both directions; the Prometheus metric names and labels that exist
in v3.3.8; the CLI's command names.

**Intentionally changed:**

| Area | v3.3.8 | Now |
| --- | --- | --- |
| Small pools | exploration collapses to zero | proportional (scoring 4.2) |
| Pool sync | clears newcomers' leases | never clears a live lease (scoring 4.3) |
| Unmatched | missed unknown proxy / wrong source | counted (scoring 4.3) |
| Outage guard | rollback only in the reporting source | every source, premium restored, paused targets skipped (scoring 5) |
| Handouts | anonymous FIFO | `handout_id`, dedup, mismatch refusal (section 3) |
| Validation target | `http://httpbin.org/get` | `https://httpbin.org/get`; `anonymity_level` empty |
| Failed proxies | oldest-first queue | exponential backoff, frozen while targets are unhealthy, `last_seen_at` priority |
| Backup | every hour, indented, global-lock deep copy | every 5 minutes, compact, point-in-time copy |
| Browsers | `Access-Control-Allow-Origin: *` everywhere | section 2 |
| Shutdown | flush and backup while HTTP still runs; two backups on `stop` | section 6 |
| Reload | re-fetches every source | keeps unchanged jobs' schedules; a new source starts at the prior instead of copying another source's scores |
| Configuration format | INI | TOML only, default `config/config.toml`; the service refuses `.ini` and `config migrate` converts a legacy file offline |
| Schema check | none; queries failed later | startup refuses a database without the v3.4.0 columns and tables, naming `config/database_setup.sql` |
| Defaults | code and example disagreed on four keys | example values are the defaults; `validation_workers` 200, `validation_supplement_threshold` 500 |
| Launcher | 434-line shell script | built-in CLI |

**New keys:** `[server] cors_allowed_origins`; `[database]
query_timeout_seconds`; `[logging] log_retention_days`; `[validator]
validation_connect_timeout_s`,
`failed_backoff_max_hours`, `validation_tls_insecure_skip_verify`; `[fetcher]
max_response_bytes`. `[server] production_threads` and `background_workers`
are accepted with deprecation warnings and ignored; the Go scheduler sizes
itself. `[source_pool] weighted_selection_enabled` is accepted with a warning;
it only maps a `uniform` strategy to `tiered` for legacy compatibility and
does not override the default `softmax`. `[fetcher] curl_retries` and
`curl_retry_delay_s` keep their names and govern the Go fetcher's retries.

**Schema:** `proxies` gains `consecutive_failures`, `next_validate_after` and
`last_seen_at`, and indexes for the validation queues. These are additive:
running `database_setup.sql` once on an existing v3.3.8 database applies them
in place and keeps every row (scoring spec section 6). v3.3.8 runs unchanged
against the new schema, which keeps a rollback possible.
