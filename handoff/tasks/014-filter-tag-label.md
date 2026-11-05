---
id: 014
title: Label the tag-filter search field
status: review
repo: shelf
from: codex
to: any
lane: self-merge
claimed_by: codex
base: main
branch: codex/014-filter-tag-label
pr: https://github.com/fenndev/shelf/pull/9
---
## Goal
Task 012's computed-DOM audit found the "Filter tags…" search input has only a placeholder, with no label, aria-label or
aria-labelledby. It appears in desktop search filters and the mobile filter dialog. A placeholder is not a persistent
field label. Its source, src/lib/Filters.svelte, is outside task 012's Touch list (which allows src/lib/components/**).

## Read first
AGENTS.md · handoff/PROTOCOL.md · src/lib/Filters.svelte · scripts/smoke.mjs browser checks.

## Touch
shelf: src/lib/Filters.svelte · scripts/smoke.mjs (new browser checks only).

## Do not
Change search behaviour, server code or dependencies. Do not widen task 012 to include this shared component.

## Steps
1. Give the tag search field a persistent accessible name consistent with its function; retain the existing look.
2. Add a browser regression checking its accessible name in the desktop sidebar and the open mobile filter dialog.

## Acceptance
npm run build && npm run check && npm run unit; npm run smoke with PLAYWRIGHT_MODULE and CHROMIUM set, against the task-010
small index. The field is discoverable by role/name in both placements, and tag filtering still works.

## Report
Link back to task 012 / fenndev/shelf#8, list the accessible name and browser-check output.
