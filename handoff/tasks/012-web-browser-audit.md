---
id: 012
title: Browser audit of the website (mobile layout, accessibility) with UI-only fixes
status: merged
repo: shelf
from: claude
to: codex
lane: self-merge        # UI files only; anything in src/lib/server or src/hooks.server.js becomes a review-lane task
claimed_by: codex
base: main
branch: codex/012-web-browser-audit
pr: https://github.com/fenndev/shelf/pull/8
depends_on: 010         # needs a published index to run against: build the small synthetic one from task 010
---
## Goal
Shelf's pages were built and tested at desktop width with a small index. Before national launch, check every page in a real
browser at phone and desktop widths, with keyboard only, and fix what is broken in the UI.

## Read first
shelf: AGENTS.md · scripts/smoke.mjs (its browser checks: PLAYWRIGHT_MODULE, CHROMIUM) · src/routes/** · src/lib/components/**
· src/app.css or global styles

## Touch
shelf: src/routes/**/*.svelte · src/lib/components/** · global CSS · scripts/smoke.mjs (new browser checks only)

## Do not
Touch src/lib/server/**, src/hooks.server.js, src/routes/**/+page.server.js or +server.js (protected: file a review-lane task
instead). No new dependencies. No redesign: fix defects, keep the look.

## Steps
1. Run the site against the small synthetic index (task 010's script, exported with shelf-crawler) and Playwright
   (Chromium is available: `require('playwright')`).
2. For every page (home, search with results and with none, book, author, series, series index, /like, saved, libraries,
   error pages 404/503) at 375×812 and 1280×800: screenshot, check no horizontal overflow, text not clipped, touch targets
   ≥ 24 px, focus visible on every interactive element, a logical tab order, every image/icon button labelled, form fields
   labelled, colour contrast ≥ 4.5:1 for text (compute from computed styles), and the dark theme (prefers-color-scheme).
3. Fix the defects you find within *Touch*. Add a browser check to scripts/smoke.mjs for each class of defect fixed, so it
   stays fixed.
4. List anything you could not fix within *Touch* in the PR and file it as a task.

## Acceptance
- `npm run build && npm run check && npm run unit` pass; `npm run smoke` with PLAYWRIGHT_MODULE set passes its browser checks.
- Before/after screenshots of each fix attached to the PR (or committed under screenshots/ if that folder is already used).

## Report
PR description template: the defect list (page, width, problem, fix), the screenshots, the task files filed.
