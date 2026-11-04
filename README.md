# shelf-crawler

Crawls public library ebook catalogues, keeps every response it ever fetched in a permanent archive, and builds the search
index the [Shelf](https://github.com/fenndev/shelf) web app reads. One static Go binary, no C dependencies.

```
data/archive.db     everything fetched, kept forever (raw OverDrive metadata and listings, availability history, Open Library answers)
data/books.db       the search index the web app opens (rebuildable from the archive with no network)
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
shelf-crawler rebuild [--out PATH]       # books.db from the archive with no network at all
shelf-crawler remove tacoma | list | directory
shelf-crawler run                        # daemon: seed if empty, then every day at RUN_AT: update (refresh on the 1st), availability, details
```

Environment: `SHELF_DATA` (default `./data`), `EBOOKS_DB`, `SHELF_ARCHIVE`, `CRAWL_RPS` (requests per second, default 2),
`SEED_KEYS` (for `run`: comma-separated OverDrive keys, or `all` for the Washington list; default `tacoma,everett,anytime-puyallup`),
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
* **Archive** (`internal/archive`): raw responses, append-only, zlib JSON. A title or ISBN asked once is never asked again
  (including "not found"). Full crawls mark listings they no longer see as withdrawn; availability changes are kept as history.
  The format is the one the original Python pipeline wrote, so its archives (and its `enrich.jsonl`) carry over.
* **Index** (`internal/index`): merge records into works (reserve id, then ISBN-13, then language|title|author), authors,
  subjects, tags, FTS5 tables, a SymSpell-style spelling index; derive lead authors and series (same-name series by different
  authors are split); reading levels and page counts; similar-book vectors (TF-IDF + category tokens → randomized SVD →
  256 int8 per work, the format the web app's `similar.js` reads).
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

* At most 52 libraries per index (`library.id` is a bit in `book.lib_mask`). National coverage needs a holdings table
  (see docs/design.md).
* The thunder API is public but undocumented. Keep `CRAWL_RPS` low.
