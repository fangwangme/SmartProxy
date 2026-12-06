# SmartProxy Usage Guide

End-to-end walkthrough from cloning the repository to running SmartProxy in
production and connecting scrapers.

## Prerequisites

- **Go 1.26+** (to build the service binary)
- **PostgreSQL** (stores discovered proxies, fetch backoff, and minute stats)
- **Bun** (to build the web dashboard; optional if you do not use `/`)

## 1. Clone and build

```bash
git clone https://github.com/fangwangme/SmartProxy.git
cd SmartProxy

go build -o smartproxy ./cmd/smartproxy
(cd dashboard && bun install && bun run build)
```

- `smartproxy` is the single service and management binary.
- `bun run build` writes the dashboard to `.local/dist`. Without it, the API
  still runs normally and `/` returns `404`.

## 2. Set up PostgreSQL

Start PostgreSQL if it is not already running:

- **Linux (systemd / Arch):**
  ```bash
  # First-time cluster initialization on Arch (skip if already initialized):
  sudo -iu postgres initdb -D /var/lib/postgres/data

  sudo systemctl enable --now postgresql
  ```
- **macOS (Homebrew):**
  ```bash
  brew services start postgresql@16   # use your installed formula version
  ```

Create a role, a database, and the schema (on macOS, omit `sudo -u postgres`):

```bash
sudo -u postgres createuser -P proxy_user
sudo -u postgres createdb -O proxy_user proxy_db
psql -h localhost -U proxy_user -d proxy_db -f config/database_setup.sql
```

`config/database_setup.sql` is idempotent: running it again on an existing
database applies additive columns and indexes in place without deleting rows.

## 3. Create `config/config.toml`

Copy the reference config:

```bash
cp config/config.example.toml config/config.toml
```

At minimum, review and update these three sections in `config/config.toml`:

```toml
[server]
port = 6942
# Add remote scraper or dashboard client IPs here (localhost is always allowed).
allowed_ips = ["192.0.2.10"]

[database]
host = "localhost"
port = 5432
dbname = "proxy_db"
user = "proxy_user"
password = "your_password_here"

[sources]
# Declare one source name per target site / scraper use case.
predefined_sources = ["default", "my_site"]
default_source = "default"
```

Optional: tune a specific source's pool width or exploration rate by adding a
`[source_pool.<source>]` table (the name must exist in `predefined_sources`):

```toml
[source_pool.my_site]
candidate_pool_size = 1000
exploration_slots = 100
softmax_temperature = 30.0
# Set false when this source's clients cannot use SOCKS proxies.
supports_socks = false
```

Every key and its default value are documented in
[config/config.example.toml](../config/config.example.toml).

## 4. Run preflight checks

```bash
./smartproxy doctor
```

`doctor` verifies config syntax and drift against `config.example.toml`,
PostgreSQL connectivity and schema presence, the `.local/dist` dashboard build,
backup readability, and port availability. Fix any `FAIL` or `MISSING` line
before starting.

## 5. Start the service

Run in the background (detached):

```bash
./smartproxy start
```

Or run in the foreground (useful for debugging or terminal sessions):

```bash
./smartproxy serve
```

Optional flags for `start` and `serve`:
- `--config PATH` — use a config file other than `config/config.toml`.
- `--debug` — log every handout and feedback decision.
- `--no-restore` — skip restoring the JSON backup and write to a `.no-restore`
  sibling file instead (for experiments).

Run only one SmartProxy process per deployment; leases and scores live in
process memory.

Check status and watch the initial proxy-list fetches commit:

```bash
./smartproxy status
./smartproxy logs
```

Press `Ctrl+C` to exit `logs` (it does not stop the service).

## 6. Verify it works (smoke test)

On a cold start, the configured `[proxy_source_*]` fetchers run immediately and
make their proxies servable as soon as the first list commits (typically a few
seconds).

1. **Check liveness and health:**
   ```bash
   curl -s http://127.0.0.1:6942/live
   curl -s http://127.0.0.1:6942/health
   ```
   `/live` answers `200` immediately. `/health` and `/ready` turn `200 healthy`
   once the database, scheduler, usable pool, first feedback flush, and first
   validation cycle have all succeeded.

2. **Request a proxy:**
   ```bash
   curl -s 'http://127.0.0.1:6942/get-proxy?source=my_site'
   ```
   Example response:
   ```json
   {
     "http": "http://192.0.2.10:8080",
     "https": "http://192.0.2.10:8080",
     "protocol": "http",
     "source": "my_site",
     "handout_id": "2c8d0a4e-..."
   }
   ```

3. **Report feedback:**
   ```bash
   curl -s -X POST http://127.0.0.1:6942/feedback \
     -H 'Content-Type: application/json' \
     -d '{
       "source": "my_site",
       "proxy": "http://192.0.2.10:8080",
       "status": 100,
       "response_time_ms": 420,
       "handout_id": "2c8d0a4e-..."
     }'
   ```
   Response: `{"message":"Feedback received."}`.

4. **Open the dashboard:**
   Visit `http://localhost:6942/`. Minute statistics are flushed to PostgreSQL
   every `stats_flush_interval_seconds` (default 60 s), after which they appear
   in the chart.

## 7. Integrate your scraper

Each request follows a one-handout, one-report loop:

```python
import time
import requests

BASE = "http://127.0.0.1:6942"
SOURCE = "my_site"

handout = requests.get(f"{BASE}/get-proxy", params={"source": SOURCE}, timeout=5).json()
proxies = {"http": handout["http"], "https": handout["https"]}

started = time.monotonic()
failure_kind = None
try:
    resp = requests.get(target_url, proxies=proxies, timeout=20)
    resp.raise_for_status()
    status = 100 if parse(resp.text) else 7   # 100 = parsed, 7 = fetched but missing data
except Exception:
    status = 4                                # 4 = request / proxy / TLS / non-2xx error
    failure_kind = "proxy_error"              # optional; use "dead" to penalize across sources

requests.post(f"{BASE}/feedback", timeout=5, json={
    "source": handout["source"],              # echo the returned source unchanged
    "proxy": handout["http"],
    "status": status,
    "response_time_ms": int((time.monotonic() - started) * 1000),
    "failure_kind": failure_kind,
    "handout_id": handout["handout_id"],      # enables duplicate detection and mismatch checks
})
```

Key protocol rules:
- **Scored status codes:** `100` (fetched and parsed) and `7` (fetched, missing
  data) count as **success**; `4` counts as **failure**. Any other integer is
  accepted (`"scored": false`) and closes the handout without changing scores.
- **High-reliability callers:** use `GET /get-premium-proxy` if you prefer
  `404` over an unproven proxy. It only returns active proxies with at least
  `premium_min_usage_count` (50) reports and a score above the prior.
- **Browser clients:** `POST /feedback` rejects requests carrying `Origin` or
  `Sec-Fetch-Site: cross-site` with `403`. Call it from backend/scraper code.

## 8. Day-to-day operations

### Hot reload after config edits

Edit `config/config.toml` (for example, to add a new source in
`predefined_sources`, tune `[source_pool.<source>]`, or add a `[proxy_source_*]`
feed) and apply without restarting:

```bash
./smartproxy reload
```

Unchanged fetch jobs keep their schedules; new or modified sources fetch right
away, and candidate pools rebuild immediately. If the updated file has an
error, the reload fails safely and the running configuration stays active.

### Settings that require a restart

Run `./smartproxy restart` after changing:
- `[server]` `port`, `connection_limit`
- `[database]` `host`, `port`, `dbname`, `user`, `password`, `min_connections`, `max_connections`
- `[logging]` `log_dir`, `log_file_base_name`, `log_retention_days`
- `[source_pool]` `proxy_inflight_timeout_seconds`
- `[backup]` `stats_restore_max_age_hours`

### Logs, backups, and stopping

```bash
./smartproxy logs           # follow today's log file
./smartproxy logs -n 100    # print last 100 lines and exit
./smartproxy backup         # write the JSON score backup immediately
./smartproxy stop           # graceful SIGTERM: drains HTTP, writes final backup, flushes stats
```

- Daily logs live in `.local/logs/proxy_YYYY-MM-DD.log`; completed days are
  gzipped and pruned after `log_retention_days` (default 3).
- Background crash/stderr output goes to `.local/logs/smartproxy.stderr.log`
  (rotates to `.1` at 10 MiB).

### Remote access and reverse proxies

- **Direct LAN access:** add client IPs to `[server] allowed_ips` and run
  `./smartproxy reload`.
- **Behind a reverse proxy:** set `trust_proxy_headers = true` and list the
  proxy's own IP in `trusted_proxy_ips`.
- **Cross-origin dashboard API calls:** add allowed origins to
  `[server] cors_allowed_origins` (applies to `/api/*` only).
- **Internal endpoints** (`/live`, `/ready`, `/health`, `/metrics`,
  `/reload-sources`, `/backup-stats`) are strictly localhost-only and refuse
  any forwarding header; always call them directly on the service port.

## 9. Upgrading from v3.3.8 (Python)

```bash
./scripts/start_proxy.sh stop                          # flush stats and write final backup
git pull
go build -o smartproxy ./cmd/smartproxy
./smartproxy config migrate                            # config/config.ini -> config/config.toml
psql -h localhost -U proxy_user -d proxy_db -f config/database_setup.sql
(cd dashboard && bun install && bun run build)
./smartproxy doctor
./smartproxy start
```

Inspect the generated `config/config.toml` before starting. Existing v3.3.8
JSON backups (`scoring_version = 2`) are restored automatically as long as they
are within `stats_restore_max_age_hours` (default 12 h).

## 10. Troubleshooting

| Symptom | Cause & fix |
|---|---|
| `404` on `/` | Dashboard build missing. Run `(cd dashboard && bun install && bun run build)`. |
| `404` on `/get-proxy` | `proxies` table is empty. Check `./smartproxy logs` to see if `[proxy_source_*]` downloads succeeded (note that fetchers honour `http_proxy` / `https_proxy`). |
| `403` on `/get-proxy` or `/feedback` | Caller IP is not in `[server] allowed_ips`, or `POST /feedback` carried a browser `Origin` / `Sec-Fetch-Site: cross-site` header. |
| `403` on `/health`, `/metrics`, `/reload-sources` | Internal routes require direct loopback without forwarding headers (`X-Forwarded-For`, etc.). |
| `503` on `/health` or `/ready` right after start | Validation and the initial flush start on the first scheduler tick; `/ready` stays `503` briefly until both finish. Check `dependencies` in the `/ready` JSON to see which check is still false. |
| Startup error about missing tables/columns | Run `psql -h localhost -U <user> -d <db> -f config/database_setup.sql`. |
| Startup error about `.ini` config | Runtime reads TOML only. Run `./smartproxy config migrate` to convert `config/config.ini` to `config/config.toml`. |
