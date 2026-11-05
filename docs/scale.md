# Reproducible synthetic scale benchmark

Measured 2026-11-05 in a managed Linux workspace: **2 CPU quota, 8 GiB memory limit, 7.9 GiB filesystem** with about
4.2 GiB initially free. Python 3.12 / SQLite 3.53.1, Go 1.26, Node 24.22.1; application dependencies from the lockfile.
This report is a **reduced scale test**, not a successful national-size validation.

## Build the fixture (offline)

From shelf-crawler, with Python's standard library only (its SQLite must support the FTS5 options in the working schema):

```sh
python3 scripts/synth-index.py /tmp/synth-small/books.db --books 50000 --libraries 50 --seed 42
python3 scripts/synth-index.py /tmp/synth-scale/books.db --books 100000 --libraries 300 --seed 42
# Requested national target, on a host with enough free space/time:
python3 scripts/synth-index.py /tmp/synth-national/books.db --books 1500000 --libraries 1300 --seed 42
```

The script creates a working database from `internal/index/schema.sql` and a **companion synthetic archive.db** beside it.
`--archive PATH` changes the companion path. Both outputs must be new files: existing files are refused. It does not download
anything. The companion starts with artificial library_info records so export can exercise consortium inheritance. It is not a
crawl archive and cannot reconstruct listings with `rebuild`; regenerate the fixture instead. Never run against production data.

Real registry keys/names are only labels; all books, descriptions, editions, holdings and library relationships are synthetic.
Familiar title/author labels seed smoke assertions. Other titles use a word list, shared titles/different authors and series;
author book counts are Zipf-like; languages are en/es/fr/de/zh. Each book has 1–3 subjects, 3–10 tags, compressed description,
and a 256-byte int8 vector near one of 200 seeded centres. A few books have multiple editions. Collection sizes are lognormal
(median parameter 15k, capped at min(N,800k), plus smoke-anchor coverage); the first collection covers every work at these
measured sizes. Synthetic memberships are deliberately artificial, not claims about real library affiliations.

Determinism check: two fresh `--books 200 --libraries 5 --seed 42` runs yielded byte-identical working databases, SHA-256
`1c81282fe8de5c810f175897867c123bc40d8aebd5fb002e7e0f43b7cce0535c`. Pin Python/SQLite/zlib and the registry revision for
byte comparisons. Published exports contain real build timestamps and are not expected to be byte-identical.

Build the crawler and initialize each fixture's archive with the registry, then export (no upstream calls):

```sh
go build -o /tmp/shelf-crawler ./cmd/shelf-crawler
SHELF_DATA=/tmp/synth-small /tmp/shelf-crawler registry registry/us-ebook-libraries.json.gz
SHELF_DATA=/tmp/synth-small /tmp/shelf-crawler export
SHELF_DATA=/tmp/synth-scale /tmp/shelf-crawler registry registry/us-ebook-libraries.json.gz
SHELF_DATA=/tmp/synth-scale /tmp/shelf-crawler export
```

Unset production EBOOKS_DB/SHELF_ARCHIVE overrides, or explicitly point them into the same fixture directory. The measured
commands set both explicitly. The exporter was built from crawler application commit `10bb11c`; final task branch also merges
the later default matching-rules update. Web application measured at `0b3a276`. GOMAXPROCS=4, limited by the 2-CPU quota.
Wall times are monotonic elapsed time; peak process VmRSS was sampled from `/proc/<pid>/status` every 100 ms. Exports ran
one at a time; these are shared-workspace observations, not isolated hardware guarantees.

## Export results

| Fixture | Working books | Edition/library rows | Published works | Published holdings | Wall seconds | Peak RSS MiB | Working MiB | Published MiB |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| small (50 indexed libraries) | 50,000 | 1,337,009 | 49,965 | 1,142,747 | 135.27 | 771.8 | 251.9 | 233.4 |
| reduced scale (300 indexed libraries) | 100,000 | 9,818,324 | 99,925 | 9,088,534 | 506.14 | 1396.7 | 1390.8 | 924.7 |

The 1.5M-book / 1300-library / 25–30M-holding target was **not built**. The 100k/300 working file alone is about 1.36 GiB,
with a further 925 MiB published file; around 1.3 GiB remained after both fixtures and runtime files. A rough fit to the two
working-file measurements puts a 1.5M-book/30M-row working file alone above the initially free disk space, before its
published file, SQLite journals and old generations. This is a resource ceiling, not evidence that the national target is fast.

A preliminary 50k export under concurrent generation took 170.53 s / 731.2 MiB RSS; it is superseded by the sequential
135.27 s run above. One preliminary larger export was stopped before publication to correct the fixture and serialize
measurements; no timings from that incomplete run are used. Old generated small-index files were removed only after their
server was stopped. The final large export spent 4m34s computing similarity lists, according to its log.

## Website and smoke setup

From Shelf (with its locked dependencies installed):

```sh
npm run build
EBOOKS_DB=/tmp/synth-small/index/books.db SHELF_CRAWLER_URL=http://127.0.0.1:9 HOST=127.0.0.1 PORT=4173 node build
# In another terminal; use paths appropriate to the installed Playwright/Chromium:
BASE=http://127.0.0.1:4173 PLAYWRIGHT_MODULE=/path/to/playwright CHROMIUM=/usr/bin/chromium npm run smoke
```

The closed loopback crawler URL deliberately prevents upstream traffic. Covers return fallback/404, status degrades gracefully,
and live availability measures the unavailable-crawler path. This is not a live-crawler integration performance test.
All HTTP requests, including browser resources, were local. Existing Chromium checks passed: **76 passed, 0 failed, 7 skipped**.
Skips: optional token path, Kaguya/Pokémon fixtures, Cabin Fever author pair and three distinct-series regression fixtures.
The initial fixture's English-only Hobbit series hid the language picker expected by smoke; adding a French series entry
fixed the fixture. No application code or assertions were weakened.

## Request timings on the reduced scale index

Every row used a new Node server process. Readiness was checked with `/api/admin` (does not open the index). **Cold** is
its first business request; **warm** is the immediate second identical request. These are process-cold, not OS-page-cache-cold;
there was no privileged cache flush. HTML rows time server rendering/transfer, not full browser asset loading.
All cases ran sequentially after export completed, without concurrent exports. The application still schedules its normal
50-ms facet warmup, so the second request may collide with it: see the diagnostic below. All times are milliseconds.
POST rows exercise auth or validation refusal only; no library mutation/job was submitted. The final five coverage rows
(empty/deep search, explicit modes, city lookup) also had local SQL tracing enabled; they are diagnostic timings.

| Request / case | Cold ms | Immediate repeat ms | HTTP cold/repeat | Slow-plan group |
|---|---:|---:|---|---|
| `/` | 180.7 | 548.7 | 200/200 | A–C |
| `/?q=history` | 144.7 | 613.1 | 200/200 | A–C |
| `/?q=quartz` | 81.4 | 504.5 | 200/200 | A–C |
| `/?q=The+Name+of+the+Wind` | 104.2 | 557.8 | 200/200 | A–C |
| `/?q=brandon+sanderson` | 120.7 | 524.9 | 200/200 | A–C |
| `/?q=9780000000026` | 64.8 | 484.7 | 200/200 | — |
| `/book/2` | 58.7 | 505 | 200/200 | A–C |
| `/author/1` | 46 | 505.1 | 200/200 | A–C |
| `/author/2` | 108.3 | 556.8 | 200/200 | A–C |
| `/series` | 69.2 | 522.9 | 200/200 | A–C |
| `/series/1` | 47.6 | 534.8 | 200/200 | A–C |
| `/series?q=synthetic` | 71 | 560.7 | 200/200 | A–C |
| `/like` | 30.7 | 529.1 | 200/200 | A–C |
| `/like?q=hobit` | 94.9 | 505.8 | 200/200 | A–C |
| `/saved` | 23.6 | 2.5 | 200/200 | — |
| `/libraries` | 66.8 | 529.4 | 200/200 | A–C |
| `/not-a-page` | 10.6 | 3.3 | 404/404 | — |
| `/book/999999999` | 19.5 | 525 | 404/404 | A–C |
| `search history` | 106.3 | 522 | 200/200 | A–C |
| `search quartz` | 41.9 | 497.3 | 200/200 | — |
| `search The Name of the Wind` | 82 | 582.1 | 200/200 | A–C |
| `search brandon sanderson` | 82.3 | 551.2 | 200/200 | A–C |
| `search 9780000000026` | 38.8 | 492.9 | 200/200 | — |
| `search zzzznotaword` | 59.6 | 539.7 | 200/200 | A–C |
| `sort relevance` | 103.6 | 471.9 | 200/200 | — |
| `sort popular` | 90.7 | 452.5 | 200/200 | — |
| `sort newest` | 95.7 | 480.5 | 200/200 | — |
| `sort oldest` | 103.3 | 474.6 | 200/200 | — |
| `sort title` | 86.6 | 464.1 | 200/200 | — |
| `sort author` | 87.7 | 484.2 | 200/200 | — |
| `sort libraries` | 108.9 | 468.5 | 200/200 | — |
| `sort rated` | 109.4 | 459 | 200/200 | — |
| `filter lang=en` | 512.4 | 62.4 | 200/200 | — |
| `filter lang=es` | 504.4 | 61.4 | 200/200 | — |
| `filter lang=fr` | 520.3 | 64.4 | 200/200 | — |
| `filter lang=de` | 529.6 | 63.4 | 200/200 | — |
| `filter lang=zh` | 526.3 | 72.7 | 200/200 | — |
| `filter fmt=ebook-kindle` | 705.9 | 89.2 | 200/200 | — |
| `filter fmt=ebook-epub-adobe` | 593.7 | 67.9 | 200/200 | — |
| `filter genre=1` | 560 | 63 | 200/200 | — |
| `filter tag=1` | 578.7 | 74 | 200/200 | — |
| `filter author=1` | 498.9 | 59.8 | 200/200 | — |
| `filter y1=2000` | 529.1 | 67.6 | 200/200 | — |
| `filter y2=2015` | 505 | 70.8 | 200/200 | — |
| `filter avail=1` | 749.7 | 78.3 | 200/200 | — |
| `filter page=3` | 92.5 | 456.4 | 200/200 | — |
| `cookie anytime avail=0` | 762.7 | 107.9 | 200/200 | — |
| `cookie anytime avail=1` | 1069.1 | 148.4 | 200/200 | — |
| `cookie anytime,tacoma,kcls,spl,everett avail=0` | 1523.6 | 101.1 | 200/200 | — |
| `cookie anytime,tacoma,kcls,spl,everett avail=1` | 2330.7 | 214.1 | 200/200 | — |
| `/api/books?ids=1,2,3,4` | 22.8 | 535.1 | 200/200 | A–C |
| `/api/book/2` | 40.4 | 547.2 | 200/200 | A–C |
| `/api/book/2/live` | 36.7 | 559 | 200/200 | A–C |
| `/api/book/999999999` | 11.5 | 563.9 | 404/404 | A–C |
| `/api/similar/2?limit=10` | 30.6 | 505.7 | 200/200 | A–C |
| `/api/similar/2?limit=100` | 59.6 | 613.8 | 200/200 | A–C |
| `/api/similar/999999999` | 9.6 | 1.7 | 404/404 | — |
| `/api/suggest?q=hobit` | 52.3 | 498.5 | 200/200 | — |
| `/api/suggest?q=history` | 73.3 | 496.1 | 200/200 | — |
| `/api/libraries` | 26.5 | 510.9 | 200/200 | A–C |
| `/api/libraries/find?q=Tacoma` | 26.4 | 6.8 | 200/200 | — |
| `/api/libraries/find?q=98402` | 21.8 | 5.4 | 200/200 | — |
| `/api/libraries/find?lat=47.25&lon=-122.44` | 23.7 | 549.9 | 200/200 | A–C |
| `/api/libraries/find?q=zzzznotaword` | 27.5 | 514.8 | 200/200 | A–C |
| `/api/admin` | 2.8 | 1.4 | 200/200 | — |
| `/covers/2-s.webp` | 4.4 | 1.5 | 404/404 | — |
| `/covers/2.webp` | 4.3 | 1.1 | 404/404 | — |
| `POST /api/admin {"token":"wrong"}` | 8 | 2.7 | 403/403 | — |
| `POST /api/admin {"token":"bench"}` | 8.7 | 2.9 | 200/200 | — |
| `POST /api/admin {"logout":true}` | 5 | 2 | 200/200 | — |
| `POST /api/libraries {"action":"bogus"}` | 5.5 | 2.1 | 400/400 | — |
| `POST /api/libraries {"action":"add","key":""}` | 6.4 | 2.6 | 400/400 | — |
| `empty search page` | 102.1 | 535.9 | 200/200 | A–C |
| `deep search page` | 155.8 | 562.8 | 200/200 | A–C |
| `author mode` | 84.9 | 585.7 | 200/200 | A–C |
| `title mode` | 112.1 | 591.2 | 200/200 | A–C |
| `library city search` | 34.7 | 528.1 | 200/200 | A–C |

All 200/301/400/403/404 responses above are expected for their cases; no request returned 5xx. Cookies were exactly
`shelf_libs=anytime` and `shelf_libs=anytime,tacoma,kcls,spl,everett`, with avail both off and on. The synthetic root owns
all works, so these exercise broad inherited scope; they are not measurements of five small independent collections.
Queries include all search sort keys, all languages, format/genre/tag/author/year/availability filters, pagination, ISBN,
common/rare/title/author queries, book detail/live, author and series pages, series index, saved, like, suggest, libraries by
name/city/zip/coordinates, admin GET/POST and cover routes. Static assets are outside this HTTP endpoint table.

## Slow cases: startup facet warmup (task 013)

No cold case exceeded 3 seconds. The immediate-repeat cases marked A–C exceeded 500 ms. Each was replayed with temporary,
environment-gated SQL logging in a local build only; the source file was restored and no application diff was committed.
Every marked case's trace contained these same startup scans. `EXPLAIN QUERY PLAN` was captured against the actual
published database (Python SQLite 3.53.1; application better-sqlite3 uses 3.53.4):

### Plan A: genre CSR

```sql
SELECT work_id, subject_id FROM work_subject ORDER BY work_id;
-- SCAN work_subject
```

### Plan B: tag CSR

```sql
SELECT bt.work_id, bt.tag_id
FROM work_tag bt JOIN tag t ON t.id=bt.tag_id
WHERE t.n >= 5 AND t.type IN ('audience','bisac','series','publisher')
ORDER BY bt.work_id;
-- SCAN bt USING COVERING INDEX work_tag_w
-- BLOOM FILTER ON t (id=?)
-- SEARCH t USING INTEGER PRIMARY KEY (rowid=?)
```

### Plan C: per-work language / format arrays

```sql
SELECT id, lang, fmt_mask FROM work;
-- SCAN work
```

These are intentional full-index initialization scans, not proof of a missing query index. `hooks.server.js` schedules
`warmFacets()` after 50 ms; its synchronous SQL/array work occupies the HTTP event loop. A request to an unrelated page
can therefore pay the startup cost after an earlier request has already returned. Profiling does not attribute the entire
stall to one SQL statement: synchronous array construction and initial default search are included.

A further replay waited one second before a third identical request. The following table gives the settled diagnostic
for every slow case; timings are from the separate traced replay and can vary from the main run above.

| Slow case | Settled third request ms | Plans seen |
|---|---:|---|
| `/` | 24.7 | A, B, C |
| `/?q=history` | 81.9 | A, B, C |
| `/?q=quartz` | 9 | A, B, C |
| `/?q=The+Name+of+the+Wind` | 35.4 | A, B, C |
| `/?q=brandon+sanderson` | 39.1 | A, B, C |
| `/book/2` | 10 | A, B, C |
| `/author/1` | 5.7 | A, B, C |
| `/author/2` | 63.8 | A, B, C |
| `/series` | 10.9 | A, B, C |
| `/series/1` | 6.1 | A, B, C |
| `/series?q=synthetic` | 13.5 | A, B, C |
| `/like` | 4.1 | A, B, C |
| `/like?q=hobit` | 12 | A, B, C |
| `/libraries` | 14.1 | A, B, C |
| `/book/999999999` | 5.2 | A, B, C |
| `search history` | 65.1 | A, B, C |
| `search The Name of the Wind` | 33 | A, B, C |
| `search brandon sanderson` | 36.6 | A, B, C |
| `search zzzznotaword` | 25.7 | A, B, C |
| `/api/books?ids=1,2,3,4` | 4.8 | A, B, C |
| `/api/book/2` | 13.1 | A, B, C |
| `/api/book/2/live` | 5.6 | A, B, C |
| `/api/book/999999999` | 3.8 | A, B, C |
| `/api/similar/2?limit=10` | 3 | A, B, C |
| `/api/similar/2?limit=100` | 3.8 | A, B, C |
| `/api/libraries` | 3.9 | A, B, C |
| `/api/libraries/find?lat=47.25&lon=-122.44` | 5.3 | A, B, C |
| `/api/libraries/find?q=zzzznotaword` | 4.8 | A, B, C |
| `empty search page` | 24.6 | A, B, C |
| `deep search page` | 68 | A, B, C |
| `author mode` | 34.7 | A, B, C |
| `title mode` | 51.1 | A, B, C |
| `library city search` | 5.3 | A, B, C |

Follow-up: [task 013](../handoff/tasks/013-startup-prewarm.md), review lane because hooks/search/index-reading behavior is
protected. It asks for removal or explicit readiness scheduling of this shared stall while preserving exact facets and
version invalidation. **No performance fix is included in task 010.** No additional code finding was established by this run.
Full per-request SQL traces and expanded query plans were retained as workspace artifacts (`/tmp/010-sql.jsonl`,
`/tmp/010-extra-sql.jsonl`, `/tmp/010-plans.json`), not committed data. The plans above are the shared slow-path plans
present in every flagged trace; ordinary route queries were also captured in those artifacts.

## Limits and follow-through

- One seed, two reduced fixture sizes, one HTTP client at a time; no throughput/concurrency claims.
- Publication includes synthetic duplicate-title grouping and inherited consortium collections, with output counts shown
  above. Ratings are absent from the synthetic archive, so `rated` exercises unrated ordering, not rating quality.
- Real availability latency, cover downloads, borrowing and national unique-title counts were not measured.
- Repeat at the requested national size on a host with enough disk/RAM before declaring national launch readiness.
- Task 011 documents operations. Task 012 starts only after task 010 merges and uses the small published fixture.
