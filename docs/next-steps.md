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
* The crawler publishes schema 2.1: stable works, editions and holdings, consortium members from `/branches`, and a
  national registry of 4,697 libraries. Both the working and published indexes have no 52-library limit.
* Shelf reads the published index read-only, with no query-time edition dedupe, schema migrations or upstream calls.
  Visitors choose their own libraries in the `shelf_libs` cookie; consortium members inherit their shared collection.
  The v2 smoke run reported 94 checks passing (`78050a0` in Shelf).
* The HTTP API serves cached live availability, covers, status and authenticated admin jobs. Every upstream request goes
  through the shared client: daily budget, hourly `request_log`, and a page cache that lets interrupted crawls resume.
* `run` serves the API and schedules daily updates, new libraries, availability and rolling full re-crawls within the
  budget. It publishes a full export when books changed, otherwise updates availability in place.
* National expansion is configured with `CRAWL_STATES`; it has not been run. Borrowing still needs OverDrive approval;
  ratings and the remaining national-scale measurements are future work.

## Keep as-is (hard-won behaviour; don't rewrite)
* `internal/text`: normalisation pinned by golden tests. Book identity in existing data depends on it.
* `internal/overdrive`: crawler, including the cheapest-facet split for the 200-page cap and handling of the API's quirks.
* `internal/archive`: the format of data already collected. Changing it means re-fetching, which is exactly what goal 6 forbids.

## Steps, in order
1. **Contract first.** ✅ Done: [`docs/contract.md`](contract.md) and [`schema.sql`](../schema.sql)
   (now v2.1; `7654366`, `694a3ca`), checked by `contract_test.go`. Decisions still open for the owner are in contract.md §12. Original brief: write the v2 index schema and the crawler HTTP API in this repo (`docs/contract.md` plus `schema.sql`),
   before changing either codebase. Include:
   - `work` with a stable work id, `edition`, `holding(lib_id, work_id, owned, avail, holds, wait, always)`, `library` with
     consortium parent and state;
   - a precomputed `similar(work_id, neighbour_id, rank)` table;
   - `meta.schema_version`.
   The web app opens the index read-only and refuses a major version it doesn't know.
2. **Crawler writes v2.** ✅ Done (`6ffc9a7`, `30c031f`, `694a3ca`, `4c0183d`): `shelf-crawler export`
   (also run by `rebuild` and daily by `run`) publishes
   `data/index/books.db` from the working index and the archive, offline. Same-work rules ported to `internal/match`
   (golden tests from the web app's util.js); stable work ids seeded from v1 ids and kept in the archive; holdings;
   consortia from archived `/libraries/<key>` records; similar lists matching the web app's 95% at top 10. See contract.md
   §12 for the matching mistakes inherited from the web app, and the Step 2 notes below. Original brief: build it from the
   archive (`rebuild` must produce it offline). Work matching happens only here. Model consortia: members inherit the
   parent's collection plus their own Advantage titles.
3. **Website reads v2.** ✅ Done: Shelf `78050a0` moves library filters to holdings, removes query-time dedupe,
   migrations and upstream fetching, and keeps the UI. The visitor's library choice is a cookie; the v2 smoke run passes.
4. **Crawler API.** ✅ Done: `05cd9d5` adds `serve` (also in `run`): cached live availability written back to the
   archive, covers, status and authenticated admin jobs. Shelf uses it instead of making upstream requests.
5. **Request budget and scheduler.** ✅ Done: `05cd9d5`, `05443ad` add the daily cap, hourly request log and resumable
   page cache. Daily jobs prioritize updates, new libraries, stalest availability and rolling re-crawls; visitor-based
   availability priority remains an open question below.
6. **Measure national scale** before crawling it. The registry (`694a3ca`) answers most classification work: 1,312
   OverDrive sites with their own collection (443 public, 196 consortia), and 2,138 members borrowing through consortia.
   The 2026-11-05 scratch `survey --states all --kinds all` measured all 1,312 collections with 1,312 requests:
   29,250,517 collection-title counts, including duplicates across collections; 23 collections had zero ebooks.
   By kind: public 443 / 17,938,369 ebooks; consortium 196 / 8,699,500; academic 367 / 2,246,102;
   special 305 / 366,429; school 1 / 117. Largest reported collection: Pueblo, 838,345 ebooks.
   The registry includes non-public and QA sites (e.g. `qa`, 224,519 ebooks); classification needs review before
   treating the sum as public-library coverage. Total distinct titles still require measurement. Counts are archived
   in `collection_size`; the 30-day cache was checked with a second run making zero requests. Full output: task 009 PR.
7. **Scale out** by configuration: `CRAWL_STATES=WA`, then a few states, then `all`, after contacting OverDrive. Watch
   `/v1/status`, coverage and the archive's `request_log` as the daily scheduler adds libraries within its budget.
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
* With the crawler API running (`shelf-crawler serve`) and Shelf pointing at the published index, run `npm run smoke`
  from the Shelf repository, with browser checks enabled (`PLAYWRIGHT_MODULE=… CHROMIUM=…`).
* For schema changes, compare old and new indexes table by table (counts and samples) and explain every difference.

## Open questions for the owner
* Is roughly 50–100 GB of disk on the home server acceptable at national scale?
* When to contact OverDrive?
* Should availability priority use anonymous counts of which libraries visitors pick?
