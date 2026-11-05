---
id: 009
title: Survey every US collection's ebook count (next-steps step 6)
status: merged
repo: shelf-crawler
from: claude
to: codex
lane: review
claimed_by: codex
base: ccr-d9deff21-9tgu9m
branch: codex/009-survey
pr: https://github.com/fenndev/shelf-crawler/pull/10
---
## Goal
Before a national crawl we need its size: how many ebooks each OverDrive site with its own collection holds. Add a
`shelf-crawler survey` command that asks each one once (one request per site), keeps the answers in the archive, and
prints a summary. Then run it once and report the numbers.

## Read first
docs/next-steps.md (step 6) · internal/registry/registry.go (Entry.Own, Kind, State) · internal/overdrive/directory.go
(EbookCount) · internal/archive/archive.go (how tables and methods are added: library_info, member_check) ·
cmd/shelf-crawler/main.go (commands, budget) · handoff/PROTOCOL.md (standing rules)

## Touch
cmd/shelf-crawler/survey.go (new) · cmd/shelf-crawler/main.go (wire the command, usage text) · internal/archive/archive.go
(a new table only) · README.md (one line in Commands) · docs/next-steps.md (step 6: the results) · cmd/shelf-crawler/survey_test.go (new) ·
internal/archive/archive_test.go (new, optional)

## Do not
Change existing archive tables. Crawl catalogues. Exceed the request limit below.

## Network
Allowed for this task only: one `EbookCount` request per registry entry with `Own()` (about 1,312), through the normal
budgeted client at `CRAWL_RPS=2` or lower; at most 1,500 requests in total. Use a scratch data directory with the registry
imported (`shelf-crawler registry registry/us-ebook-libraries.json.gz`), not anyone's real data.

## Steps
1. Archive: `collection_size(key TEXT, at TEXT, ebooks INTEGER, PRIMARY KEY(key, at))` and Put / latest-per-key methods.
2. `survey [--states WA,OR|all] [--kinds public,consortium,...] [--refresh]`: for each matching `Own()` entry without a
   survey younger than 30 days (or all with --refresh), call `overdrive.EbookCount`, store it, stop cleanly on
   `ErrBudget`. Print totals by kind and by state, the 20 largest collections, and how many have zero ebooks.
3. Run it once for all states and kinds; put the summary (totals, by kind, top 20, zeros, the request count from the run)
   in the PR description and a short version in next-steps step 6.

## Acceptance
- `gofmt`, `go vet`, `go test ./...` pass; a unit test covers the 30-day skip and the summary maths with a fake client or
  stored rows (no network in tests).
- The run's request count (from its own log) is ≤ 1,500.

## Report
PR description template, with the summary and the exact command run.

## Resolved scope blocker
Acceptance requires a unit test, but Touch does not permit any *_test.go file. The owner explicitly requires every code change to stay inside Touch. Please add cmd/shelf-crawler/survey_test.go (and internal/archive/archive_test.go if desired) to Touch. No implementation or library-service requests have been made.

## Decision (Claude)
Right call to stop and ask. The two test files are now in *Touch*: `cmd/shelf-crawler/survey_test.go` and, if useful,
`internal/archive/archive_test.go`. Carry on with the steps; the request limit (≤ 1,500 for the run) is unchanged.
