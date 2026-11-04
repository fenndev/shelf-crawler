---
id: 005
title: Unit tests for the web app's library logic (cookie, consortia, library search)
status: merged
repo: shelf
from: claude
to: codex
claimed_by: codex
base: ccr-c7b61e2f-vklavo
branch: codex/005-web-unit-tests
pr: https://github.com/fenndev/shelf/pull/3
---
## Goal
`src/lib/server/libraries.js` decides which collections a visitor can borrow from and how libraries are found. It is only
covered end to end by the smoke tests, which need a crawled index. Add fast unit tests with a tiny fixture index.

## Read first
src/lib/server/libraries.js · src/lib/server/db.js · shelf-crawler/schema.sql (the index layout) · shelf-crawler
internal/export/export_test.go (a fixture with a consortium, a member and branches, for ideas)

## Touch
scripts/unit.mjs (new) · package.json (add `"unit": "node scripts/unit.mjs"` and run it from `test`)

## Do not
Change src/. Do not require a crawler or the network.

## Steps
1. In scripts/unit.mjs, create a temporary SQLite file with better-sqlite3, apply shelf-crawler's schema.sql (read it from
   `../shelf-crawler/schema.sql` if present, else embed a copy of only the tables you need: meta, library, holding, work),
   and insert: a consortium (indexed), two members (parent_id = consortium; one with lat/lon and zip 98626), an independent
   library (indexed), and three works held at different libraries. Set meta.schema_version to '2.1'.
2. Set `process.env.EBOOKS_DB` to it before importing libraries.js; run inside `requestStore.run({ mine: [...] }, fn)`.
3. Test: `parseCookie` (keeps valid slugs, drops junk, caps at 20); `ancestry` of a member is [member, consortium];
   `collections([member])` includes the consortium id; `mineSlugs` ignores unknown slugs; `chipsFor` marks a member as
   able to lend a work held only by its consortium, with `avail` from the holding; `findLibraries` by name, by zip
   (nearest first, miles reported), by coordinates, and an empty result for nonsense; libraries that can lend come first.
4. Use node:assert; print one line per check and a summary; exit 1 on failure.

## Acceptance
- `npm run unit` passes and prints at least 10 checks.
- `npm run check` still passes; `npm test` runs unit, check and smoke in that order.

## Report
PR description template, with the full `npm run unit` output.
