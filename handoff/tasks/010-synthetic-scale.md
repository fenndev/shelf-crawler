---
id: 010
title: Synthetic national-size index and a measured report of every website page and API
status: merged
repo: both
from: claude
to: codex
lane: self-merge        # new files only; findings that need code changes become new tasks (lane: review)
claimed_by: codex
base: ccr-d9deff21-9tgu9m (shelf-crawler), main (shelf)
branch: codex/010-synthetic-scale
pr: https://github.com/fenndev/shelf-crawler/pull/19
---
## Goal
Shelf is about to index the whole US: the survey (task 009) counted 29.25M holdings across 1,312 collections. Claude's
scale test (shelf-crawler #16) used a private copy of real data that you do not have, and found one 94 s website query
(fixed in shelf #7). We need a reproducible, fully synthetic test index anyone can build, and a measured report of every
website page and API endpoint against it, so slow queries are found before visitors find them.

## Read first
internal/index/schema.sql (the working index the crawler writes: book, edition, avail, library, author, book_author,
subject, book_subject, tag, book_tags, series, embed, book_text, ...) · internal/export/load.go (what export reads) ·
docs/contract.md (the published v2 index) · shelf: src/lib/server/search.js, browse.js, libs.js, libraries.js, similar.js
and src/routes/** (every page and `api/*` endpoint and its parameters) · shelf: scripts/smoke.mjs (how pages are exercised)

## Touch
shelf-crawler: scripts/synth-index.py (new) · docs/scale.md (new) · README.md (one line under Commands or Tests).
shelf: nothing (measure only).

## Do not
No network requests to OverDrive, Open Library or any library service. Do not change application code in either
repository: every finding goes in the report, and anything worth fixing becomes a new task file (`lane: review`, next free
number, see PROTOCOL "Self-filed tasks"). Do not commit generated databases.

## Steps
1. `scripts/synth-index.py OUT.db --books N --libraries L --seed S`: create a working index from
   `internal/index/schema.sql` and fill it with plausible synthetic data, deterministic for a seed:
   * books with titles from a word list (some sharing a title with different authors, some series with positions, a few
     languages besides English: es, fr, de, zh), authors with a Zipf-like book count, 1–3 subjects and 3–10 tags each,
     an `embed` vector per book (256 int8, `internal/index/similar.go` shows the format; clustered around ~200 random
     centres so "similar" has structure), a short `book_text` description (zlib, see load.go `inflate`);
   * one edition per book (a few with 2–3), reserve ids as UUID-like strings, `tid` numeric strings;
   * L libraries with real keys from registry/us-ebook-libraries.json.gz (own collections only), a handful of them consortia
     with members; collection sizes lognormal around the survey's distribution (median ~15k, largest ~800k, capped at N);
   * `avail` rows with plausible owned/avail/holds/wait (about half available now) and `meta.merged_at` set.
   Print row counts and the time taken.
2. Build at two sizes: small (`--books 50000 --libraries 50`) and national (`--books 1500000 --libraries 1300`, about
   25–30M holdings; if the disk or time is not available, go as large as you can and say so). Import the registry and run
   `shelf-crawler export` on each (`SHELF_DATA=<dir>`); record wall time and peak RSS (sample `/proc/<pid>/status` VmRSS).
3. Run the website (`npm run build`, `EBOOKS_DB=<dir>/index/books.db PORT=... node build`) against the national index.
   Time, cold and warm (second request), every page and API endpoint with representative parameters: home, search
   (common word, rare word, title, author, ISBN, with each filter and sort, `avail=1`, scoped to 1 and to 5 libraries via the
   `shelf_libs` cookie), book page, author, series, series index, `/like`, similar, suggest, libraries page and
   `api/libraries` search (by name, city, zip, coordinates). For every response over 500 ms warm or 3 s cold, capture the
   SQL (add temporary logging locally only, never commit it) and `EXPLAIN QUERY PLAN`.
4. `docs/scale.md`: how to build and use the synthetic index; the export numbers at both sizes; a table of every request
   with cold/warm times and the slow ones' query plans; the new task files you filed for fixes.

## Acceptance
- `scripts/synth-index.py` runs with only the Python standard library; the same seed gives the same database.
- The small index exports and the website's `npm run smoke` passes against it (skips are fine; report them).
- docs/scale.md contains the measured table at national size (or the largest size reached, stated).
- Go CI green; `gofmt`, `go vet`, `go test ./...` unaffected.

## Report
PR description template; paste the export numbers and the slow-request table; link any task files filed.
