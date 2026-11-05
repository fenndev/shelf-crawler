# Shelf ⇄ shelf-crawler contract (index schema `2.2`, crawler API `v1`)

Status: Nov 2026. The crawler writes it (`shelf-crawler export`, `internal/export`), Shelf reads it read-only, and
`shelf-crawler serve` (also part of `run`) provides the HTTP API (§11).

There are two interfaces between the repositories, and nothing else:

1. **The index file** (`books.db`, SQLite). shelf-crawler is its only writer; the web app opens it read-only. The table
   layout is [`schema.sql`](../schema.sql) at the root of this repository (embedded in Go as `shelfcrawler.SchemaV2`, with
   `contract_test.go` checking that it applies cleanly, that this document mentions every table, and that the query
   patterns in §9 are index lookups).
2. **The crawler HTTP API** (`shelf-crawler serve`, §11): live availability, covers, status and admin actions.

The web app never talks to OverDrive, Open Library or any other upstream, never writes to the index, and never decides
whether two records are the same book. Everything that needs judgement or the network happens in the crawler.

## 1. Why v2

v1 (`internal/index/schema.sql`) stores library membership as bitmasks (`book.lib_mask`, `avail_mask`), so an index holds at
most 52 libraries; national scale needs thousands. v1 also leaves work matching unfinished: the web app re-clusters editions
at query time (`sameWork`, `sameAuthorish`, `clusterWorks`, `foldLanguages`, `sameTitleLoose` in `src/lib/server`), embeds
similar-book vectors and scans them per request, fetches covers and live availability from upstream, and runs its own schema
migrations (`cover`, `library.held`, `job`). v2 moves all of that into the crawler and replaces masks with a `holding` table.

## 2. Versioning

* `meta.schema_version` is `MAJOR.MINOR` (this document: `2.2`; 2.1 added `library.city`, `zip`, `lat`, `lon`; 2.2 added the Open Library ratings on
  `work`: `ol_key`, `rating`, `rating_n`, `want_to_read`). The crawler also sets `PRAGMA user_version` to the major.
* **Minor** bump: additive only. New tables, new nullable or defaulted columns, new indexes, new `meta` keys, new values in
  open-ended enums (`library.kind`, `tag.type`). Readers must ignore what they don't know, so they must name their columns
  (no `SELECT *` whose result is passed through blindly).
* **Major** bump: anything else. Removing or renaming a table or column, changing a column's meaning or units, changing an
  id's stability rule.
* The web app **refuses to serve from an index whose major version it doesn't know** (missing `schema_version` means v1). It
  keeps serving the index it already has open, or shows a maintenance page if it has none, and logs the version it found.
* The crawler refuses to update an existing index in place when its major differs from its own; it rebuilds instead.
* A major change ships as: crawler able to write both majors (`rebuild --schema N`), web app release that reads the new one,
  then the crawler switches. Old indexes stay readable by the old web app until then.

## 3. `meta`

`meta(k, v)`. Required keys are always present; optional keys may be missing.

| key | required | meaning |
|---|---|---|
| `schema_version` | yes | `2.2` |
| `built_at` | yes | ISO time this file was created by a full build. Changes only when a new file is published (§8) |
| `version` | yes | opaque string, changes on **every** write (full or incremental). The web app's cache key for everything it derives from the index (facet CSR, memoised queries, library list). Replaces v1's `version` + `embed_version` |
| `archive_hwm` | yes | newest listing or availability observation in the archive when this file was built (a full build copies availability from the working index, so values the API wrote to the archive only after the last availability pass are not in it yet); in-place updates leave it as it is |
| `generator` | yes | `shelf-crawler <version or git revision>` |
| `similar_k` | yes | intended length of each `similar` list (§6) |
| `n_works`, `n_libraries` | yes | counts, for status displays: works, and libraries with `indexed = 1` (not all library rows) |
| `source_merged_at` | yes | the working index's `merged_at` this file was built from; when the working index has merged since, the next publish is a full build |
| `availability_at` | no | when availability was last refreshed in place |
| `directory_at` | no | when the library directory was last refreshed |
| `details_at`, `similar_at` | no | when reading levels / page counts and the similar lists were last computed |

## 4. Identity and stability

* **`work.id` is stable and is the public book id** (`/book/<id>`, saved lists in visitors' browsers, cover URLs).
  - The crawler keeps the id state in the archive, in two new tables (existing archive tables are untouched): `work_anchor`
    records, once and for ever, the *anchor edition* each id was created for (a reserve id), and `work_rid` records which id
    each edition belonged to at the last build. `rebuild` reproduces the same ids from the archive alone, whatever ids the
    working index happens to assign (`internal/export/ids.go`, tested in `ids_test.go` and `export_test.go`).
  - **Merge**: when matching improves and two works become one, the lower id survives and the other is listed in
    `work_alias(old_id, work_id)`. The web app answers a request for `old_id` with a permanent redirect.
  - **Split**: the id stays with the part that contains its anchor edition; the other part gets a new id (and keeps it).
  - **Anchor edition withdrawn**, other editions still held: the id stays with the work holding most of its editions.
  - **Withdrawn everywhere**: the work leaves `work` and gets a `work_alias` row with `work_id` NULL ("no longer in any
    library"). If a library adds it back, it returns under the same id.
  - Ids are never reused.
  - **First v2 build**: ids are seeded from the v1 `books.db` (v1 `edition.rid → book_id`), so today's `/book/<id>` links keep
    working. A v2 work containing several v1 books keeps the lowest of their ids; the rest become aliases.
* **`library.slug` is stable forever** (cookie, URLs, API `?lib=`). Libraries already indexed keep the slug they had in
  the v1 index (v1 cut slugs at 30 characters). Others get the source key lowercased with runs of other characters replaced
  by `-`; consortium members with no key of their own (from `/branches` or the registry) get `<consortium key>-<member
  name>`. A collision gets `-2`, `-3`…. The crawler records every slug it gives out (archive table `library_slug`), so a
  library keeps its slug through renames and list changes, and a slug is never given to another library, even after its
  library leaves the index. **`library.id` is stable only within one file**: never store it outside the index.
* `edition.id`, `author.id`, `series.id`, `subject.id`, `tag.id`, `format.id`, `term.id` are stable only within one file.
  `author.id` and `series.id` appear in URLs today (`/author/<id>`, `/series/<id>`); the crawler keeps them stable across
  incremental updates and makes a best effort across rebuilds (assigned in a deterministic order), but the web app should
  tolerate a missing id with a "not found" page rather than an error. (Making them strictly stable can be a minor bump later.)

## 5. Libraries and consortia

`library` lists **every** library a visitor can pick, crawled or not; v1's `library_directory` is folded in. `indexed = 1`
means its own collection is in this file.

Consortia (WA Anytime, etc.) are modelled as OverDrive models them: the consortium is a row with `kind = 'consortium'` that
owns the shared collection; each member has `parent_id` pointing at it, and its own `holding` rows are only its **Advantage**
titles (copies bought for that member's patrons). Members are never expanded into copies of the parent's holdings; at national
scale that would multiply the largest table many times over.

**The collections a visitor can borrow from** = the libraries they picked, plus every ancestor of each:

```sql
WITH RECURSIVE mine(id) AS (
  SELECT id FROM library WHERE slug IN (SELECT value FROM json_each(?))   -- the visitor's slugs
  UNION SELECT l.parent_id FROM library l JOIN mine ON l.id = mine.id WHERE l.parent_id IS NOT NULL)
SELECT id FROM mine;
```

How the crawler finds consortia: OverDrive's `/libraries/<key>` record (archived once per library, table `library_info`)
lists `accounts`. Libraries sharing a `websiteId` share a collection; the key whose accounts are exactly `[-1]` is the
consortium itself (e.g. `anytime`), and keys flagged as consortium in the same website are its members (e.g.
`anytime-puyallup`, accounts `[-1, 98]`, 98 being its Advantage account). Directory entries that were never fetched are
placed by the directory's `websiteId`. When both a member and its consortium are crawled, the member's rows that the
consortium also holds are dropped (they are the shared collection); when only a member is crawled, its rows stay as they
are, so index the consortium's own key to give every member the shared collection. The crawler does this itself: adding a
member key adds its consortium first, and a member is crawled only while its ebook count is higher than the consortium's
(it has Advantage titles of its own). `shelf-crawler consortia` re-checks every member weekly and records each comparison
(archive table `member_check`).

Member libraries: OverDrive publishes a consortium's members as `/libraries/<key>/branches` (names and websites, no keys;
81 for Washington Anytime), and the Libby directory does not list member keys at all. Each branch becomes a `library` row
with `parent_id` = the consortium, `key` = `<consortium key>#<branchId>`, slug `<consortium key>-<branch name>` (e.g.
`anytime-bellingham-public-library`), so a visitor can pick their own library and borrow the shared collection. The list is
re-fetched at each weekly check and joins and departures are logged. A member's own key (`anytime-puyallup`), needed to see
its Advantage titles, is known only when someone adds it or the directory lists it; such keys are compared as above.

The web app follows at most five levels of parents (real chains have one), and computes this set once per request (it is a handful of ids) and uses it everywhere below as `:libs`. When it shows
which library holds a book, a holding at an ancestor is shown under the visitor's own library name ("via WA Anytime"). A library
with `indexed = 0` and no indexed ancestor holds nothing yet; the picker should say so rather than hide it.

`library.kind`: `public`, `consortium`, `school`, `academic`, `special`, `unknown` (open-ended; Step 6 classifies the directory).

## 6. Tables

All columns are documented inline in `schema.sql`; this section gives the rules that don't fit there.

* `work`: one search card. "Same work" = same language, same normalised title, same series position / volume / issue,
  compatible subtitle, agreeing author (spelling variants merged only when first names agree); the former web app
  `util.js` rules are ported to `internal/match`, with golden tests. Display fields come from the representative edition
  (`edition_id`): of the work's edition groups in the working index, the one held by the most libraries (then the most
  popular, then the oldest), and within it the edition held by the most libraries (then one with an ISBN). An ISBN, page
  count or reading level missing there is taken from another edition of the work. `family_id` groups the same title by the
  same author across languages ("Dune" in three languages); `twin_of` marks omnibus or near-identical twins that series pages
  hide; `bundle` flags box sets and bilingual doubles so the single book wins as a card.
* Ratings (2.2): `work.rating`, `rating_n`, `want_to_read` and `ol_key` come from Open Library's answers about the work's
  ISBNs (already fetched for page counts and kept in the archive, so they cost no extra requests); the answer with the most
  ratings wins. They are Open Library's own readers' ratings: sparse, and NULL when it has none. Readers should show a
  rating only with its count (and treat a handful of ratings as weak), and must cope with an index older than 2.2 that
  lacks the columns.
* `work_alias`: retired ids (§4).
* `edition`: one per source title (OverDrive reserve id `rid`; `tid` is the title id used in Libby links).
* `isbn`: every ISBN-13 seen on any edition, for ISBN search.
* `work_text`: description, zlib-compressed plain text (as v1 `book_text`).
* `holding`: one row per (work, collection that owns it). If a collection owns several editions, the row describes the most
  borrowable (always available, else most copies free now, else most owned), `editions` counts them and `fmts` is the union of
  their formats. `owned`/`avail`/`holds`/`wait` are as of `avail_at`; NULL means never observed. These are the *crawled*
  values; live values come from the API (§11.2).
* `similar`: the final neighbour list for each work, best first, with a short `why` ("Same series · Fantasy"), already deduplicated (no other edition or language of the
  work itself; at most 3 per author or series) and restricted to the work's language. It is **not** filtered by library: the
  reader keeps the neighbours that `:libs` hold and takes the first N. Length is `meta.similar_k` (default 60; a work may have
  fewer). v1's `embed` table is gone; vectors and the model stay inside the crawler. The ranking is the web app's
  `similar.js` (dense neighbours, series and author siblings, the popular books of the seed's BISAC shelf, reciprocal-rank
  fusion); on the Tacoma + Everett test data the precomputed lists share 95% of their top 10 and top 30 with what the web
  app computed at query time.
* `author` (canonical person; `name` is the most common spelling), `author_name` (other spellings, merged), `work_author`,
  `series`, `subject` + `work_subject` (broad genres), `tag` + `work_tag` (finer labels, `tag.type` open-ended), `format`
  (`id` is the bit in `fmt_mask` / `fmts`).
* Text search, same as v1 with `book` renamed: `fts_book`, `fts_tri` (+ `fts_tri_v` vocabulary) and `fts_desc` have
  rowid = `work.id`; `fts_book` indexes the representative edition, with the other editions' titles, subtitles and authors
  added to `extra`. `fts_author` has rowid = `author.id`, one row holding every spelling; `term` + `spell` are the
  spelling-correction vocabulary.
* `work.has_cover` is a snapshot of the crawler's cover cache at full export: 1 when `<id>-s.jpg` exists,
  0 for a `.none` marker younger than 14 days, otherwise NULL. A cached thumbnail takes precedence over a negative marker.
  Availability-only publication leaves this snapshot unchanged; the next full export refreshes it. The web app proxies
  `/v1/covers` and never resolves covers itself.
* `meta`: §3.

## 7. Rules for the web app

* Open the file read-only (`new Database(path, { readonly: true, fileMustExist: true })`, `PRAGMA query_only = 1`). The
  directory holding it must still be writable by the web app's user, because SQLite readers of a WAL database need the
  `-shm` file; mount the data volume read-write and rely on read-only mode, not on file permissions.
* On open and on every swap, check `meta.schema_version` (§2).
* Cache derived data on `meta.version`; check it cheaply per request (`PRAGMA data_version` first, as `db.js fresh()` does now).
* Re-open when `realpath(EBOOKS_DB)` changes (§8). Close the old handle once in-flight requests finish.
* Do not: re-check work identity, compute similarity, fetch from upstream, write any table, create tables or run migrations.
  Admin actions (add a library, refresh) go to the crawler API (§11.4).
* The crawler API is optional at runtime: if it is down, pages render from the index (availability "as of" `avail_at`),
  covers fall back to the generated cover, and admin actions report the crawler as unavailable.

## 8. Publishing

* **Full builds** (`rebuild`, monthly `refresh`, first build, major changes) write a new file `books-<built_at>.db` next to the
  current one, finish it completely (indexes, `ANALYZE`, `PRAGMA optimize`, WAL checkpoint), then atomically replace the
  symlink `books.db → books-<built_at>.db` (create a temporary symlink, `rename` it over). SQLite resolves symlinks, so `-wal`
  and `-shm` files belong to the real file and never mix between generations. Old files are deleted after a grace period
  (default 1 hour) once no reader should hold them.
* **Publishing** (the end of the daily schedule and of every admin job): when the working index has merged books or
  details since the published file was built (`meta.source_merged_at`), or the file has another schema major, a full
  build writes a new generation. Otherwise availability is refreshed **in place** in the current file: holdings' copies,
  holds and wait times from the working index, in one WAL transaction that sets a new `meta.version`. New works never
  appear in place. `shelf-crawler export` always does a full build. At Washington scale a full build takes about two minutes.
* **Similar lists** are recomputed in full at least every `SIMILAR_FULL_DAYS` (default 7). In between, a full build copies
  the previous generation's list of every work whose inputs (vector, authors, series, subjects, title words) are unchanged
  and whose neighbours all still exist, and computes the rest; `meta.similar_at` is the last full recompute. Popularity
  changes reach the lists at the next full recompute.
* **Live answers**: when a book page asks for live availability (section 11.2), the crawler keeps OverDrive's answers and
  writes them into the current file every `LIVE_FLUSH_MINUTES` (default 15), in one transaction that recomputes only the
  holdings of the works concerned (same best-edition rule) and sets a new `meta.version`; `holding.avail_at` becomes the
  time of the answer. Batched so the web app's caches, dropped on every write, are not dropped on every page view.
* Generation files are named to the microsecond and never reused; the crawl lock means one export at a time.
* Readers therefore see either a whole new file (new `built_at`) or a consistent in-place change (new `version`); never a
  half-built index.

## 9. Query patterns

`:libs` is the id set from §5 (bind as JSON and use `IN (SELECT value FROM json_each(:libs))`). `contract_test.go` checks
that these use the indexes named.

| need | query (sketch) | index |
|---|---|---|
| filter "at my libraries" | `w.id IN (SELECT work_id FROM holding WHERE lib_id IN :libs)` | `holding_lib` |
| filter "available now" | `… FROM holding WHERE lib_id IN :libs AND (always = 1 OR avail > 0)` | `holding_now` |
| card / book page: who has it | `SELECT h.*, e.tid FROM holding h JOIN edition e ON e.id = h.edition_id WHERE h.work_id = ?` (cards: `work_id IN (page ids)`) | PK |
| library facet counts | `SELECT lib_id, count(*) FROM holding WHERE lib_id IN :libs AND work_id IN (result ids) GROUP BY lib_id` | `holding_lib` |
| language / format / genre / tag facets | as v1 (CSR over `work`, `work_subject`, `work_tag`), restricted to the result set | |
| similar to X | `SELECT neighbour_id FROM similar WHERE work_id = ? ORDER BY rank`, keep those held in `:libs`, take N | PK |
| other languages | `SELECT id, lang FROM work WHERE family_id = ? AND id != ?` | `work_family` |
| series page | `SELECT … FROM work WHERE series_id = ? AND twin_of IS NULL ORDER BY series_pos` | `work_series_id` |
| author page | `SELECT … FROM work WHERE author_id = ?` (or via `work_author` for co-authors) | `work_author_id` |
| old link | `SELECT work_id FROM work_alias WHERE old_id = ?` | PK |

If fewer than N similar neighbours survive the library filter (small libraries), the web app may top up with same-series,
then same-author, then popular same-genre works held in `:libs`, which are all plain index queries. Search results need no
dedupe pass: one row of `work` is one card. Browsing lists show one card per `family_id` when the page wants languages folded
(pick the family member whose `id = family_id` if it is in the result, else the first).

## 10. v1 → v2 mapping (for Step 3)

| v1 | v2 |
|---|---|
| `book` | `work` (`wk`, `rid`, `tid`, `cov` dropped: use `edition` via `work.edition_id`; covers come from the API) |
| `book.lib_mask`, `avail_mask`, table `avail` | `holding` |
| `book.n_libs`, `fmt_mask`, `pop`, `st`, `sa`, display columns | same names on `work` |
| `book_text`, `book_author`, `book_subject`, `book_tags` | `work_text`, `work_author`, `work_subject`, `work_tag` |
| `edition(rid, book_id, tid, isbn)` | `edition` (with its own id, language, title, formats) |
| `isbn(isbn, book_id)` | `isbn(isbn, work_id)` |
| `library` (`id` = bit, `held`, `is_consortium`, `status`, `note`, `n_titles`) | `library` (`kind`, `parent_id`, `state`, `indexed`, `n_works`; `held` gone: "my cards" is per visitor, in the cookie; job status comes from the API) |
| `library_directory` | rows of `library` with `indexed = 0` |
| `embed` | `similar` |
| `cover` (written by the web app) | crawler-side; `work.has_cover` + `/v1/covers` |
| `job` (written by the Python worker) | crawler-side; `/v1/status` |
| `meta.version`, `embed_version` | `meta.version` |

## 11. Crawler HTTP API v1

`shelf-crawler run` serves it next to its schedule and `shelf-crawler serve` serves it alone; it listens on `SERVE_ADDR`
(default `:8080`); the web app finds it at `SHELF_CRAWLER_URL` (default
`http://127.0.0.1:8080`; Compose sets `http://shelf-crawler:8080` explicitly). It is meant for a private network
(localhost or the Docker network), not the internet.

General rules:
* JSON in and out (UTF-8), except covers. Times are ISO-8601 UTC. Paths are versioned (`/v1/…`); a breaking change gets
  `/v2/…` while `/v1` keeps working until the web app has moved.
* Errors: HTTP status plus `{"error": {"code": "unknown_library", "message": "…"}}`. Codes: `bad_request`, `unknown_library`,
  `not_found`, `unauthorized`, `busy` (a conflicting job is running), `unavailable`.
* Read endpoints need no credentials. Admin endpoints need `Authorization: Bearer <CRAWLER_TOKEN>`; with `CRAWLER_TOKEN` unset
  they are disabled (`unauthorized`).
* Every upstream request the API causes goes through `overdrive.Client` and counts against the daily budget (Step 5). When the
  budget is spent, endpoints answer from the archive and say so (`stale`); they never pass a 429 on to the web app.

### 11.1 `GET /v1/status`

```json
{
  "generator": "shelf-crawler 05cd9d5f6a1b", "uptime_s": 3600,
  "index": {"schema_version": "2.1", "built_at": "…", "version": "…", "n_works": "84903", "n_libraries": "3", "archive_hwm": "…"},
  "budget": {"day": "2026-11-04", "cap": 100000, "used": 1234, "by_host": {"thunder.api.overdrive.com": 1200, "img1.od-cdn.com": 34}},
  "coverage": {"libraries_known": 3523, "libraries_indexed": 3, "holdings": 113067,
               "avail_fresh_24h": 0.62, "avail_fresh_7d": 0.98},
  "crawls": [{"lib": "tacoma", "kind": "update", "started": "…", "finished": "…", "ok": true, "requests": 2, "seen": 102}],
  "jobs": [{"id": 17, "kind": "add", "lib": "everett", "status": "running", "message": null,
            "created": "…", "started": "…", "finished": null}],
  "current": "availability"
}
```
`current` names the scheduled job running now ("" when idle). `crawls` is the latest 20 crawl log entries; `jobs` the latest 12 (replaces the web app's reads of table `job`). Messages are written
for people; they never contain stack traces or paths.

### 11.2 `GET /v1/availability?lib=<slug>&titles=<rid>,<rid>,…`

Live copies and holds for up to 100 editions at one library.

* `lib`: a library slug. Pass the collection that holds the title (the `holding.lib_id` row's slug, which may be the
  consortium). Whether asking a member's key also returns the consortium's copies is to be verified against the API in Step 4;
  until then, the web app asks the holding's own library.
* `titles`: OverDrive reserve ids (`edition.rid`).
* Values come from a cache of about 5 minutes per (library, title); misses are fetched in one bulk request to OverDrive.
  Every fetched value is written to the archive's availability tables at once (so one visitor's lookup serves everyone and
  history is kept). They reach `holding` when that library's next availability pass has run and been published (the
  published index is built from the working index, which the API does not write to).

```json
{
  "lib": "tacoma",
  "items": [
    {"title": "6bd5b4a6-…", "owned": 3, "available": 0, "holds": 7, "waitDays": 28, "always": false, "holdable": true,
     "at": "2026-11-04T17:02:11Z", "stale": false},
    {"title": "0f00…", "error": "not_held"}
  ]
}
```
`stale: true` means the value is older than the cache window (budget spent or upstream failing). `error` per item:
`not_held` (this library has no such title in the archive), `upstream` (OverDrive failed and nothing is archived).
Responses carry `Cache-Control: private, max-age=60`.

### 11.3 `GET /v1/covers/<work_id>-<size>.jpg`

`size` is `s` (200 px wide, cards) or `l` (400 px wide, book page), the sizes the web app renders today. A `.webp` suffix is
accepted too (old URLs); the answer is JPEG either way (Go's standard library has no WebP encoder, and browsers go by the
`Content-Type`).
* `200` with `image/jpeg`, an `ETag` and `Cache-Control: public, max-age=2592000`; honours `If-None-Match` with `304`.
* `404` `not_found` when the work has no cover anywhere, no such work, or the cover is still being fetched after 7 seconds
  (`Cache-Control: no-store` then): the web app renders its generated cover, as now.
* The crawler resolves each cover once (OverDrive CDN, then Open Library by ISBN with `?default=false`, at most ~40 a
  minute), keeps the renders in `data/covers/` (disposable, capped by `COVER_CACHE_MB`, default 2048, least recently used
  evicted hourly), and remembers "no cover anywhere" for 14 days. Network errors are not remembered. The web app proxies
  these, keeping its `/covers/<id>.webp` URLs; it does no image work and makes no upstream request itself.

### 11.4 Admin

| method and path | effect |
|---|---|
| `POST /v1/libraries` `{"key": "everett"}` | verify the key against the directory, add the library, queue its first crawl; `202` with the job |
| `POST /v1/libraries/<slug>/refresh` | queue a full re-crawl; `202`, or `409 busy` if a job for it is running |
| `POST /v1/libraries/<slug>/update` | queue an incremental crawl and availability pass |
| `DELETE /v1/libraries/<slug>` | stop indexing it (archive data is kept) |
| `GET /v1/jobs` | the latest 100 admin jobs |

Library search ("sno isle", a zip code) needs no endpoint: every US library is a row of `library` in the index. Each admin
job runs under the same lock as the schedule and ends with a publish (a new generation, or an in-place availability refresh
when no books changed), which the web app picks up by itself.

The web app keeps its own admin gate (`ADMIN_TOKEN`, sessions) in front of its pages and calls these with `CRAWLER_TOKEN`.

### 11.5 Reserved

`/v1/patron/…` is reserved for borrowing and holds (Step 8: card + PIN sign-in through OverDrive's Circulation API, tokens
in a separate app database, not in `books.db`). `/v1/ratings/…` is reserved for Step 9.

## 12. Known limitations inherited from the web app's rules

The same-work rules are a port of the web app's (`internal/match`, pinned by golden tests generated from `util.js`) with
these deliberate changes; the golden test allows exactly them and fails on any other difference:
* identical titles whose subtitles both name something and share no word are two works ("Libby Loves Science: Mix and
  Measure" / "…: States of Matter"), and so are identical titles whose subtitles number different volumes or grades
  ("Century: Book 1" / "Book 2", "Summer Before Grade 2" / "Grade K"), unless a subtitle reads as an edition blurb ("A
  Penguin Enriched eBook Classic", "Revised and Expanded Edition with Over 175 Recipes");
* CJK volume markers (上 / 中 / 下, alone in brackets or as the last word) and Roman numerals in brackets ("Rome (II)")
  are read as volume numbers;
* common English nicknames match their formal first name when the surname matches (Fanny / Frances Burney, Tom / Thomas).
On the Tacoma, Everett and Anytime data these split about 200 pairs of distinct books (workbooks by grade, volumes, two
different books sharing a title) and keep edition pairs together. Still open:
* "Title" merges with "Title: other-work subtitle" (the web app's issue F2): a one-sided subtitle cannot be told from an
  edition's ("Frankenstein" / "Frankenstein: Or, the Modern Prometheus"), so it stays merged;
* a volume number on one side only ("Dune" / "Dune: Book 1 of the Dune Chronicles") stays merged for the same reason.
Series twins are grouped by series, language and author before they are compared.

## 13. Decisions for the owner

These don't block Step 2, but change details if answered differently:
* `similar_k = 60` (about 12 M rows, ~150 MB, for Washington's ~200k works; about 1–2 GB at a few million works nationally).
  Shorter lists save space but leave small libraries with fewer neighbours before the top-up in §9.
* Availability API asks one library per call (OverDrive's bulk endpoint is per library). A book page held by five of the
  visitor's libraries makes five calls; fine at this scale, revisit if it isn't.
* "My cards" (v1 `library.held`) becomes a per-visitor cookie setting rather than one owner-wide flag.
