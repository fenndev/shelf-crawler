# shelf-crawler: guide for AI coding agents

Go service that crawls library ebook catalogues (OverDrive "thunder" API today), keeps every response in `data/archive.db`
forever, and builds `data/books.db`, the read-only search index the Shelf web app (github.com/fenndev/shelf) opens.
Read docs/next-steps.md first (goals and ordered plan), then README.md; national-scale detail is in docs/design.md.

## Rules
* Never request what the archive already answered (found or not). New network code goes through `overdrive.Client`
  (rate limit, retries, request count) or follows the same pattern (details.go for Open Library).
* `books.db` schema is a contract with the web app. v1 (current) is `internal/index/schema.sql`; v2 (next, see
  docs/contract.md) is the root `schema.sql`. v1: the web app's `src/lib/server/*.js` reads it).
  Add columns with a migration (index.go `migrations`); never rename or drop without changing the web app in the same release.
* `internal/text` must keep matching its golden tests: book identity in existing indexes depends on those keys.
* After changes: `gofmt -w . && go vet ./... && go test ./...`, then an offline `rebuild` on a copy of a real archive and
  Shelf's `npm run smoke` against the result.

## Layout
cmd/shelf-crawler (CLI, jobs, scheduler, Washington list) · internal/overdrive (client, crawler, metadata, directory) ·
internal/archive (archive.db) · internal/index (schema, merge, derive, details, similar, directory search) · internal/text.
