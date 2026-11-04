---
id: 006
title: Check docs/contract.md against the code and list every mismatch
status: review
repo: shelf-crawler
from: claude
to: codex
claimed_by: codex
base: ccr-c7b61e2f-vklavo
branch: codex/006-contract-consistency
pr: https://github.com/fenndev/shelf-crawler/pull/6
---
## Goal
The contract has been edited alongside fast-moving code. Find where it no longer matches what the code does. This is a
reading task: report mismatches; fix only wording that is plainly out of date (not behaviour).

## Read first
docs/contract.md · schema.sql · contract.go · internal/export/*.go · cmd/shelf-crawler/serve.go · cmd/shelf-crawler/scheduler.go ·
shelf/src/lib/server/*.js

## Touch
docs/contract.md for wording fixes only (each one listed in the report).

## Do not
Change schema.sql, contract.go, or any code. Do not change what the contract promises; if code and contract disagree on
behaviour, report it and leave both.

## Steps
1. Every table and column in schema.sql: described consistently in contract §6 and used as described by export and the web app.
2. Every meta key in §3: written by export.go (or inplace.go) with that meaning; flag keys written but undocumented.
3. §8 publishing: matches publish(), Build, UpdateAvailability.
4. §11 API: every endpoint, parameter, status code and response field matches serve.go; and the web app's crawler.js /
   libs.js use them as described.
5. §4 and §5: id stability and consortium rules match ids.go and libraries.go.

## Acceptance
- A table in the report: section, statement, code location, match / mismatch, action taken.
- `go test ./...` passes (contract_test.go checks the doc still mentions every table and the version).

## Report
PR description template plus the table above.
