# Proxy Quality: Online Reliability and Candidate Pool Selection

This spec defines the scoring contract from issue #23 and the routing contract
that replaced its selection boundaries in issue #27, as revised by the Go
rewrite in issue #36. It describes behaviour, not code: function and package
names are deliberately absent so the text survives refactoring. The service
runtime around it - HTTP surface, scheduler, shutdown, CLI, logging, and the
compatibility matrix against v3.3.8 - is
[service-runtime.md](service-runtime.md).

**The governing rule.** Learning decides *which* proxy is served, never
*whether* one is served. No threshold sits anywhere on the routing path, and no
routing parameter can empty the servable set at any value in its accepted
range. A parameter whose wrong value degrades performance is a tunable; a
parameter whose wrong value empties the servable set is a design defect.

## 1. Validation and feedback remain separate

Validation owns only the `is_active` liveness signal. Real client feedback owns
reliability and traffic allocation. Validator latency, anonymity, and pass/fail
observations must never enter the reliability score.

`is_active` is a *signal*, not an admission test. It breaks ties in the
candidate pool's ranking and orders its exploration rotation (section 4); a
proxy that has never been validated, or failed its last check, is still
servable.

Every completed check is recorded as measured, pass or fail, whatever the rest
of its batch did. Its timestamp and attempt count are what move a proxy to the
back of its validation queue; a batch whose results were withheld because
nothing in it passed left the same oldest rows at the head of the queue for
every following cycle, and left dead proxies marked alive.

### Re-validation schedule

What a check *records* and when a proxy is *checked again* are separate
decisions. The record is always the measurement. The schedule is a policy:

- A proxy that passes clears its failure streak and returns to the ordinary
  revalidation cadence of the live set (`validation_window_minutes`).
- A proxy that fails increments `consecutive_failures` and is not checked again
  before `next_validate_after`, which grows exponentially with the streak from
  a 30-minute base up to `failed_backoff_max_hours` (default 24; 0 disables the
  backoff). A dead proxy keeps coming round, ever more rarely, so one that
  recovers is rediscovered; a daily cleanup removes only inactive rows that
  have been neither seen in a fetched list nor validated for 30 days.
- **The schedule does not move while the validation targets are unhealthy.**
  When a batch's per-target health verdict (`validation_target_min_samples`)
  says the target quorum itself is failing, the batch's failures are still
  recorded as failures - `is_active = false`, timestamp, attempt - but neither
  `consecutive_failures` nor `next_validate_after` advances. A target outage is
  not evidence about any proxy, and without this rule every live proxy would
  be pushed hours down the queue by an outage that lasted minutes.
- **Reappearing in a fetched list raises priority, never resets evidence.** A
  fetch that finds an existing row stamps its `last_seen_at`, at most once an
  hour per row so a three-minute fetch cycle does not rewrite the table. Among
  failed proxies whose backoff has expired, the most recently seen are checked
  first. Being republished by a free list does not prove a proxy works, so it
  clears neither the failure streak nor the backoff.

The unhealthy-target rule keeps the cost of honest recording bounded: proxies
checked during a target outage lose their `is_active` signal until their next
check, and `/get-premium-proxy`, which requires it, may have fewer to offer
meanwhile. Supply is not affected: serving never depends on `is_active`, and
proxies with good feedback records stay in the candidate set however they were
last validated (4.1). The per-target health verdict is also reported in the
log and `/ready`. A task that ends without a verdict - cancelled, or broken in
a way the per-proxy handlers did not anticipate - is not recorded at all.

A batch commits its results in chunks as they complete rather than once at the
end, so routing sees new verdicts without waiting for the slowest proxy. Each
chunk is idempotent: re-applying a chunk whose commit outcome was uncertain
must not advance a counter or a backoff a second time.

### Targets

The default validation target is HTTPS, so a check exercises the `CONNECT`
tunnel that real HTTPS scraping depends on; many free HTTP proxies forward
plain HTTP and refuse `CONNECT`. Through a tunnel a proxy cannot inject
forwarding headers, so anonymity is no longer measured: `anonymity_level` is
left empty. Whether HTTPS suits the free-proxy population is checked by hand
after cutover; switching back to an HTTP target is a configuration change, and
each batch logs its pass rate and failure kinds per target so the comparison
can be read from the log.

A batch reads its validation config once, when it starts: targets, success
threshold, timeout and concurrency. A reload that lands mid-batch applies from
the next one; the requests and the summary of their results always agree on
the target list.

Feedback latency remains observable as `avg_latency_ms`. It is recorded and
nothing else: it does not enter the score, and it does not order the pool
either. It was a secondary ordering key for tied scores until measurement
showed the tie it served does not occur - across 8000 stored stats only two
groups shared a score, and neither held distinct latencies - so a 1ms success
and a 30s success are now worth exactly the same to selection.

## 1a. Feedback protocol

`status` is the clients' own task status, not an HTTP code. An audit of every
client (2026-10-03: the fiverr universal scraper, TheGamesDB, and an old
tripadvisor copy) found that none forwards the target's HTTP status. Each
reports the status its scraper already stores on the task:

| `status` | Client meaning | Scored |
|---|---|---|
| `100` | page fetched and parsed | success |
| `7` | page fetched, expected data missing | success |
| `4` | request failed (connection, timeout, proxy/TLS error, non-2xx) | failure |
| any other integer | outside the protocol | not scored |

`7` is a success because the question feedback answers is whether the *proxy*
delivered, and it did. Whether the page held what the task wanted is the
task's concern. A block page that arrives with HTTP 200 also lands in `7`,
which is the client's call to make.

Earlier versions read `status` three ways at once: `0`/`4` as failures,
`1`/`2`/`3` as legacy successes, and any HTTP `1xx`-`5xx` by range. `100` was
scored correctly only because it fell in the HTTP `1xx` range. `7` matched no
rule and was refused with `400`, so those reports were silently lost. `0`
meant "timeout" to the service but "page fetched, nothing parsed" to
tripadvisor, so working proxies were scored as failing.

An unknown status is accepted, not refused. A `400` fails the client's report
and teaches nothing, while guessing a meaning scores the proxy on a value
nobody defined. So the report is accepted and closes its handout, but moves
neither the score nor the per-minute counts. The response says
`"scored": false`, the first occurrence per source and status is logged, and
each one is counted in `smartproxy_feedback_accepted_total{outcome="unscored"}`.
A client that adopts a new status shows up there rather than in the scores.
tripadvisor's `0`/`10`/`11` sit here until that scraper maps them to
`100`/`7`/`4` itself.

## 2. Two-speed online reliability

Each proxy has independent per-source `quality_slow` and `quality_fast`
estimators. Both start at a fixed configured prior `p0` (default `0.05`) and
update for every scored client result (1a):

```text
slow = (1 - slow_alpha) * slow + slow_alpha * outcome
fast = (1 - fast_alpha) * fast + fast_alpha * outcome
score = 100 * min(slow, fast)
```

`outcome` is 1 for success and 0 for failure. Defaults are
`slow_alpha = 0.12` and `fast_alpha = 0.30`. The slow estimator limits one-hit
promotion; the fast estimator makes deterioration visible immediately. Scores
remain bounded to 0-100 for API and dashboard compatibility.

The prior is fixed, never derived from the current population. With defaults:

| Evidence | Score |
| --- | ---: |
| untried | 5.00 |
| one failure | 3.50 |
| two failures | 2.45 |
| one success | 16.40 |

Changing any equal-age result from failure to success must increase the score.
Every immediate failure must lower it and every immediate success must raise it.

## 3. Time-based forgiveness

Before applying a new event and during pool sync, both estimators decay toward
`p0` using `reliability_decay_half_life_hours`. Aging cannot reverse the sign
of evidence: old good and bad state both converge on the initial score.

`recent_results` is retained as bounded raw replay data
(`reliability_recent_results_limit`, default 100). It is not a separate
sliding-window scorer. It is normalized once on the way in - at the feedback
API boundary and when a backup is restored - and appended in timestamp order.
Storage grows with the results actually received; a proxy with no feedback
holds none. A record with lifetime counters but neither estimators nor
`recent_results` starts at `p0`: counters carry no order, so they cannot say
which outcomes are recent. The counters are kept, and the proxy earns its score
on fresh evidence while remaining servable throughout.

## 4. Candidate pool selection

Ranking is the only mechanism. Each source keeps a fixed-size candidate pool,
rebuilt on a timer; a handout is a score-weighted pick from that pool (4.3).

```text
every pool_refresh_seconds, over every proxy the router can see (4.1):

  ranked slots       candidate_pool_size - exploration_slots, by current score
  exploration slots  exploration_slots, rotated over everyone else (4.2)
```

The ranking is the current score and nothing else feedback wrote. A success
long ago buys no slot once later failures have taken the score down, and a
proxy that keeps failing yields its slot on the next rebuild. Validation only
breaks ties: in practice that orders proxies no feedback has reached yet,
where it is the best evidence available, so the live set goes before the
reserve. Among equal scores in the same place, whoever was tried longest ago
goes first, and the URL settles the rest so two rebuilds over the same state
agree - `active_proxies` is a set and iterates in no reproducible order.

Score decides who makes the cut. It never decides whether a proxy may serve.
The pool therefore always holds `min(candidate_pool_size, everything
available)`, which makes an empty answer structurally impossible while the
database holds any proxy at all. The invariant is a property of the data
structure, not a fallback branch someone has to remember to write - and it is
asserted by test, not by review note.

### Per-source pool shape

`candidate_pool_size`, `exploration_slots` and `softmax_temperature` are the
three routing tunables that shape a pool, and each source may set its own in an
optional `[source_pool.<source>]` section; a key the section leaves out, and
every key of a source with no section, takes the `[source_pool]` value. A
source's pool, its exploration share of handouts and its softmax draw all read
that source's effective values. They are routing tunables, not policy: a
target that throttles each IP on the client side gets a wider pool here, while
the wait itself stays in the client - the server never learns a per-IP reuse
interval, so the rule lives in one place.

`supports_socks` is the one per-source capability flag. It defaults to `true`;
`false` removes every `socks4` and `socks5` proxy from that source's candidate
pool, from both its ranked and exploration slots, and from its premium entries.
The global active set and every other source keep those proxies: the flag
describes what one target's clients can use, not the quality of the proxy
population. The effective value follows the same inheritance rule as the shape
keys, and `/reload-sources` applies a change without a restart.

Apart from the three shape keys and `supports_socks`, no key is per-source. The
ranked tier lists and the scoring parameters describe the proxy population, not
one target's appetite for it. The premium pool is global and draws one source
per proxy; an entry is not eligible when the source it would be served under
disallows socks and the proxy is a socks proxy.

A cold pool is the same code path as a warm one. With nothing validated and
nothing scored, the reserve fills every slot from whatever the fetchers have
found; validation and feedback then reorder the pool over the following hours,
and the served-quality curve rises while the served volume never drops.

The score's own shape decides how long a mediocre proxy keeps its slot. With
the default prior and `score = 100 * min(slow, fast)`, a proxy that succeeds
one time in ten drops below an untried one after five or six consecutive
failures and goes back to the rotation; at low success rates that concentrates
traffic less than a rule that kept every proxy with any success on record at
the top - which is exactly what let proxies that had succeeded once and then
died hold the pool.

### 4.1 What the router can see

The live-set query answers `is_active = true` only, so the routing layer
cannot see a never-validated proxy through it - which on a cold start is the
entire population. The reserve supplies the rest, in two bounded parts held in
memory, so the pool refresh stays in memory and never waits on the database:

1. **The first page of the table in fallback order**: never-validated rows first - an unmeasured proxy is a better guess than one
   that has already failed a check - then by the stalest last check,
   as many rows as the largest effective `candidate_pool_size` across
   sources, so the widest pool can fill. `idx_proxies_reserve_pool` matches that
   ordering so the `LIMIT` stops at the first page rather than sorting every
   dead row in the table.
2. **The rows with the best feedback records**: for each source, as many of
   the best-scored records carrying feedback as that source's own
   `candidate_pool_size`, among those that neither
   the live set nor that page covers, checked against the table in one
   bounded lookup. A failed check stamps a row
   newest, which pushes it off the first page; without this part a proxy real
   traffic keeps succeeding on lost its ranking - and all of its traffic - the
   moment it missed one check. No record below that many better ones can win a
   slot anyway, and the existence check keeps history whose row is gone (a
   rebuilt database, then a restored backup) from being served.

Placement on the sync rather than the refresh timer is deliberate. Running the
queries on the timer would put a network round trip inside the routing control
plane, and a brief database outage would then empty the fallback that carries
a cold start. A failed query keeps the previous list rather than emptying it.

Publication is event-driven, and must never be conditional on a validation
cycle *succeeding* - rows are servable the moment they are committed, whatever
the validator later makes of them. Two paths publish it:

| Path | Why |
| --- | --- |
| pool sync | the ordinary case, alongside the active query; every completed validation cycle ends in one |
| a fetch that committed rows | "serves from the first fetch onward" means the fetch, not the validation cycle that may follow minutes later |

The fetch path republishes the reserve and rebuilds the pools but never reads
or rewrites the live set. Each source's rows are committed and published as
soon as its own fetch returns; a source that spends its whole retry budget
holds back only itself.

Reserve proxies keep their records under the stats cap exactly as live ones do:
truncating a source's stats to `stats_pool_max_multiplier` exempts the whole
servable set, live and reserve. The
pool re-seeds a blank stat for any member that lacks one, so evicting a reserve
proxy that is still being served would launder its failure history.

### 4.2 Exploration slots

`exploration_slots` of the N slots rotate over the proxies the ranking left
out. It exists because a pool filled purely by score would never try anything
below the cut again: a newcomer would wait behind every proxy scored above the
prior, and a proxy that failed and has since recovered would never get the
trial that shows it.

The rotation takes the live set first, then whoever was tried longest ago -
the later of the last handout and the last feedback, never counting as
longest. Each trial moves a proxy to the back of the line, so newcomers go
first and everything else comes round again; nothing is locked out for good,
and no failure record is cleared to make that happen. A proxy that earns a
good score in its turn keeps its place through the ranking.

It is a rotation, not a gate:

- `0` disables it and the pool still fills by score;
- a value at or above `candidate_pool_size` still fills the pool, it merely
  spends every slot on the rotation - degraded quality, never degraded
  availability.

**A small pool keeps its rotation.** When fewer proxies are visible than
`candidate_pool_size`, the exploration share is kept proportional instead of
collapsing to zero, which is what v3.3.8 did: it cut the ranked list at
`candidate_pool_size - exploration_slots`, so with 11 visible proxies, a pool
of 300 and 30 exploration slots all 11 were ranked and none rotated, and a
newcomer at the prior almost never won a softmax draw. With `visible` proxies,
`cap = min(visible, candidate_pool_size)`:

| Case | Exploration slots |
| --- | --- |
| `exploration_slots = 0`, or `cap = 0` | 0 |
| `exploration_slots >= candidate_pool_size` | `cap` (every slot rotates) |
| `visible <= candidate_pool_size` | `round(cap * exploration_slots / candidate_pool_size)`, at least 1 when `cap >= 2`, at most `cap - 1` |
| otherwise | `exploration_slots` |

The ranked slots are `cap` minus the exploration slots. A full pool is
unchanged from v3.3.8 (1000 visible, pool 300, exploration 30: 270 ranked, 30
rotating); 11 visible gives 10 ranked and 1 rotating; a single proxy is ranked
and served. The exploration share of handouts is the exploration slots over
`cap`, so a small pool rotates in the same proportion as a full one.

### 4.3 What is not on the routing path

Attempt history and per-proxy concurrency may be tie-breaks or weights when
filling the pool. Neither may remove a proxy from it.

- **Leases** (one per handout, bounded by `proxy_inflight_timeout_seconds`)
  are bookkeeping. Their only consumer is feedback processing, which uses them
  to tell a first report from a duplicate or a late one. Selection never looks
  at one, so a burst against a one-proxy pool keeps being served by that proxy.
  A lease is runtime state and is not persisted: it cannot outlive the process
  that granted it, so restoring one would only manufacture a phantom.
  Expired leases are reclaimed where the queue grows - granting a lease drops
  the expired prefix first - and again in the sync's pass over every stat,
  which is what reaches proxies that stopped being handed out entirely.
  Feedback alone is not enough: a client that takes proxies and never reports
  is precisely the case that sends none.
  **Aging a stat is not restoring it.** The sync's pass ages every estimator
  toward the prior; it never runs backup-restore normalization on a live stat
  and never clears an unexpired lease. v3.3.8 sent every never-scored stat
  through the restore path on each sync, which emptied the leases of every
  newcomer handed out since the last sync and booked its first report as
  unmatched.
- **Every handout carries a `handout_id`**, and a report may echo it. An echoed
  id closes exactly that lease, wherever it sits in the queue, and is
  remembered so a repeated report is answered as a duplicate and scored once.
  The memory is bounded in time and size, so deduplication is best effort: an
  id evicted before its time is counted, and a report whose id is unknown is
  scored as unmatched. A report whose `source` or `proxy` disagrees with the
  handout its id names is refused and scores nothing. A report without an id
  closes the oldest unexpired lease of that proxy in that source, as before.
  The wire contract is [service-runtime.md](service-runtime.md).
- **Unmatched is counted wherever there is no lease to close**: no unexpired
  lease for that proxy in that source, an unknown proxy, a source the proxy is
  not tracked in, or an unknown id - for scored and unscored statuses alike.
  v3.3.8 skipped the count whenever the reported proxy had no stat in the
  reported source, so a wrong source - the most likely client mistake - never
  appeared in `smartproxy_feedback_unmatched_total`.
- **Weighting inside the pool decides how often, not whether.** The ranked
  slots are drawn by `selection_strategy` (softmax by default); the
  exploration slots get `exploration_slots / candidate_pool_size` of handouts,
  uniformly, because an untried proxy at the prior would almost never win a
  score-weighted draw. A real cold start (2026-10-03) showed why weighting
  matters: with the pool drawn uniformly the client's success rate reached
  ~35% after 18 minutes, against 60-70% at the same stage before #27, while
  the 40 proxies scoring 50 or more had 93% success on their own record. The
  same client on the same restored scores, after the switch to the weighted
  draw, ran at 80-87%, and counting only fully parsed pages (`100`, not `7`)
  it still ran at 78-85%. The top 50 proxies carried 84% of the traffic at 94%
  success. That concentration is the point, and also the risk to watch: if a
  target site rate-limits per IP, the fast estimator has to move traffic off
  those proxies within a few failures.
- **The ranked tier lists** (`max_pool_size`, `top_tier_size`) are reporting,
  and the input to `selection_strategy = tiered`. They are not an eligibility
  gate and are not what fills the pool.

### 4.4 Removed in issue #27

Four absolute thresholds sat in front of this ranking system, and each could
independently empty the servable set. A deliberate cold start on 2026-09-05
produced 1,178 refusals while 300+ proxies were validated alive; the score gate
was the load-bearing one and was self-defeating, since the threshold was by
definition the score of an unmeasured proxy.

| Removed gate | Rule it enforced |
| --- | --- |
| Validation | only `is_active` proxies were candidates |
| Score | `>= qualification_min_results` results **and** `score > prior` |
| Attempts | 3 probation handouts, then a locked retry delay, then exile |
| Concurrency | unqualified proxies hardcoded to 1 in-flight request |

With them went 18 functions and 13 routing tunables:
`exploration_min_ratio`, `exploration_max_ratio`,
`exploration_target_qualified`, `exploration_target_qualified_ratio`,
`exploration_discovery_share`, `qualification_min_results`,
`probation_attempts`, `retry_attempts`, `retry_delay_seconds`,
`probation_forgiveness_hours`, `exploit_draw_attempts`, `proxy_max_inflight`
and `proxy_cooldown_ms`. `serving_plan_max_age_seconds` became
`pool_refresh_seconds`, and `avg_latency_alpha` became a module constant since
nothing reads `avg_latency_ms` to decide anything.

`proxy_cooldown_ms` went with them although it is not one of the four gates: a
cooldown filters pool members, so at a large enough value it holds every member
out at once, which the governing rule does not permit to survive.

### 4.5 Replaced: tiers by lifetime success

The first version of this pool filled three tiers in order - any successful
feedback on record, then validated, then the rest - and reserved its
exploration slots for proxies no feedback had ever reached. Both rules were
identities rather than evidence, and neither expired:

- a proxy that had succeeded once kept its place ahead of every proxy without
  a success, whatever came after: 200 proxies that succeeded once and then
  failed a hundred times each held 180 of 200 slots at a score of 0.0;
- one failure took a proxy out of exploration for good, so once every newcomer
  had been tried once, those same 200 held all 200 slots;
- a proven proxy that failed one validation check fell off the reserve page
  and lost all of its traffic.

Ranking by current score, rotating exploration, and retaining the best
feedback records (4.1) replace them. In a replay where the 20 proxies that
carried a pool died and 20 others started succeeding, the tiered pool never
recovered - it could not re-admit a proxy it had measured once - while the
ranked pool's served success rate climbed to the uniform-draw ceiling.

## 5. Source-wide outage guard

The outage guard observes source results separately from scoring. Every
threshold is a multiple of the source's own success baseline - an EMA over
completed windows that outage windows never feed - because absolute ratios do
not survive contact with a pool whose normal success rate is 10%: an absolute
"healthy window is 50% successful" gate never opens there, and an absolute
"90% failure" trigger sits below that pool's normal state.

The window sizes itself to the baseline. A verdict needs enough observations
that an all-failure run of that length is less likely than
`outage_false_positive_budget` under the baseline: about 66 observations at a
10% baseline, three at 90%, bounded by `outage_window_size` and
`outage_window_max_size`.

A uniformly poor cold start cannot arm the guard: the first completed window
defines its own reference, and a reference of zero fails every gate.
Activation requires:

1. a completed window reaching `outage_healthy_baseline_ratio` of the baseline;
2. a following completed window at or below `outage_failure_baseline_ratio` of
   it; and
3. the configured minimum number of distinct proxies in that failure window.

**Rollback covers everything the window changed.** While a source's guard is
armed but not active, every stat that source's feedback mutates is journalled
before its first mutation in the window - in the reporting source and in every
other source a `dead` report fans out to. When the window turns out to be a
broad failure, every journalled stat in every source is restored, and every
proxy demoted from the premium list during the window is restored with it.
v3.3.8 journalled only the reporting source: in a reproduction with ten
proxies shared by two sources, the guard activated and rolled the reporting
source back, while nine failures fanned out to the other source stayed, and
premium demotions stayed until the next sync.

While a source's guard is active, aggregate per-minute feedback continues,
in-flight leases are released, and that source's feedback mutates no
reputation anywhere: not its own stats, and no `dead` fan-out into other
sources. In the other direction, a `dead` report from any source never mutates
a target source whose own guard is active - that source has been judged unable
to tell a dead proxy from its own outage, so its stats stay frozen until it
recovers. Other sources keep learning normally; the pause is not global. A
paused source keeps serving from its pool throughout; the guard protects
reputation, never availability.

All reputation state - every source's stats, guards, journals and the premium
list - is mutated under one lock, so a rollback and a fan-out from another
source cannot interleave, and a backup sees either all of a feedback event's
effects or none of them.
A completed recovery window reaching
`outage_recovery_baseline_ratio` of the baseline, with enough distinct
proxies, resumes learning. Transitions are logged, and
Prometheus metrics expose active state and paused-update totals per source.

## 5a. Pool refresh

Routing is split into a control plane and a data plane.

The pool rebuild decides everything: which proxies are in the pool and in what
order. It runs inside the pool sync - reusing the pass that already
refreshes every score - and on `pool_refresh_seconds` between syncs. It also
seeds a stat for every pool member, because anything that can be handed out
needs somewhere to record feedback, or a proxy served from the reserve could
never earn its score.

A handout holds no pool logic: one lookup and one draw - uniform over the
exploration slots, or a bisection over the ranked slots' cumulative weights,
which the rebuild computes. Nothing in it scales beyond a logarithm of the pool
size, and nothing in it can refuse. Its only empty answer is an empty pool,
which means an empty database.

The rebuild publishes its result, together with the configuration and the
premium list it was built from, as one immutable snapshot swapped in
atomically. A handout reads one snapshot, so it can never pair a new pool with
an old configuration or the reverse; only recording the lease takes the
reputation lock.

The pool is therefore allowed to be stale, and that staleness is bounded by
`pool_refresh_seconds`. Nothing is repaired on the request path - a rebuild
there would put pool-sized work behind a lock on every handout, and a request
arriving while the pool is stale still has a pool. Staleness costs
ranking accuracy, which feedback corrects on the next rebuild; it never costs
availability, which is the trade the previous design got backwards.

The one case built on demand is a source whose pool does not exist yet, which
covers embedders that construct a manager without running the sync lifecycle.

## 6. Persistence

JSON snapshots contain root-level `scoring_version = 2`. Matching-version
derived estimator state is validated and restored. Keys an older build wrote
that the current one does not know - `trial_handout_count`, `retry_after_ts`
and `inflight` among them - are ignored on load, never rejected. A missing or mismatched
version never trusts stored derived scores: valid `recent_results` are replayed
in timestamp order.

A snapshot is point-in-time across all sources: the reputation state is copied
in one critical section under the reputation lock - flat fields and value
copies of the bounded result windows, no I/O - and encoded, written, synced
and renamed into place after the lock is released. Tentative mutations of an
unfinished outage-guard window are written as their journalled values, so an
unconfirmed window is never persisted as committed state. Leases are omitted.
The file is compact JSON, written every `stats_backup_interval_seconds`
(default 300) and on shutdown; a backup is cheap enough that a crash costs at
most a few minutes of learning. The format stays readable by v3.3.8 and v3.3.8
backups stay readable here: a backup written by either restores in the other
with the same estimator state.

The database schema is `database_setup.sql` and nothing else. It is
idempotent: running it on an empty database creates every table, and running
it on an existing database applies the current release's added columns and
indexes in place, preserving rows. There is no migration framework, no
migration table and no migration history; the binary never changes the schema
at startup, but it refuses to start when the required columns and tables are
not already there.

A change that cannot be applied in place is destructive. The CHANGELOG marks
such a release, and upgrading it means dropping the database or its tables and
running `database_setup.sql` again: stored proxies and minute statistics start
over, and reputation survives in the JSON snapshot.

Proxy reputation is not mirrored into PostgreSQL. If a JSON snapshot is absent
or intentionally skipped, each proxy starts from the fixed prior and relearns
through normal feedback. This accepts a bounded warm-up period in exchange for
removing reputation migrations, hydration, and a second write path.

Startup restores a snapshot only if it was generated at most
`stats_restore_max_age_hours` (default 12) ago, judged by the `timestamp` the
snapshot records - never by the file's mtime, so copying an old file does not
make it new. Timestamps are written with their UTC offset; one without an
offset is read as local time, which is how earlier backups wrote it. A missing
or unreadable timestamp, or an older snapshot, skips the restore and every
proxy starts at the prior. The limit applies to the snapshot as a whole: a
fresh snapshot restores every record in it however old the feedback behind
it, and nothing ages running scores or feedback out while the service runs.

The optional cold-start mode is non-destructive:

- normal: restore and update the normal JSON state;
- `--no-restore`: skip JSON restore and write JSON only to a `.no-restore`
  sibling path.

`--no-restore` does not delete, rename, or overwrite normal state.

## 7. Configuration ownership

All thresholds above live in `[source_pool]` and are documented in
`config/config.example.toml`, whose values are the code's defaults one for one.
Missing deployment keys are reported by the config drift check at startup and
by `doctor`. `config.toml` remains optional and git-ignored. TOML is the only
runtime format; `smartproxy config migrate` converts a legacy INI file once.

`[sources] predefined_sources` is the only place a source is declared. A
`[source_pool.<source>]` section overrides that source's pool shape (4), its
`supports_socks` capability, and declares nothing: a section naming a source
the list does not hold is a configuration error, not a new source, because a
misspelt name would otherwise create an unused source with the wide pool while
the intended one silently kept the default. An unknown key in such a section,
or a value outside the bounds `[source_pool]` enforces for the same key, is the
same error. Each fails config load: startup raises, and `/reload-sources` raises
and keeps the running configuration. Override sections are per deployment and
are not diffed by the drift check.

`/reload-sources` applies overrides without a restart. Once the reload
commits, the reserve is re-read and every pool is rebuilt from it, so a raised
`candidate_pool_size` fills at once rather than at the next sync, and the
reload result reports the effective per-source overrides.
A reload reads and validates the file and queries the database before taking
any lock, then publishes configuration, sources, reserve and pools in one swap;
there is no window in which a pool is empty. A source added by a reload starts
with fresh per-source scores - every servable proxy enters its pool at the
prior - rather than inheriting another source's evidence. A fetch job whose URL,
interval and default protocol did not change keeps its schedule and failure
count, so a reload re-fetches only new or changed sources - v3.3.8 re-fetched
every source with no backoff record on every reload.
`smartproxy reload` is the management
CLI trigger for this endpoint; it exits non-zero when the reload fails or the
service does not answer.

## 8. Operational observation

Local deterministic replay proves ordering and learning direction, not the
production ceiling. A rollout should run `--no-restore` or a shadow replay,
bucket requests by score before outcome, and compare the rolling success rate
with the observed stable wall. The target is 90-95% of that wall within roughly
one hour. Publish only aggregate bucket counts/rates; keep proxy addresses,
hostnames, internal domains, paths, and raw request logs private.
