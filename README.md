# shelf-crawler

Crawls public library ebook catalogues, keeps every response it ever fetched in a permanent archive, and builds the search
index the [Shelf](https://github.com/fenndev/shelf) web app reads. One static Go binary, no C dependencies.

```
data/archive.db     everything fetched, kept forever (raw OverDrive metadata and listings, availability history, Open Library answers)
data/books.db       the working index: crawls merge into it incrementally (v1 schema; the web app reads it until it moves to v2)
data/index/books.db the published v2 index (docs/contract.md): a symlink to the newest data/index/books-<time>.db
data/similar_model.gob, data/directory.json, data/crawl.lock
```

## Commands

```bash
go build -o shelf-crawler ./cmd/shelf-crawler      # Go 1.26+

shelf-crawler seed [--dry-run]           # add + crawl every library in the built-in Washington list that isn't indexed yet
shelf-crawler add --key tacoma           # or: add "Multnomah County Library" [--pick N]
shelf-crawler find "sno isle"            # search Libby's library directory by name
shelf-crawler update --all               # titles added since the last crawl (addedDate filter): ~2 requests a week for Tacoma
shelf-crawler availability --all         # copies / holds / wait for every known title (bulk endpoint, 250 titles per request)
shelf-crawler refresh --all              # full re-crawl: also finds withdrawn titles (Tacoma ~280 requests, KCLS ~11k)
shelf-crawler details                    # reading levels (OverDrive) + page counts (Open Library), never asked twice
shelf-crawler similar                    # refit the similar-books model on every work
shelf-crawler rebuild [--out PATH]       # books.db from the archive with no network at all, then export
shelf-crawler export                     # publish the v2 index from books.db + the archive (no network, ~1 min for Washington)
shelf-crawler consortia [--apply]        # consortium members vs their shared collection (one request each); --apply crawls
                                         # members with titles of their own and stops crawling members without
shelf-crawler remove tacoma | list | directory
shelf-crawler run                        # daemon: seed if empty, then every day at RUN_AT: update (refresh on the 1st), availability, details, export
```

Environment: `SHELF_DATA` (default `./data`), `EBOOKS_DB`, `SHELF_INDEX` (default `$SHELF_DATA/index/books.db`), `SHELF_ARCHIVE`, `CRAWL_RPS` (requests per second, default 2),
`SEED_KEYS` (for `run`: comma-separated OverDrive keys, or `all` for the Washington list; default `tacoma,everett,anytime`),
`MEMBER_CHECK_DAYS` (how often `run` re-checks consortium members, default 7),
`RUN_AT` (daily time, default `03:30`, container local time; set `TZ`). One job runs at a time (`data/crawl.lock`).

## Docker

```bash
docker build -t shelf-crawler .
docker run -d -v shelf-data:/data -e SEED_KEYS=tacoma,everett shelf-crawler          # runs `run`
docker run --rm -v shelf-data:/data shelf-crawler availability --all                # one-off job
```
The web app mounts the same volume (it reads `books.db`, writes `covers/`). See the Shelf README for a Compose file with both.

## How it works

* **Crawl** (`internal/overdrive`): OverDrive's public "thunder" API serves at most 200 pages × 100 items per query, so larger
  catalogues are split by facet: at each level the cheapest of maturity / language / BISAC / subject to page, judged from the
  counts on the first page (then sort orders as a last resort). Measured: Tacoma 27.6k ebooks, 278 requests; Yakima Valley
  32.1k, 900 requests (2,701 with the fixed BISAC-first order the Python pipeline used), both 100% coverage. Every request goes through one
  client: a fixed gap between requests, retries with backoff, extra backoff on 401/403/429, a request count per crawl.
* **Consortia**: a consortium's shared collection is crawled once, under its own key (`anytime`). A member (`anytime-puyallup`)
  shows that collection plus any Advantage titles it bought for its own patrons, so it is crawled only when its ebook count
  is higher than the consortium's. `add` applies this to any member key (adding the consortium first), and `consortia`
  re-checks every member weekly (from `run`), keeping each comparison in the archive (`member_check`).
  The consortium's member libraries come from its `/branches` list (no keys of their own) and get library rows under it,
  so visitors can pick their own library; the list is re-checked weekly and changes are logged.
* **Archive** (`internal/archive`): raw responses, append-only, zlib JSON. A title or ISBN asked once is never asked again
  (including "not found"). Full crawls mark listings they no longer see as withdrawn; availability changes are kept as history.
  The format is the one the original Python pipeline wrote, so its archives (and its `enrich.jsonl`) carry over.
* **Index** (`internal/index`): merge records into works (reserve id, then ISBN-13, then language|title|author), authors,
  subjects, tags, FTS5 tables, a SymSpell-style spelling index; derive lead authors and series (same-name series by different
  authors are split); reading levels and page counts; similar-book vectors (TF-IDF + category tokens → randomized SVD →
  256 int8 per work, the format the web app's `similar.js` reads).
* **Export** (`internal/export`, `internal/match`): the v2 index the contract describes. Books from the working index are
  grouped into works with the web app's same-work rules (ported literally, pinned by golden tests generated from its
  `util.js`), given stable public ids (kept in the archive, seeded from the v1 book ids so existing links work), turned into
  holdings per library, placed in consortia (from each library's archived `/libraries/<key>` record), and given precomputed
  similar-book lists (the web app's ranking; an inverted-file index keeps it fast for large languages). Written to a new file,
  then published by swapping a symlink.
* **Normalisation** (`internal/text`): titles, authors, ISBNs, HTML, series keys. Golden tests generated from the Python
  pipeline pin the exact behaviour, because book identity in existing indexes depends on it.

## Tests

```bash
go test ./...
```
The port was checked against the Python pipeline it replaces: an offline rebuild from the same archive gives identical rows in
every index table (books, editions, ISBNs, availability, authors, subjects, tags, series, search vocabulary, spelling index,
descriptions, library directory) and identical search results; similar-book neighbours keep the same quality (77% top-20 overlap,
identical same-series and same-author shares). Shelf's smoke tests pass on the Go-built index.

## Limits

* The working index still holds at most 52 libraries (`library.id` is a bit in `book.lib_mask`). The v2 index has no such
  limit; lifting it from the working index is part of moving the web app to v2 (docs/next-steps.md).
* The thunder API is public but undocumented. Keep `CRAWL_RPS` low.
