Always verify changes with `make check-fast` while iterating and `make check` before committing.

## Project

`acp-connector` is a single-binary, zero-bloat Go daemon + embedded web UI (~20 MB RSS) for running OpenCode (`opencode serve`) and Antigravity ACP (`antigravity acp` / `agy acp`) side by side on low-RAM machines (8 GB Apple Silicon).

- **Go:** 1.27+ (`darwin/arm64`)
- **Database:** Pure-Go SQLite (`modernc.org/sqlite`) in WAL mode (`busy_timeout=5000`). Do not introduce CGO.
- **Wire protocols:** Read [docs/PROTOCOL.md](docs/PROTOCOL.md) before modifying any provider adapter. Do not guess OpenCode or ACP payloads.
- **Architecture & contracts:** Read [SPEC.md](SPEC.md) for package boundaries, Go interfaces, SQLite schema, and REST/SSE routes.

## Commands

```bash
make check-fast                          # fast loop: lint, staticcheck, JS typecheck, go test, web tests
make check                               # full gate: check-fast + -race + Playwright E2E + binary size check
go build -o acp-connector ./cmd/server   # build single binary with embedded web/
go test ./...                            # run all Go unit + architecture tests
go test -race ./...                      # run race detector on concurrency changes
node --test web/tests/*.test.mjs         # web UI smoke tests (zero deps)
```

## Layout

- `cmd/server/` — CLI flags, config/env loading, graceful shutdown, signal handling.
- `internal/store/` — SQLite schema, migrations, threads/messages CRUD, `synced_seq` delta handoff queries.
- `internal/provider/` — `Provider` interface, normalized `StreamEvent`, `opencode` HTTP/SSE client, generic `acp` stdio JSON-RPC client + idle reaper.
- `internal/mcp/` — Minimal HTTP MCP server (`/mcp`) exposing `delegate_task`, `cancel_task`, `task_result`, `wait_tasks`, `ask_question`, and `list_models` so ACP agents (Gemini) can fan out async OpenCode (DeepSeek) workers.
- `internal/httpapi/` — REST API, SSE multiplexer, `git worktree` helper, embedded `web/` static handler.
- `internal/mobile/` — Tailscale/LAN mobile-access manager, LAN listener, and pairing QR codes (pairing codes and tokens live in `internal/httpapi/mobile.go`).
- `internal/checkpoint/` — per-worktree file snapshots, revert and undo storage.
- `web/` — Vanilla HTML/CSS/JS embedded via `//go:embed`. Zero Node, zero Vite, zero bundlers.
- `web/tests/` — Node smoke tests only; `harness.mjs` loads `web/js/*.js` in topological order in a VM with a DOM shim, no build step.
- `e2e/` — Dev-only Playwright real-browser E2E harness + scripted mock Go server (`e2e/server/`) + JSDoc `jsconfig.json`. Never imported by `cmd/server` or embedded into the binary.

## Skills

- `.opencode/skills/go-testing/` — table tests, `t.TempDir()`, `-race`, deterministic sync.
- `.opencode/skills/sqlite-migrations/` — additive migrations, WAL/foreign keys, pure-Go driver.
- `.opencode/skills/protocol-conformance/` — wire changes gated by `docs/PROTOCOL.md`.

## Hard Rules

- **Memory budget first:** Never add Electron, Node build steps, heavy JS frameworks, or unbounded in-memory caches. Keep the Go binary under ~25 MB (`make check-binary` enforces this) and ~30 MB RSS, and the browser tab under ~60 MB.
- **No `time.Sleep` in tests:** Enforced mechanically by `internal/arch_test.go`. Use channels, `context.Context`, mock pipes, or `httptest.Server` to synchronize tests deterministically.
- **Test every fix at the right layer:** UI/SSE bug fixes and new UI features should add a Playwright regression test in `e2e/tests/`; concurrency/lifecycle fixes should add a deterministic or stateful `-race` Go test.
- **Keep protocol truth in one place:** Update `docs/PROTOCOL.md` when a live wire behavior changes; do not duplicate wire specs across code comments or `AGENTS.md`.
- **SQLite hygiene:** All schema changes are additive migrations in `internal/store/`. Never edit existing migration statements. Always enable `PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;`.
- **ACP gotchas:**
  - `antigravity acp --app-data-dir` **must be a relative path** (absolute paths fail `session/new` with `-32603`).
  - Always answer `session/request_permission` server→client requests immediately (in full-access mode, reply `{"outcome":{"outcome":"selected","optionId":"allow"}}`) or the tool hangs forever.
- **OpenCode v2 gotchas:**
  - Use `/api/*` and `GET /api/event` with HTTP Basic auth (`opencode:$OPENCODE_PASSWORD`).
  - Terminal turn signal is `session.execution.succeeded|failed|interrupted`, not `session.idle`.
  - Pass directory queries as `location[directory]=/abs/path`.
- **No secrets in git:** Never commit `.env`, API keys, tokens, or `*.db` files.

## Commits & Branches

- Conventional commits: `type(scope): summary` (e.g. `feat(acp): add idle reaper`, `fix(store): cap handoff delta`).
- Keep commits atomic and passing `go test ./...`.
