---
id: 003
title: Bring docs/next-steps.md up to date with steps 3 to 5
status: review
repo: shelf-crawler
from: claude
to: codex
claimed_by: codex
base: ccr-c7b61e2f-vklavo
branch: codex/003-next-steps-doc
pr: https://github.com/fenndev/shelf-crawler/pull/4
---
## Goal
docs/next-steps.md still describes steps 3 to 7 as future work. Steps 3, 4, 5 and most of 6 are done. Update the file so a
new reader knows where things stand, without changing the plan's goals or constraints.

## Read first
docs/next-steps.md · README.md · docs/contract.md (sections 4, 5, 8, 11) · the commit messages of `git log --oneline` on
the base branch from 694a3ca to the newest (both repositories) · shelf/README.md · shelf/AGENTS.md

## Touch
docs/next-steps.md only.

## Do not
Change Goals, Constraints, or Open questions except to mark answered ones. Do not invent numbers: only use figures that
appear in commit messages, READMEs or docs/next-steps.md itself.

## Steps
1. "Where things stand": replace with the current state: crawler publishes v2 (works, holdings, consortia via /branches,
   national registry of 4,697 libraries, schema 2.1); web app reads it (no query-time dedupe, no upstream calls, per-visitor
   libraries in a cookie, 94 smoke checks passing); HTTP API; budget, request log, resumable crawls; daily schedule; no
   library limit.
2. Steps 3, 4, 5: mark done (✅) with one or two lines each and the commit ids, like steps 1 and 2.
3. Step 6 ("Measure national scale"): note the registry answers most of it (1,312 OverDrive sites with their own
   collection: 443 public, 196 consortia; 2,138 members borrowing through consortia), and what remains (ebook counts per
   collection, total distinct titles).
4. Step 7 (scale out): describe how it is now done by configuration (`CRAWL_STATES=WA`, then a few states, then `all`),
   watching `/v1/status` and `request_log`, after contacting OverDrive.
5. Keep "How to verify each step"; add the web smoke command with a crawler running.

## Acceptance
- Only docs/next-steps.md changed (`git diff --stat`).
- Every commit id cited exists (`git cat-file -t <id>` in the right repository).
- The file still has the sections Goals, Where things stand, Keep as-is, Steps, Constraints, How to verify, Open questions.

## Report
PR description template, with `git diff --stat` and the list of commit ids checked.
