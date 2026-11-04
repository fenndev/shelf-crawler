---
id: 002
title: Verify both Docker images build and the Compose file is valid; add the crawler's .dockerignore
status: open
repo: both
from: claude
to: codex
lane: self-merge
claimed_by:
base: ccr-d9deff21-9tgu9m
branch: codex/002-docker-verify
pr:
---
## Goal
The images were written without a Docker daemon to test them. Build both, check the Compose example parses, and fix only
what stops them from building or starting.

## Read first
shelf-crawler/Dockerfile · shelf/Dockerfile · shelf/.dockerignore · shelf/deploy/docker-compose.yml · shelf/deploy/.env.example

## Touch
shelf-crawler/.dockerignore (new) · shelf-crawler/Dockerfile · shelf/Dockerfile · shelf/.dockerignore ·
shelf/deploy/docker-compose.yml (fixes only; keep every setting and comment)

## Do not
Run the crawler against OverDrive (no `run`, `add`, `seed`). Do not change application code.

## Steps
1. Add shelf-crawler/.dockerignore excluding `data`, `.git`, `*.db`, `shelf-crawler` (the built binary) and editor
   files; keep `registry/` (the Dockerfile copies it).
2. Clone both repositories side by side on the base branch. `docker build -t shelf-crawler:test shelf-crawler` and
   `docker build -t shelf:test shelf`.
3. `docker run --rm shelf-crawler:test list` with an empty volume (expect an empty list, no crash) and
   `docker run --rm shelf-crawler:test registry /registry/us-ebook-libraries.json.gz` (expect "4697 libraries imported").
4. `docker run --rm -e EBOOKS_DB=/nope shelf:test node -e "console.log('ok')"` and start the web image without an
   index: the home page must answer 503 with the "No index" message, not crash (`docker run -d -p 4173:4173 shelf:test`,
   `curl -s -o /dev/null -w '%{http_code}' localhost:4173/`).
5. From shelf/deploy: `cp .env.example .env`, fill two random tokens, `docker compose config` must succeed (create the
   external network first if needed: `docker network create caddy_proxy`).

## Acceptance
- Both `docker build` commands succeed; image sizes noted.
- Step 3 and 4 outputs as described.
- `docker compose config` exits 0.

## Report
PR description template, with each command's last lines of output and the image sizes. If Docker is not available, mark the task
`blocked` and say so in the draft PR.
