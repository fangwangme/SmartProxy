## Development Environment

- Python: **3.14**, managed by **uv**. `uv sync --locked` then run tools through `.venv/bin/...`
- Node.js: `cd dashboard && bun install`, then `bun run build` — the server
  serves the dashboard from `.local/dist` (git-ignored, per checkout), and `/`
  answers 404 until that build exists.

### Creating the Python `.venv`

`.venv/` is git-ignored and **per checkout** — a worktree does not inherit the
main checkout's environment, and a venv copied or moved between paths breaks
(its `bin/python` symlink and the script shebangs hardcode the original absolute
path). Create one in each checkout you work in:

```bash
uv sync --locked
```

That reads `pyproject.toml` + `uv.lock` and creates `.venv` on the interpreter
pinned in `.python-version`, installing uv's own 3.14 build if the machine has
none. `--locked` makes the command fail if `uv.lock` would need to change.

**Without uv**, the pip path still works:

```bash
python3.14 -m venv .venv
.venv/bin/pip install -r requirements.txt
```

`requirements.txt` is **generated** — it is the fully-pinned pip-compatible
export of the lockfile, kept only so a machine without uv can install. Never
hand-edit it. Dependencies are declared in `pyproject.toml`; after changing them
run:

```bash
uv lock
uv export --frozen --no-hashes --no-emit-project -o requirements.txt
```

Run tools through `.venv/bin/...` (e.g. `.venv/bin/python -m pytest tests/ -q`)
rather than relying on an activated shell, or on a bare `python3` — that resolves
to the system interpreter, not the project's, and it is the wrong one.

If an existing `.venv` misbehaves, check whether it is stale before debugging
anything else — `ls -l .venv/bin/python` pointing at a non-existent interpreter,
or `head -1 .venv/bin/pytest` showing a path from a different checkout, both mean
the venv should be deleted and recreated with the commands above.

## Testing

```bash
.venv/bin/python -m pytest tests/ -q
```

Tests construct `ProxyManager` from a **real `.ini` file** written to a temp
directory (see `write_config_file` in `tests/test_smart_proxy.py`). Do not patch
`configparser.ConfigParser.read` to inject config: `read()`'s return value is
never used by configparser, so the patch leaves `manager.config` empty and every
setting silently falls back to its hardcoded default — the test then passes
without ever exercising the configured value.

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

  Stop it with `pg_ctl -D "$W/.local/pg/data" stop`. Re-running
  `database_setup.sql` resets it. Integration tests read the connection from
  `SMARTPROXY_TEST_DSN`, e.g.
  `host=$W/.local/pg/run port=55432 user=smartproxy_test dbname=smartproxy_test`.
- **Config.** `.local/config.test.ini`, copied from `config/config.example.ini`
  with `[server] port = 6999`, the `[database]` section pointing at the socket
  above, `[logging] log_dir = ./.local/logs` and `[backup] stats_backup_path =
  ./.local/data/proxy_stats_backup.json`. Start with
  `.local/bin/smartproxy serve --config .local/config.test.ini`.
- **Guard.** At startup the test version resolves the main checkout's
  `config/config.ini` and exits with an error when its own database target
  (host, port, database name) matches it. It never falls back to that file.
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
  branches in the main checkout. Each worktree needs its own `.venv`
  (`uv sync --locked`), its own `dashboard/node_modules` (`bun install`) and
  its own dashboard build (`bun run build`) — see the Development Environment section above.
- Open a pull request against `main` with `Closes #<issue>` in the body, and
  record the verification you actually ran.
- Merging, tagging, and releasing are manual gates. Do not merge your own PR,
  create tags, or delete branches without being asked.

## Project Structure

- Local state and build outputs live under `.local/`
- Shared specs live under `docs/specs/`
- Agent notes, plans, archives, and project status live under `.agents/` (local-only, git-ignored)
