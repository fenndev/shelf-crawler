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
* `internal/match` is a literal port of the web app's rules; change a rule on purpose, then regenerate its golden file
  (`internal/match/testdata/gen.mjs`) from the web app or update the expected answers, and say why in the commit.
* Public work ids live in the archive (`work_anchor`, `work_rid`). Never delete or renumber them.
* After changes: `gofmt -w . && go vet ./... && go test ./...`, then an offline `rebuild` on a copy of a real archive and
  Shelf's `npm run smoke` against the result.

## Layout
cmd/shelf-crawler (CLI, jobs, scheduler, Washington list) · internal/overdrive (client, crawler, metadata, directory) ·
internal/archive (archive.db) · internal/index (working index: schema, merge, derive, details, similar, directory search) ·
internal/export (v2 index: works, ids, holdings, consortia, similar lists, publish) · internal/match (same-work rules, golden
tests from the web app's util.js) · internal/text. Root: schema.sql + contract_test.go (the v2 contract).

## Delegated tasks (Codex and other agents)
Small, well-specified tasks are queued in `handoff/tasks/` (both repositories share this queue). Before starting one, read
`handoff/PROTOCOL.md`: claim the task, work on its own branch, stay inside its *Touch* list, run its *Acceptance* commands,
and open one pull request per task (draft while working) into the base branch; the owner merges. If something needs a
decision, mark the task `blocked` instead of guessing.
