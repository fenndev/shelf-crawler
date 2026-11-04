---
id: 001
title: Stop a crawl at the first budget refusal instead of skipping pages
status: review
repo: shelf-crawler
from: claude
to: codex
claimed_by: codex
base: ccr-c7b61e2f-vklavo
branch: codex/001-budget-stops-crawl
pr: https://github.com/fenndev/shelf-crawler/pull/2
---
## Goal
When the daily request budget is spent, `overdrive.Client` returns an error wrapping `overdrive.ErrBudget`. In
`Crawler.pages` (internal/overdrive/crawl.go, around line 120) every failed page is treated as "one bad page: skip it",
so a budget refusal is logged once per remaining page (dozens of identical "daily request budget spent" lines) and the
crawl keeps looping. A budget refusal must end the crawl at once, quietly, with the error returned to the caller (the job
layer already logs it once and the page cache lets the next run resume).

## Read first
internal/overdrive/overdrive.go (Client, ErrBudget, Recorder) · internal/overdrive/crawl.go · internal/overdrive/crawl_test.go

## Touch
internal/overdrive/crawl.go · internal/overdrive/crawl_test.go

## Do not
Change Client, the budget, the page cache, or how other errors are handled (a real bad page is still skipped, up to 25).

## Steps
1. In `Crawler.pages`, return immediately when `errors.Is(err, ErrBudget)` (as for a cancelled context), without logging
   or counting it as a failed page. Check the other places in crawl.go that loop over requests (facet splitting, sort-order
   paging) for the same pattern and treat ErrBudget the same way.
2. Add a test: a Client whose `Rec` is a fake Recorder that refuses every request (`Allow` returns
   `fmt.Errorf("%w", ErrBudget)`), a Crawler on it, and `Full(ctx)` must return an error for which
   `errors.Is(err, ErrBudget)` is true, after zero HTTP requests (use an `httptest.Server` that fails the test if hit, and
   point the client at it if needed; if `Thunder` is a const, make the test not depend on the network at all because Allow
   refuses before any request).
3. `gofmt -w . && go vet ./... && go test ./...`

## Acceptance
- `go test ./internal/overdrive/ -run Budget -v` passes and shows the new test.
- `gofmt -l .` prints nothing; `go vet ./...` and `go test ./...` pass.

## Report
The PR description template from handoff/PROTOCOL.md, including the diff summary of crawl.go and the test output.
