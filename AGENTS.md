## Development Environment

- Go: **1.26+** (the module declares it; `go.mod` is the source of truth).
  Build with `go build -o smartproxy ./cmd/smartproxy` at the repository root.
  The project is distributed as source only; there is no release binary or
  installer.
- Node.js: `cd dashboard && bun install`, then `bun run build` — the server
  serves the dashboard from `.local/dist` (git-ignored, per checkout), and `/`
  answers 404 until that build exists.
- PostgreSQL: the service needs a database created from
  `config/database_setup.sql`. The file is idempotent and incremental: on an
  existing database it applies added columns and indexes in place and keeps the
  data. There is no migration framework and the binary never changes the
  schema; only a release the CHANGELOG marks as destructive needs a drop and
  recreate. Scores live in the JSON backup, not in PostgreSQL.

Run `./smartproxy <command>` from the repository root; the binary walks up from
its own path or the working directory to find `go.mod` and `config/`. Set
`SMARTPROXY_ROOT` if you move it outside the checkout. There is no shell shim,
Makefile, systemd unit, or launchd plist.

## Testing

```bash
go test -race -count=1 ./...
```

Tests that need PostgreSQL use the `integration` build tag and
`SMARTPROXY_TEST_DSN`:

```bash
SMARTPROXY_TEST_DSN="..." go test -race -count=1 -tags=integration ./...
```

Configuration tests load real `.toml` files written to a temp
directory; do not build a config by hand, or a key that is not actually parsed
silently falls back to its default.

Dashboard checks:

```bash
cd dashboard && bun run test && bun run typecheck && bun run lint && bun run build
```

## Test Environment

A run from a worktree is the test version (`docs/specs/service-runtime.md`
section 12). It never connects to the production database and never uses the
main checkout's `.local/` data; it is told apart by its project root's `.git`
being a file (a worktree) rather than a directory.

- **Marker.** The test version prints its version with a ` (test)` suffix in
  `version`, `/health`, `/api/status` and the dashboard footer. The version
  source is unchanged.
- **Port.** Serve on `6999`. Never bind `6942`: the production service owns it.
- **PostgreSQL.** A throwaway cluster inside the worktree, listening only on a
  Unix socket, so it cannot collide with any other instance:

  ```bash
  W="$(pwd)"   # the worktree root
  mkdir -p "$W/.local/pg/run"
  initdb -D "$W/.local/pg/data" -U smartproxy_test --auth=trust
  pg_ctl -D "$W/.local/pg/data" -l "$W/.local/pg/postgres.log" \
    -o "-k $W/.local/pg/run -p 55432 -c listen_addresses=''" start
  createdb -h "$W/.local/pg/run" -p 55432 -U smartproxy_test smartproxy_test
  psql -h "$W/.local/pg/run" -p 55432 -U smartproxy_test -d smartproxy_test \
    -f config/database_setup.sql
  ```

  Stop it with `pg_ctl -D "$W/.local/pg/data" stop`. `database_setup.sql` is
  idempotent; to reset the data, drop and recreate the database explicitly.
  Integration tests read the connection from
  `SMARTPROXY_TEST_DSN`, e.g.
  `host=$W/.local/pg/run port=55432 user=smartproxy_test dbname=smartproxy_test`.
- **Config.** `.local/config.test.toml`, copied from `config/config.example.toml`
  with `[server] port = 6999`, the `[database]` table pointing at the socket
  above, `[logging] log_dir = ./.local/logs` and `[backup] stats_backup_path =
  ./.local/data/proxy_stats_backup.json`. Start with
  `./smartproxy serve --config .local/config.test.toml`.
- **Guard.** At startup the test version resolves the main checkout's
  `config/config.toml` and exits with an error when its own database target
  (host, port, database name) matches it. If the main checkout still has only
  `config/config.ini`, a worktree run is refused until that file is migrated.
- **Data.** Fixtures use synthetic TEST-NET addresses (`192.0.2.0/24`,
  `198.51.100.0/24`, `203.0.113.0/24`). Realistic data comes only from a
  sanitized export the owner places in `.local/data/` by hand.

## Workflow

Development happens on feature branches, never directly on `main`. Every change
that has shipped so far came in through a pull request.

- Branch names follow `<category>/<issue-number>-<summary>`, e.g.
  `fix/13-pool-quality-fixes`, `feat/15-dashboard-ui-overhaul`. Categories in
  use: `feat`, `fix`, `perf`, `chore`, `docs`.
- Work in a git worktree under `.worktrees/<branch-name>`, not by switching
  branches in the main checkout. Each worktree needs its own
  `dashboard/node_modules` (`bun install`), its own dashboard build
  (`bun run build`) and its own `./smartproxy`
  (`go build -o smartproxy ./cmd/smartproxy`) — see the Development Environment
  section above.
- Open a pull request against `main` with `Closes #<issue>` in the body, and
  record the verification you actually ran.
- Merging, tagging, and releasing are manual gates. Do not merge your own PR,
  create tags, or delete branches without being asked.

## Project Structure

- Local state and build outputs live under `.local/`
- Shared specs live under `docs/specs/`
- Agent notes, plans, archives, and project status live under `.agents/` (local-only, git-ignored)
