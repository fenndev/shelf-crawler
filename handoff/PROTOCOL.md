# Handoff protocol: Claude ⇄ Codex

A file-based queue for small, well-specified tasks that one agent hands another. Both repositories (`fenndev/shelf`,
`fenndev/shelf-crawler`) use this one queue, kept here in shelf-crawler. Nothing here is a live channel: an agent picks a
task up when its owner runs it.

## Files

```
handoff/PROTOCOL.md                this file
handoff/tasks/NNN-short-name.md    one task each (written by the delegating agent)
handoff/results/NNN-short-name.md  one report each (written by the agent that did it)
```

## A task file

```markdown
---
id: 007
title: Imperative one-line summary
status: open            # open | claimed | done | blocked | accepted | rejected
repo: shelf-crawler     # or shelf, or both
from: claude
to: codex
claimed_by:             # set when claimed
base: ccr-c7b61e2f-vklavo
branch: codex/007-short-name
---
## Goal         what and why, in a few sentences
## Read first   files to read before starting
## Touch        files the task may change (anything else is out of scope)
## Do not       hard limits for this task (on top of the standing rules below)
## Steps        numbered, concrete
## Acceptance   exact commands that must pass, and observable results
## Report       what the result file must contain
```

## Lifecycle

1. **Claim**: set `status: claimed` and `claimed_by`, commit that change alone on the task branch
   (`git checkout -b codex/NNN-short-name origin/<base>`).
2. **Work**: only in the files listed under *Touch*. Small commits with clear messages.
3. **Report**: write `handoff/results/NNN-short-name.md` (template below), set the task to `done` (or `blocked`, saying
   why), push the branch. Do not open a pull request unless the owner asks.
4. **Review**: the delegating agent reads the report and the diff, re-runs *Acceptance*, then merges into the base branch
   and sets `accepted`, or writes what to change under a new `## Review` heading and sets `rejected`.

## A result file

```markdown
---
id: 007
status: done            # or blocked
branch: codex/007-short-name
commits: abc1234, def5678
---
## Summary        what changed, in a few lines
## Files          every file touched
## Acceptance     each command from the task, with the last lines of its output
## Notes          anything surprising, decisions taken, follow-ups (never silently widen the scope)
```

## Standing rules (every task)

* Read the repository's `AGENTS.md` first and follow it.
* Never change: `schema.sql`, `docs/contract.md` (unless the task says so), `internal/match` rules or their golden files,
  `internal/text` or its golden files, the archive's existing tables, public work ids.
* Never make network requests to OverDrive, Open Library or any library service (no crawls), unless the task says so and
  gives a request limit.
* Never commit data (`data/`, `*.db`), secrets, or generated build output.
* Go: `gofmt -w . && go vet ./... && go test ./...` must pass. Web: `npm run build && npm run check` must pass.
* If a step is unclear or would need a decision, stop and report `blocked` with the question; do not guess.
* Commit messages end with a line naming the agent (e.g. `Agent: codex`).
