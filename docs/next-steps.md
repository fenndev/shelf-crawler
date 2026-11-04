# Next steps (handoff, Nov 2026)

Read this first, then `AGENTS.md` and `docs/design.md` (which has the national-scale details). The web app is
github.com/fenndev/shelf (SvelteKit); this repository is the crawler and database (Go). The contract between them is `docs/contract.md`.

## Goals (from the owner)
1. People pick the libraries they have access to and search every free ebook available to them. **National: every US library system.**
2. Two repositories: website (`shelf`) and crawler + database (`shelf-crawler`).
3. Unauthenticated visitors see up-to-date availability for their libraries, including holds and copies free now.
4. Borrow and place holds without leaving Shelf, through OverDrive's official APIs.
5. Ratings and reviews from open sources (Goodreads, BookWyrm, Kindle and others were mentioned; see constraints).
6. Keep a permanent local trove of everything fetched; request as little live data as possible.

## Where things stand
* The Go port of the old Python pipeline is done and verified: an offline rebuild is row-for-row identical to the Python output,
  similar-book quality is unchanged, and Shelf's smoke tests pass (76) on the Go-built index.
* It covers 15 Washington libraries (`cmd/shelf-crawler/libraries.go`), with a permanent `archive.db`, daily `update` +
  `availability`, a monthly `refresh`, and an offline `rebuild`.
* Main blocker for goal 1: `book.lib_mask` is a bitmask, so an index holds **at most 52 libraries**.
* The website still does too much server-side. It re-checks "same work / same author" at query time (`src/lib/server/util.js`,
  `search.js`, `browse.js`), fetches covers and live availability from OverDrive itself, and runs schema migrations.

## Keep as-is (hard-won behaviour; don't rewrite)
* `internal/text`: normalisation pinned by golden tests. Book identity in existing data depends on it.
* `internal/overdrive`: crawler, including the cheapest-facet split for the 200-page cap and handling of the API's quirks.
* `internal/archive`: the format of data already collected. Changing it means re-fetching, which is exactly what goal 6 forbids.

## Steps, in order
1. **Contract first.** ✅ Done: [`docs/contract.md`](contract.md) and [`schema.sql`](../schema.sql) (v2.0), checked by
   `contract_test.go`. Decisions still open for the owner are in contract.md §12. Original brief: write the v2 index schema and the crawler HTTP API in this repo (`docs/contract.md` plus `schema.sql`),
   before changing either codebase. Include:
   - `work` with a stable work id, `edition`, `holding(lib_id, work_id, owned, avail, holds, wait, always)`, `library` with
     consortium parent and state;
   - a precomputed `similar(work_id, neighbour_id, rank)` table;
   - `meta.schema_version`.
   The web app opens the index read-only and refuses a major version it doesn't know.
2. **Crawler writes v2.** ✅ Done: `shelf-crawler export` (also run by `rebuild` and daily by `run`) publishes
   `data/index/books.db` from the working index and the archive, offline. Same-work rules ported to `internal/match`
   (golden tests from the web app's util.js); stable work ids seeded from v1 ids and kept in the archive; holdings;
   consortia from archived `/libraries/<key>` records; similar lists matching the web app's 95% at top 10. See contract.md
   §12 for the matching mistakes inherited from the web app, and the Step 2 notes below. Original brief: build it from the
   archive (`rebuild` must produce it offline). Work matching happens only here. Model consortia: members inherit the
   parent's collection plus their own Advantage titles.
3. **Website reads v2.** Library filters become holdings queries. Delete the website's query-time dedupe, its schema
   migrations and its upstream fetching. Keep the UI, and keep `npm run smoke` green throughout.
4. **Crawler API** (a small HTTP server, `shelf-crawler serve`):
   - `GET /v1/availability?lib=&titles=`, live from OverDrive, cached about 5 minutes, written back to the archive so one
     visitor's lookup serves everyone;
   - `GET /v1/status` (crawls, request budget, coverage);
   - covers, so the website makes no upstream calls at all.
5. **Request budget and scheduler.**
   - A global requests-per-day cap, enforced by the existing `overdrive.Client`, with requests logged in the archive.
   - Priority order: titles added since the last crawl, then metadata for new titles, then availability tiered by how
     often visitors pick a library, then rolling full re-crawls.
6. **Measure national scale** before crawling it. Classify Libby directory entries (public, school, consortium member, empty)
   and count ebooks per collection. A sample of 60 entries found 28 with no ebooks of their own.
7. **Scale out**: Washington, then a few states, then national, watching coverage and the request log.
8. **Borrowing (goal 4)**, after OverDrive approval:
   - patron sign-in by card + PIN or QR code, through the OAuth password grant, against the Circulation API;
   - sessions and encrypted token storage in a separate small app database (not `books.db`);
   - borrowing grows library by library, because OverDrive issues credentials per library unless Shelf is that library's
     authentication provider.
9. **Ratings (goal 5)** as a source plugin: Open Library (already archived per ISBN), BookWyrm (open, sparse), Hardcover
   (check its API terms).

## Step 2 notes (Nov 2026)
* Test data: Tacoma, Everett and Washington Anytime crawled fresh (3,830 requests at 2/s). 85,466 books -> 84,903 works,
  87,051 editions, 113,067 holdings; export takes about 2 minutes on 4 cores (similar lists 1m40s).
* Similar lists vs the web app's similar.js: 95% of the top 10 shared on Tacoma + Everett, 92.5% with Anytime added (the
  inverted-file index is approximate for languages over 20k works; raise the probe count in similar.go for more recall).
* Offline `rebuild` (network deliberately broken) then export: identical work ids, aliases and editions. The remaining
  differences come from the working index (a live crawl stores no count for always-available titles where a rebuild stores
  0, and 36 books choose a different representative edition) and from refitting the embedding model (75% top-10 overlap
  between two fits, in line with earlier refits).
* Shelf smoke tests on the rebuilt working index: 56 pass, 5 fail. 3 are `/libraries`, which reads the old Python worker's
  `job` table that crawler-built indexes never had (Step 3 removes it); 2 need books these libraries don't hold.
* Consortium detection needs each library's `/libraries/<key>` record in the archive. Crawls from now on store it; older
  archives get it on the next `update` (one request per library). The Washington list now crawls `anytime` (the shared
  collection) instead of `anytime-puyallup`. Members are crawled only when they show more ebooks than the consortium
  (`consortia`, weekly from `run`; `add` applies the same rule). An existing index that still has `anytime-puyallup` drops
  it at the first weekly check after `anytime` is added, unless Puyallup has titles of its own.
  Checked live: `anytime-puyallup` shows 70,899 ebooks, the same as `anytime`, so it is not crawled. Anytime's 81 member
  libraries come from its `/branches` list and each gets a library row (a Bellingham visitor borrows 69,622 works).
  OverDrive publishes no list of member keys, so Advantage collections of members nobody has added stay unknown.

## Constraints
* **Goodreads** stopped issuing API keys in 2020; scraping breaks its terms. **Amazon/Kindle** reviews have no open API.
  Don't build either without a legitimate access path.
* The thunder API is public but undocumented. Keep `CRAWL_RPS` low, and talk to OverDrive before going national (the owner
  should apply now: approval takes a week or more, and step 8 depends on it).
* Never request what the archive already answered, whether it was found or not.

## How to verify each step
* `gofmt -w . && go vet ./... && go test ./...`
* An offline `rebuild` on a copy of a real archive, run with the network deliberately broken.
* Shelf's `npm run smoke` against the result, with browser checks enabled.
* For schema changes, compare old and new indexes table by table (counts and samples) and explain every difference.

## Open questions for the owner
* Is roughly 50–100 GB of disk on the home server acceptable at national scale?
* When to contact OverDrive?
* Should availability priority use anonymous counts of which libraries visitors pick?
