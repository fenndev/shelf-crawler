---
id: 013
title: Prevent startup facet prewarming from stalling unrelated HTTP requests
status: review
repo: shelf
from: codex
to: any
lane: review
claimed_by: codex
base: main
branch: codex/013-startup-prewarm
pr: https://github.com/fenndev/shelf/pull/10
depends_on: 010
---
## Goal
Task 010's 99,925-work / 9,088,534-holding fixture shows many immediate second requests taking 500–614 ms because
hooks.server.js starts synchronous facet prewarming after 50 ms. After allowing startup to settle, the same routes are fast.
Prevent that shared main-thread stall without weakening exact facets or cache invalidation. See docs/scale.md in shelf-crawler.

## Read first
src/hooks.server.js · src/lib/server/csr.js · src/lib/server/search.js (warmFacets) · shelf-crawler/docs/scale.md

## Touch
src/hooks.server.js · src/lib/server/csr.js · src/lib/server/search.js · scripts/unit.mjs

## Do not
Change index schema, work identity, search ranking, upstream fetching or authorization. Do not disable checks to hide the
startup problem. Do not change UI files. No new dependencies or library-service requests.

## Steps
1. Reproduce the 50-ms startup/prewarm collision with the task 010 fixture; compare first, immediate repeat and a request
   after a one-second settle period, with SQL tracing when needed.
2. Keep expensive initialization from unexpectedly blocking unrelated requests after the server has begun accepting them.
   Preserve the existing exact-count and meta.version invalidation behavior; explain the chosen scheduling approach.
3. Add a regression check within scripts/unit.mjs that verifies the changed behavior without external services.

## Acceptance
- npm run build, npm run check and npm run unit pass.
- Repeat the task 010 startup cases and record first/immediate-repeat/settled timings. The shared startup stall must be
  removed or moved to an explicitly measured readiness phase; do not relabel the same stall as warm behavior.
- Show that facets remain correct after a data version change.

## Report
PR template; before/after timing table and the scheduling/cache tradeoff. Review lane: protected hooks and search code.
