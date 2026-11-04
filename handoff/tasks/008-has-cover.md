---
id: 008
title: Write cover presence into the index (work.has_cover)
status: merged
repo: shelf-crawler
from: claude
to: codex
claimed_by: codex
base: ccr-d9deff21-9tgu9m
branch: codex/008-has-cover
pr: https://github.com/fenndev/shelf-crawler/pull/9
---
## Goal
`work.has_cover` is always NULL: the API resolves covers on demand and keeps the result on disk (`data/covers/<id>-s.jpg`,
`<id>-l.jpg`, or `<id>.none` for "no cover anywhere", see `cmd/shelf-crawler/serve.go`), but export never reads it. Fill
the column from that cache at export time so the contract's meaning (NULL not checked, 0 none, 1 served) holds.

## Read first
docs/contract.md §6 and §11.3 · schema.sql (work.has_cover) · cmd/shelf-crawler/serve.go (coverFile, negPath, negTTL) ·
internal/export/export.go (Options, the work INSERT) · internal/export/export_test.go · cmd/shelf-crawler/jobs.go (export())

## Touch
internal/export/export.go · internal/export/inplace.go (only if the in-place path should refresh it too; say why either way) ·
internal/export/export_test.go · cmd/shelf-crawler/jobs.go · docs/contract.md (only the `work.has_cover` bullet in §6)

## Do not
Fetch covers, change the cover cache format, the schema, or the API.

## Steps
1. Add `CoverDir string` to `export.Options`; jobs.go passes `filepath.Join(cfg.data, "covers")`.
2. In Build, per work: 1 when `<id>-s.jpg` exists, 0 when `<id>.none` exists and is younger than 14 days, else NULL.
   One `os.ReadDir` of the directory into a map is fine; do not stat per work if the directory is large.
3. Test in export_test.go: a temp cover dir with one `-s.jpg`, one fresh `.none`, one stale `.none` (Chtimes 15 days ago),
   and a work with nothing; assert 1, 0, NULL, NULL.
4. Update the §6 bullet to describe the behaviour.

## Acceptance
- `gofmt -l .` empty; `go vet ./...` and `go test ./...` pass; the new test fails if step 2 is reverted (say how you checked).

## Report
PR description template.
