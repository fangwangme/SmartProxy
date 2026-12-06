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
2. **Validate.** Background cycles check proxies against `validation_targets`
   (HTTPS by default) to maintain `is_active` — a tie-breaking signal, never an
   admission gate. Failed proxies back off exponentially, freezing backoff when
   targets themselves are unhealthy.
3. **Score.** Every `/feedback` report updates the proxy's per-source score:
   `score = 100 × min(slow, fast)`, two moving averages starting at a 5% prior
   and decaying back toward it over time (24 h half-life).
4. **Select.** Each source keeps a candidate pool (300 by default: 270 ranked
   by score + 30 rotating exploration slots), rebuilt every 60 s. Handouts draw
   uniformly from exploration 10% of the time and otherwise from the ranked
   slots weighted by score (softmax).

Scores live in memory and are saved to a compact JSON backup (`scoring_version
= 2`) every five minutes and on shutdown, restoring on startup when at most
12 hours old.

## Quick start

Requirements: **Go 1.26+**, **PostgreSQL**, and **Bun** (for the dashboard).

```bash
git clone https://github.com/fangwangme/SmartProxy.git && cd SmartProxy
go build -o smartproxy ./cmd/smartproxy
(cd dashboard && bun install && bun run build)     # optional; serves dashboard at /

cp config/config.example.toml config/config.toml  # set [database], [sources], allowed_ips
psql -h localhost -U <user> -d <db> -f config/database_setup.sql

./smartproxy doctor                               # verify config, DB/schema, port
./smartproxy start                                # detach; or `./smartproxy serve`
```

Once running (default port `6942`, dashboard at `http://localhost:6942/`),
clients follow a one-handout, one-report loop:

```bash
# 1. Get a proxy (returns http, https, protocol, source, handout_id)
curl -s 'http://127.0.0.1:6942/get-proxy?source=default'

# 2. Report the task outcome (100/7 = success, 4 = failure)
curl -s -X POST http://127.0.0.1:6942/feedback \
  -H 'Content-Type: application/json' \
  -d '{"source":"default","proxy":"http://192.0.2.10:8080","status":100,"response_time_ms":420,"handout_id":"..."}'
```

> **Full guide:** See **[docs/usage.md](docs/usage.md)** for complete
> step-by-step instructions — PostgreSQL setup (Linux/macOS), minimal
> `config.toml` example, smoke testing, Python scraper integration, hot reload
> and daily operations, upgrading from v3.3.8, and troubleshooting.

## HTTP API & CLI

| Route | Access | Purpose |
|---|---|---|
| `GET /get-proxy?source=<name>` | external | Draw a proxy + `handout_id` (`404` only if the DB has no proxies). |
| `GET /get-premium-proxy` | external | Draw a proven active proxy (≥ 50 reports, score > prior) or `404`. |
| `POST /feedback` | external | Report outcome (`100`/`7` success, `4` failure, others unscored); echoes `handout_id` for dedup/mismatch checks. |
| `GET /api/status`, `/api/sources`, `/api/stats/*` | external | Operational status and dashboard statistics. |
| `GET /live`, `/ready`, `/health`, `/metrics` | internal | Direct localhost-only probes and Prometheus metrics. |
| `POST /reload-sources`, `POST /backup-stats` | internal | Direct localhost-only hot reload and manual score backup. |

- **CLI:** `./smartproxy {serve|start|stop|restart|status|logs|backup|reload|doctor|config migrate|version|help}` (`./smartproxy help` for flags).
- **Configuration:** TOML only (`config/config.toml`). Every key and default is
  documented in [config/config.example.toml](config/config.example.toml). Most
  settings hot-reload via `./smartproxy reload`; see
  [docs/usage.md](docs/usage.md#settings-that-require-a-restart) for
  restart-only keys.

## Documentation

- **[docs/usage.md](docs/usage.md)** — End-to-end setup, client integration,
  operations, v3.3.8 upgrade guide, and troubleshooting.
- **[docs/specs/proxy-quality-scoring.md](docs/specs/proxy-quality-scoring.md)** —
  Scoring model, candidate pool selection, outage guard, and persistence.
- **[docs/specs/service-runtime.md](docs/specs/service-runtime.md)** —
  HTTP hardening, wire contracts, scheduler, shutdown, logging, and v3.3.8
  compatibility matrix.
- **[dashboard/README.md](dashboard/README.md)** — Dashboard architecture and
  frontend development.
- **[CHANGELOG.md](CHANGELOG.md)** — Release history and migration notes.

## Development

```bash
go test -race -count=1 ./...
(cd dashboard && bun run test && bun run typecheck && bun run lint && bun run build)
```

For PostgreSQL integration tests, worktree test-environment isolation, and
branch workflow, see [AGENTS.md](AGENTS.md).
