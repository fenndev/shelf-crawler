# Shelf crawler: design for national scale

Status: proposal, Nov 2026. The Go port of the original pipeline (this repository) is done; this document is the plan
from here to every US library. Goals since agreed: two repositories (web, crawler + database); every US library system;
up-to-date availability and holds for the libraries a visitor picks; borrowing without leaving Shelf through OverDrive's
official APIs (patron authentication, per-library credentials); ratings and reviews from open sources.

## 1. Goal

One service that knows every library ebook in the United States (and can grow past OverDrive), fetches each fact from an
upstream API as few times as possible, keeps everything it fetched forever, and hands the web app a ready-to-query index.
The web app stays a read-only SvelteKit site; it never talks to OverDrive, Open Library or any other upstream directly.

Borrowing and holds inside Shelf are a goal: they require OverDrive API approval and patron sign-in (card + PIN or QR code),
with separate credentials per library unless Shelf is that library's authentication provider, so borrowing will grow library
by library while browsing is national. Non-goals for now: audiobooks, non-US libraries (the model allows them later).

## 2. What the Python pipeline taught us (measured, not guessed)

| Fact | Measurement |
|---|---|
| Page cap | `/libraries/{key}/media` serves at most 200 pages × 100; deeper pages repeat page 200 |
| Full crawl cost | Tacoma 27.6k ebooks: 278 requests. KCLS 258k: ~10.9k (facet slicing, ~2.2× overlap). Sno-Isle 329k: ~14k |
| Incremental crawl | `addedDate=days-0-7`: 2 requests for a week of Tacoma additions (102 titles) |
| Bulk availability | `/media/availability?titleIds=` takes ≥300 ids; 250/request: Tacoma 27.6k titles in 111 requests, ~70 s |
| Bulk metadata | `/v2/media/bulk?titleIds=` 200/request; HTTP 404 when none of the ids exist; occasional `null` bodies and 500s |
| Raw size | raw list item ≈ 1.8 KB zlib (it repeats the whole title record per library); trimmed title record ≈ 1.1 KB |
| Directory | 13,159 entries worldwide. Random sample of 60: 28 have 0 ebooks of their own (consortium members, schools); public median 38, mean ≈ 3.4k per entry, a few systems hold most titles |
| Open Library | page counts for ~25–45% of titles via work-level `number_of_pages_median`; 40 ISBNs/request at 1 req/s |
| Rebuild | 44k listings → full search index offline in ~64 s (Python); identical counts to the crawled index |
| Dedupe | Everett's 16.4k ebooks matched 6.5k works already indexed from Tacoma (works are shared heavily across libraries) |

Rough national scale (to verify in phase 0): tens of millions of listings, a few million distinct titles, low thousands of
collections that actually hold books. One full national pass ≈ 0.5–1M requests: days, not hours, at a polite rate.
Daily "added" passes ≈ 1–2 requests per non-empty collection. Daily availability for everything does **not** fit a polite
budget (tens of millions of titles / 250 ≈ 100k+ requests), so availability must be prioritised (section 6).

## 3. Language: Go

The work is network-bound and long-running. Go gives a single static binary, cheap concurrency with per-host rate limiting,
low memory, easy cross-compilation for the home server, and a standard library that covers HTTP, JSON, gzip and SQL. Rust's
advantages (zero-cost abstractions, no GC) don't matter at a few requests per second, and it would cost more development time.

Libraries: `net/http`, `golang.org/x/time/rate`, `modernc.org/sqlite` (pure Go, no cgo, FTS5 built in) or `mattn/go-sqlite3`
if profiling demands it, `log/slog`. No framework.

## 4. Shape

```
shelf-crawler (Go, one binary, subcommands)          shelf (SvelteKit, this repo)
  crawl   ─► sources ─► fetcher (budget, retries)       reads  index.db  (read-only, swapped atomically)
                │                                       calls  crawler /v1/availability (optional, live status)
                ▼
            archive.db  (raw responses, append-only)  ◄─ source of truth, back this up
                │
  build   ─► canonical model (works, editions, holdings)
                │
  publish ─► index.db  (search schema v1)  ─────────────► web app
  serve   ─► /v1/availability, /v1/status (small HTTP API, caches live lookups)
```

* **Sources** are plugins behind one interface, so cloudLibrary, Boundless (Axis 360), Hoopla or Palace can be added without
  touching the rest:
  ```go
  type Source interface {
      Name() string                                              // "overdrive"
      Collections(ctx) ([]Collection, error)                     // libraries / consortia this source knows
      Crawl(ctx, c Collection, since *time.Time, out chan<- Listing) error   // full when since == nil
      Titles(ctx, ids []string) ([]TitleRecord, error)           // metadata in bulk
      Availability(ctx, c Collection, ids []string) ([]Avail, error)
  }
  ```
* **Fetcher**: every upstream request goes through it. Token bucket per host, a global daily budget, retry with backoff,
  `Retry-After` respected, circuit breaker on 403/429. It writes the raw response to the archive *before* anything parses it.
* **Archive** (`archive.db`, or one file per source): append-only. Never re-request what is in it; negative answers are stored.
* **Build** turns archive rows into the canonical model; **publish** writes `index.db` to a temp file and renames it into
  place, so the web app swaps to the new index atomically.

## 5. Data model

### Archive (raw, permanent)
Same ideas as `pipeline/archive.py`, with one change forced by scale: **don't store the full raw item per listing.**
At ~1.8 KB × tens of millions of listings that's tens of GB of mostly duplicated title metadata. Instead:

* `title_raw(source, title_id, fetched, found, body)`: the full record once per title (from bulk metadata, or the first time a
  listing shows it). Content hash kept; a changed record is stored as a new version, not overwritten.
* `listing(source, collection, item_id, title_id, first_seen, last_seen, gone, formats, flags)`: the per-library facts only.
* `avail_obs(source, collection, title_id, at, owned, avail, holds, wait, always)`: one row per *change*.
* `ol_isbn(isbn, fetched, body)`, `cover(key, fetched, status, sha256)` (image bytes on disk by hash).
* `request_log(at, host, endpoint, status, bytes, ms)`: so the budget and politeness are auditable.

### Canonical (rebuilt from the archive)
* `work` (the book) ← `edition` (ISBN, format, language) ← `holding(collection, edition, title_id)`.
* `collection(id, source, key, name, parent_id, state, kind)`: consortia have members; a member's own `holding` rows are only
  its Advantage titles, and the parent's are inherited. This is what turns ~13k directory entries into the low thousands of
  collections that need crawling.
* Same-work rules (`sameWork`, `sameAuthorish`, series splitting) move here, ported with the unit tests in `scripts/unit.mjs`
  as golden cases.

### Index for the web app (`index.db`, schema versioned)
The current `book.lib_mask` bitmask (max 52 libraries) cannot scale. Replace it with:
* `book` (one row per work, display fields, popularity, pages, grade, …), FTS5 tables as today.
* `holding(book_id, lib_id, best_avail, owned, holds, wait, always)` with an index on `(lib_id, book_id)`.
* "At my libraries" becomes `book_id IN (SELECT book_id FROM holding WHERE lib_id IN (…mine…))`. A visitor picks a handful
  of libraries, so this is a few index range scans. Facet counts use the same set; the in-memory CSR trick still applies.
* A `meta` table carries `schema_version`, `built_at` and the archive high-water mark. The web app refuses an index with a
  newer major version than it understands.

This is the one change that touches the web app substantially (search.js filters, facets, cards). It should land first,
behind the same API shape, while the Python pipeline still feeds it.

## 6. Request budget and scheduling

One global budget (default 2 req/s per upstream host, and a daily cap), spent in priority order:

1. **Added titles** for every non-empty collection, daily (`addedDate=days-0-7`): cheapest, highest value.
2. **Metadata** for titles never seen (bulk, 200/request). Never repeated.
3. **Availability** in tiers: collections people actually picked (from anonymous, aggregate cookie counts the web app reports)
   daily; popular titles everywhere weekly; the long tail monthly. Live status on the book page goes through the crawler's
   `/v1/availability`, cached 5 minutes and written back to the archive, so one visitor's lookup serves everyone.
4. **Full re-crawls** to catch withdrawn titles, rolling: each collection about once a month, big ones split across nights.
5. **Open Library** page counts and covers: background, never repeated, 1 req/s.

The scheduler runs as `shelf-crawler run` (a daemon) or `shelf-crawler crawl --once` from cron. Every request is logged,
so "how many requests did we make yesterday, and to whom" is one query.

## 7. Contract with the web app

* **Files**: `index.db` (read-only, atomic swap) and `covers/` (renders + originals by hash). The web app opens the index
  read-only and re-opens it when `meta.built_at` changes.
* **HTTP** (optional, localhost or the Docker network): `GET /v1/availability?lib=…&titles=…` (cached live status),
  `GET /v1/status` (last crawls, budget use, coverage per collection).
* The web app's `cardStatus` / `liveAvailability` call the crawler instead of OverDrive; the Python pipeline is retired once
  the Go builder produces an equivalent `index.db` (same smoke tests).

## 8. Being a good citizen

* The OverDrive "thunder" API is public but undocumented. A national crawl, even at 2 req/s, is sustained load, and likely
  outside what OverDrive expects from an unauthenticated client. Before going national, contact OverDrive about their official
  partner / library-data APIs or a data agreement. Design the fetcher so switching to an authenticated API is a source change.
* Identify honestly in the User-Agent with a contact URL, honour `Retry-After`, back off hard on 403/429, never parallelise
  against one host beyond the budget.
* Library sites and Libby links stay the way users borrow; Shelf never borrows on anyone's behalf.

## 9. Plan

0. **Measure** (a day): walk the directory, classify collections (public / school / consortium member / empty), total
   ebooks per collection with one request each (~13k requests, spread out), and estimate distinct titles from a sample.
   Confirms or replaces the numbers in section 2.
1. **Holdings model in the web app** (this repo): replace the bitmask with `holding`; Python pipeline still writes it.
2. **Go skeleton**: fetcher + budget + archive + OverDrive source; `import` command that reads the existing Python
   `archive.db` so nothing is fetched again.
3. **Go builder**: canonical model + same-work rules (ported tests) → `index.db` that passes the current smoke tests.
4. **Switch over**: Docker Compose runs `shelf-crawler run` next to the web app; Python pipeline removed.
5. **Scale out**: Washington → a few states → national, watching the request log and coverage.
6. **More sources**: cloudLibrary, Boundless, Palace (Hoopla only where a library licenses ebooks there).

## 10. Open questions

* Storage on helium: is ~50–100 GB (archive + covers at national scale) acceptable, or should the archive live elsewhere?
* Should availability tiers use anonymous counts of which libraries visitors pick (no personal data), or a fixed list?
* Contact OverDrive before phase 5, or stay at state scale until then?
* One repository with a `crawler/` Go module, or two repositories? (Two keeps release cycles apart; one keeps the schema
  contract and tests in a single place. This document assumes two.)
