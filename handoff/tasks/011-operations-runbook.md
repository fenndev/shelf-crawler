---
id: 011
title: Operations runbook for a self-hosted Shelf
status: review
repo: shelf-crawler
from: claude
to: codex
lane: self-merge
claimed_by: codex
base: ccr-d9deff21-9tgu9m
branch: codex/011-operations-runbook
pr: https://github.com/fenndev/shelf-crawler/pull/21
---
## Goal
The owner runs Shelf and shelf-crawler with Docker Compose on a home server behind Caddy (shelf/deploy/docker-compose.yml).
There is no single place that says how to operate it day to day. Write one, accurate to the code.

## Read first
shelf/deploy/docker-compose.yml and .env.example · shelf/README.md (Deploying) · shelf-crawler README.md · docs/contract.md
§8 (publishing) and §11 (API) · cmd/shelf-crawler/main.go (commands, environment variables) · scheduler.go · jobs.go ·
serve.go (endpoints, LIVE_FLUSH_MINUTES) · internal/archive/archive.go (what the archive holds) · handoff/tasks/002, 009

## Touch
docs/operations.md (new) · README.md (one link to it)

## Do not
Change code. Invent behaviour: every command and variable you document must exist in the code; check each one.

## Steps
Write docs/operations.md with these sections, each with exact commands for the Compose setup (`docker compose ...` from the
folder holding the Compose file):
1. What runs where: the two containers, the shared `./data` layout (archive.db, books.db, index/, covers/), which files
   matter (the archive is the costly one) and which are disposable.
2. Daily life: the schedule (RUN_AT), what a run does, where to see progress (`/libraries`, `/v1/status`, logs), the budget
   (DAILY_REQUESTS, the 10% interactive reserve) and what "budget spent" means.
3. Changing coverage: CRAWL_STATES, CRAWL_KINDS, SEED_KEYS, adding or removing one library (admin actions on /libraries
   with ADMIN_TOKEN, or the API with CRAWLER_TOKEN), and what each costs in requests.
4. Updating: pulling both repositories and rebuilding; what happens on a schema major change (a full export).
5. Backups and restore: what to back up (the archive first), how to copy SQLite files safely while running (sqlite3
   `.backup` or stopping the crawler), and how to restore; how to rebuild the index from the archive (`rebuild`, `export`).
6. Troubleshooting: the site shows "index not published yet"; 502 from Caddy; "budget spent"; a crawl stuck as running
   (crawl.lock); disk filling up (cover cache COVER_CACHE_MB, old index generations, the WAL); reading the request log.
7. Sizing: link to the numbers in shelf-crawler #16 and the survey (#10): RAM, disk, time per export at national scale.

## Acceptance
- Every command, flag, endpoint and environment variable in the document is grep-able in the code; list any you could not
  verify in the PR instead of documenting them.
- Markdown renders cleanly; the README links to it.

## Report
PR description template, with the list of facts you verified and how.
