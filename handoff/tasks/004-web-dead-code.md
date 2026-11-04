---
id: 004
title: Remove dead code left in the web app after the move to v2
status: review
repo: shelf
from: claude
to: codex
claimed_by: codex
base: ccr-c7b61e2f-vklavo
branch: codex/004-web-dead-code
pr: https://github.com/fenndev/shelf/pull/2
---
## Goal
The v2 move left unused exports and helpers in shelf/src/lib/server. Remove what nothing imports, without changing behaviour.

## Read first
shelf/AGENTS.md · src/lib/server/*.js · src/hooks.server.js · src/routes (grep for imports)

## Touch
src/lib/server/*.js, src/hooks.server.js, src/lib/client.js

## Do not
Change any function's behaviour, the API responses, or any .svelte file's markup. Do not remove `titleKey` (browse.js uses it)
or anything a route imports.

## Steps
1. Candidates (verify each with grep across src/ and scripts/ before deleting): `warmSimilar` and `similarInfo` in
   similar.js; `require_inflate`/`inflate` export and the `zlib` import in search.js (libs.js has its own `inflate`);
   `looksLikeIsbn` in util.js; `cards` re-export at the bottom of libs.js; `shortName` duplicates; anything in client.js
   no component imports (`scopeText`, `langLabel`, `params` are used: keep them).
2. Remove the dead ones; fix imports.
3. `npm run build && npm run check`.

## Acceptance
- `npm run build` and `npm run check` pass (check prints "ok — N files checked" with no warnings).
- `git diff --stat` touches only the files listed above; no .svelte files.
- For every removed name, `grep -rn "<name>" src scripts` returns nothing.

## Report
PR description template, with the list of removed names and the grep evidence.
