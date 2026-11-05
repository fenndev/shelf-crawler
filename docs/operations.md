# Operating Shelf with Docker Compose

This runbook describes [Shelf's Compose file](https://github.com/fenndev/shelf/blob/main/deploy/docker-compose.yml).
Run every `docker compose` command below **from the directory containing your deployed `docker-compose.yml` and `.env`**,
for example `~/docker/shelf`. The file expects sibling clones at `~/shelf` and `~/shelf-crawler`; adjust its build paths if
using another layout. Keep `ORIGIN` equal to the site's public URL. The external `caddy_proxy` network and Caddy's route
to `shelf:4173` must already exist; the repositories do not configure your Caddy server.

## What runs where

`shelf` runs the Node website. `shelf-crawler` runs the Go `run` daemon: API plus scheduler. Neither service publishes a
host port. The website reaches `http://shelf-crawler:8080` on their private Compose network; Caddy reaches only the website.
Both mount the host's `./data`, at `/app/data` in Shelf and `/data` in the crawler. They run as the UID/GID in `.env`
(default 1000:1000); that user must own the writable directory. Use a local filesystem with SQLite locking support and
one crawler writer.

| Host path | Role | Recovery value |
|---|---|---|
| `data/archive.db` | Raw metadata/listings, availability history, enrichment answers (including misses), library registry and stable work IDs/slugs | **Back up first.** Losing it costs requests and can lose public identity/history. |
| `data/books.db` | Working index modified by crawls | Rebuildable offline from a complete archive; retain for quicker recovery. |
| `data/index/books.db` | Symlink to the current `books-<time>.db` published generation | Website reads this; preserve the symlink and target together, or export again. |
| `data/index/books-*.db` | Published generations | Rebuildable; a full export needs room for old and new files simultaneously. |
| `data/covers/` | Resized cover cache | Disposable; future misses can cost upstream requests. |
| `data/similar_model.gob`, `data/directory.json` | Similarity model and directory cache | Keep with a full backup for faster recovery. |
| `data/crawl.lock` | Kernel advisory lock file | Its existence does not mean a process holds the lock. |

SQLite `-wal`/`-shm` sidecars can contain current transactions. Never copy only a live `.db` with ordinary `cp` and assume
it is a backup. The crawler's `EBOOKS_DB` names the **working** DB; Shelf's `EBOOKS_DB` names the **published** DB.
Defaults come from `SHELF_DATA`, `SHELF_ARCHIVE` and `SHELF_INDEX`; Compose's mounts already align them.

Keep `.env` private and backed up separately. It contains `CRAWLER_TOKEN` (shared API credential) and `ADMIN_TOKEN`
(the browser admin unlock credential). Generate independent values with `openssl rand -hex 32` as `.env.example` says.

## Daily life

```sh
docker compose up -d --build
docker compose ps
docker compose logs --tail=100 shelf-crawler
docker compose logs -f shelf-crawler
```

At **every daemon startup**, it imports the shipped registry, seeds missing `SEED_KEYS`, and immediately runs today's
schedule. Subsequent runs start at `RUN_AT` (default `03:30`) in the container's `TZ` (Compose: `America/Los_Angeles`).
Restarting is therefore not a way to postpone work until night. Scheduling is sequential with admin jobs under the same lock.

The daily order is: new titles at indexed libraries (until 40% of the daily budget); new libraries in configured coverage
(60%); oldest availability snapshots (80%); rolling full crawls for withdrawals (90%, `REFRESH_DAYS`, default 30 days);
then enrichment, consortium checks (`MEMBER_CHECK_DAYS`, default 7), and publication. Shares are checked between jobs;
background requests have a hard 90% budget boundary, preserving the remaining 10% for visitors' covers/live availability.

`DAILY_REQUESTS` defaults to 100000 and counts requests across upstream hosts, including retries. Its day resets at
**UTC midnight**, independently of `RUN_AT`/`TZ`. **0 removes the cap; it does not disable requests.** `CRAWL_RPS` (default
2) controls per-host pacing. “Budget spent” means more background requests are refused today; the archived page cache lets
an interrupted crawl resume without fetching its completed pages again. Existing published data remains usable. Some
budget-stop paths return before the final publish; consult logs rather than assuming every partial run published.

Use `/libraries` for coverage/progress. Read the private crawler status through Node in the website container (the
crawler image is distroless: it has no shell, curl or sqlite3):

```sh
docker compose exec shelf node --input-type=module -e 'const r = await fetch(process.env.SHELF_CRAWLER_URL + "/v1/status"); console.log(r.status, await r.text());'
```

A full publication builds a new file and atomically swaps the symlink; availability-only publication updates holdings in
place. The website reopens new generations and clears caches on index version changes. Live visitor lookups are cached
and written back in batches every `LIVE_FLUSH_MINUTES` (default 15; 0 disables that flush, not live lookups).

## Changing coverage

Edit the crawler's **environment entries in `docker-compose.yml`**, then apply with `docker compose up -d shelf-crawler`.
The bundled file hardcodes these entries, so merely adding them to `.env` does not override them.

- `SEED_KEYS=tacoma,everett,anytime`: always seed these missing keys at startup. `all` here means the built-in Washington list.
- `CRAWL_STATES=`: empty adds no registry coverage beyond seeds/admin additions; `WA,OR` adds those states; `all` is national.
- `CRAWL_KINDS=public,consortium`: eligible kinds; add `academic,school,special` deliberately.

Shrinking scope does not delete existing libraries. Remove a library explicitly, and remove its key from seeds/scope too
if it should stay removed. Registry-only consortium members can borrow the shared collection without independent crawls;
member keys with Advantage holdings may require their own crawl. National coverage has material request costs; see sizing.

On `/libraries`, unlock admin actions with `ADMIN_TOKEN` (remote access), then add, update, refresh or remove. The site
forwards authorized actions using `CRAWLER_TOKEN`. For direct API use, this example adds Tacoma (change the key first):

```sh
docker compose exec shelf node --input-type=module -e 'const r = await fetch(process.env.SHELF_CRAWLER_URL + "/v1/libraries", {method:"POST", headers:{"Authorization":"Bearer " + process.env.CRAWLER_TOKEN,"Content-Type":"application/json"}, body:JSON.stringify({key:"tacoma"})}); console.log(r.status, await r.text());'
```

Use the **slug** shown by `/libraries`/status for actions; do not assume a slug equals an upstream key. Change the path
in this example to `/refresh` for a full crawl:

```sh
docker compose exec shelf node --input-type=module -e 'const slug="tacoma"; const r = await fetch(process.env.SHELF_CRAWLER_URL + "/v1/libraries/" + encodeURIComponent(slug) + "/update", {method:"POST", headers:{"Authorization":"Bearer " + process.env.CRAWLER_TOKEN}}); console.log(r.status, await r.text());'
```

Removal uses `DELETE /v1/libraries/<slug>`; poll the job IDs returned by mutations via authenticated `GET /v1/jobs`:

```sh
docker compose exec shelf node --input-type=module -e 'const r = await fetch(process.env.SHELF_CRAWLER_URL + "/v1/jobs", {headers:{"Authorization":"Bearer " + process.env.CRAWLER_TOKEN}}); console.log(r.status, await r.text());'
```

Costs vary with cached data, retries and catalogue partitioning:

| Action | Upstream work |
|---|---|
| Add / refresh | Full catalogue: roughly one page per 100 ebooks plus metadata, partition discovery and possible consortium/member work. Large collections need many queries. |
| CLI `update --all` | Added-title queries; the historical Tacoma example was about two requests a week, not a fixed tariff. |
| API/browser update | Added-title queries **and** availability for known titles; API worker runs both. |
| CLI `availability --all` | Bulk availability in batches of 250 known title IDs per library, plus retries. |
| Remove | Local removal/publication; it does not erase the permanent archive. |
| Weekly consortium check | Count comparisons per checked member; own titles can trigger additional crawling. |

Do not run network commands casually to diagnose an index problem. `rebuild` and `export` below are offline.

## Updating both repositories

Back up first. From the deployment directory, with the documented clone layout:

```sh
git -C ../../shelf pull --ff-only origin main
git -C ../../shelf-crawler pull --ff-only origin ccr-d9deff21-9tgu9m
docker compose build shelf shelf-crawler
docker compose up -d
docker compose logs --tail=100 shelf shelf-crawler
```

Resolve local checkout changes before pulling; do not discard them. A new index schema **major** requires a coordinated
website/crawler upgrade and full export. Shelf refuses unsupported majors with 503 and retains a previously opened
supported generation when possible. There is no schema-selection flag. Stop the daemon before the offline full export:

```sh
docker compose stop shelf-crawler
docker compose run --rm --no-deps shelf-crawler export
docker compose up -d shelf-crawler shelf
```

Normal publication chooses a full build when source metadata, library count or schema major requires it; otherwise it
refreshes availability in place. Explicit `export` always builds a full generation. Leave space for the temporary/new
file and previous generation, as well as the archive and working DB. Check the logs and `/v1/status` after upgrading.

## Backups and restore

The simplest complete backup stops **both** services (the site can otherwise request live writes). These host commands
preserve symlinks, SQLite files and sidecars together; the timestamped destination must not already exist:

```sh
docker compose stop shelf shelf-crawler
mkdir -p backups
cp -a data "backups/data-$(date -u +%Y%m%dT%H%M%SZ)"
docker compose up -d
```

Keep a copy off the server. Back up `.env` separately with restrictive permissions; never commit it or upload it to a PR.
If a copy fails or disk runs out, inspect the failure before treating the destination as complete.

For a live **archive-first** backup, install SQLite's CLI on the host and use its backup API, which includes committed WAL
transactions. The following only backs up the archive, not a mutually synchronized set of all indexes:

```sh
mkdir -p backups
sqlite3 data/archive.db ".timeout 60000" ".backup 'backups/archive.db'"
sqlite3 backups/archive.db 'PRAGMA quick_check;'
```

Choose a fresh destination per retained backup. Repeat `.backup` for `data/books.db` if retaining the working index;
for an exact whole-directory point in time, use the stopped-services method. A copied published symlink needs its actual
generation target too. Do not delete live WAL files to make copying easier.

To restore a full directory backup, stop both services, move the current directory aside for rollback, then copy the
chosen backup (replace the placeholder with a real path):

```sh
docker compose stop shelf shelf-crawler
mv data "data-before-restore-$(date -u +%Y%m%dT%H%M%SZ)"
cp -a backups/data-TIMESTAMP data
docker compose up -d
```

Verify ownership matches Compose's UID/GID. For an **archive-only** restore, create a fresh `data` directory owned by that
user, copy the backed-up file to `data/archive.db`, and rebuild before starting the services:

```sh
docker compose run --rm --no-deps shelf-crawler rebuild
docker compose up -d
```

`rebuild` reads archived listings/enrichment offline, replaces the working index, derives similarity and **already exports**
a published generation. `export` alone is appropriate when the working DB is intact and only publication is missing.
Never rebuild on a synthetic task-010 companion archive: it intentionally lacks real raw catalogue listings. Preserve the
original archive's work identity tables rather than starting a fresh archive against an old working index.

## Troubleshooting

**“Index not published yet” / 503.** Check `docker compose logs --tail=100 shelf-crawler shelf`, status, mounts, ownership,
and that `data/index/books.db` resolves to an existing generation. Startup seeding may still be running. When the working
DB is complete, stop the crawler and run the offline `export` sequence above; use `rebuild` only if the working DB needs
recovery. A schema mismatch requires coordinated versions, not a guessed database path.

**Caddy 502.** Check `docker compose ps` and `docker compose logs --tail=100 shelf`. Confirm the configured Caddy instance
shares `caddy_proxy` and routes to `shelf:4173`. The crawler is deliberately absent from that network. There is no host
`:8080` or `:4173` mapping in this Compose file. Caddy's configuration lives outside these repositories.

**Budget spent.** Read status and the request log; wait for UTC rollover or deliberately change the budget. Restarting
reloads today's persisted counts and does not reset it. Setting `DAILY_REQUESTS=0` makes requests unlimited. Preserve
cached pages; a half-finished full crawl is not a reason to delete the archive.

**Crawl looks stuck / `crawl.lock`.** First check status, `/v1/jobs` and logs: large crawls/exports take time, and jobs can
wait on the same lock. The lock is a kernel `flock`, not a PID marker; an idle leftover file is normal. Never unlink it
while a process could hold it, which would allow two writers. A killed process releases its lock but loses in-memory job
history and may leave a persisted library status reading “crawling”. Stop the daemon before a one-off retry, or submit a
normal admin update/refresh after checking no job is active. Do not repair that state with ad hoc SQL.

**Disk filling.** On the host, inspect `du -sh data/* data/index/*` and `df -h data`. Covers have hourly LRU eviction under
`COVER_CACHE_MB` (default 2048 MiB); deletion is recoverable but causes refetches. Old published generations older than one
hour are cleaned during publication, not by an independent hourly sweep; the current target is retained. Never remove
that target. WAL can grow with long-running readers/transactions; stop services and take a backup before investigating
checkpointing with host SQLite tools. Do not remove `archive.db-wal` or run speculative `VACUUM` under disk pressure.
The archive deliberately keeps history and is not a disposable cache.

**Read the request log.** Host SQLite CLI, read-only:

```sh
sqlite3 -readonly data/archive.db "SELECT day,hour,host,endpoint,status,sum(n) AS requests,sum(bytes) AS bytes,sum(ms) AS ms FROM request_log GROUP BY day,hour,host,endpoint,status ORDER BY day DESC,hour DESC LIMIT 40;"
```

Counts include retries and failures; endpoint/host/status splits distinguish bulk catalogue activity from images and live
lookups. UTC day/hour columns correspond to the daily budget. No special `request-log` crawler command exists.

## Sizing and measured limits

[Streaming exporter PR #16](https://github.com/fenndev/shelf-crawler/pull/16) measured a **512,796-book, 1,303-library,
28.9-million-holding synthetic** fixture: full export **51 minutes, 6.4 GB peak RAM, 3.9 GB published file**; availability
refresh **13.6 minutes, 251 MB peak RAM**. Similarity occupied about 26 minutes of that full export. The prior buffered
implementation exhausted roughly 14 GB. These are observations from that PR's machine/data, not a capacity guarantee;
reserve extra RAM/disk for the other service, SQLite caches, archive, working DB and concurrent generations.

[Survey PR #10](https://github.com/fenndev/shelf-crawler/pull/10) recorded **1,312 requests** and **29,250,517 summed
collection ebook counts** (23 zero collections). This is overlapping collection holdings, **not 29 million distinct books**.
The registry/scope can change; use that historical survey's coverage details when comparing totals.

The reproducible [task-010 report](scale.md) measured a smaller fixture on this workspace: 100,000 source books,
300 libraries, 9,088,534 exported holdings, **506.14 s full export, 1.36 GiB peak RSS, 924.7 MiB published file**.
Disk prevented testing the requested national fixture. Do not extrapolate these results into a promise that a small home
server can export every national collection. Start with a bounded scope and monitor actual export RSS, free disk and budget.
