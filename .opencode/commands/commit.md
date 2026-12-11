---
description: Create a conventional commit from staged changes
---

Create one atomic conventional commit for the staged changes.

## Staged state

!`git status --short`

!`git diff --cached`

## Rules

- Subject: `type(scope): summary` — `feat`, `fix`, `refactor`, `test`, `docs`, `chore`.
- Scope is the package or area: `store`, `provider`, `httpapi`, `mcp`, `web`, `cmd`.
- Imperative, lowercase summary, no trailing period; keep it under 72 characters.
- Body explains *why*, not a restatement of the diff.
- One logical change per commit. Do not stage unrelated files.
- Run `go test ./...` and `go vet ./...` before committing; never commit with a failing suite.
- Do not commit `.env`, API keys, tokens, or `*.db` files.

If nothing is staged, report that instead of creating an empty commit.
