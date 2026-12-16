# ramen

Single-binary, zero-bloat Go daemon with an embedded vanilla web UI for running multiple coding agents side by side on low-RAM machines. It drives OpenCode, Antigravity ACP, Claude Code, and Codex CLI from one workspace, with mid-thread provider switching, parallel subagent delegation, checkpoints, and mobile access.

## Features

- **Multiple providers:** OpenCode (`opencode serve`, including OpenCode Go models such as DeepSeek), Antigravity ACP (`antigravity acp` / `agy acp`, including Gemini), Claude Code (`claude-agent-acp`), and Codex CLI (`codex login`).
- **Mid-thread switching:** change provider/model without losing conversation context; unseen history is passed as a bounded `<context_handoff>` block.
- **Subagent delegation:** built-in MCP endpoint (`/mcp`) exposes `delegate_task`, `cancel_task`, `task_result`, `wait_tasks`, `ask_question`, and `list_models`; per-thread keys are derived from a per-process secret, completed tasks wake the parent, and persisted subagent cards carry provider and model.
- **Prompt queue:** queue prompts while a turn streams, steer or reorder them, send one now, or edit/remove items; queued prompts survive restarts paused.
- **Git and checkpoints:** isolated Git worktrees, diff drawer, commit message suggestions, commit/push/PR/merge actions, plus per-turn file checkpoints with revert and undo.
- **UI extras:** image attachments (up to 4 per message), interactive `ask_question` modal, subscription quota/usage meters, thread search, and persisted preferences.
- **Mobile access:** pair a phone via Tailscale (encrypted) or LAN (unencrypted HTTP) using a QR code or pair code.

## Requirements

- Go 1.27.5+ (the module target); CGO is not required.
- Optional provider CLIs: `opencode`, Antigravity ACP (`agy`), `claude-agent-acp`, and/or Codex CLI.
- Node.js is only needed for web tests, the JS typecheck, and Playwright E2E, plus the optional Claude Code adapter (`claude-agent-acp` requires Node ≥ 22); the embedded UI has no build step.

## Build and run

```bash
make build
./ramen
```

Open <http://127.0.0.1:7337>. On loopback, the first run generates a 256-bit API token and stores it `0600` beside the database as `token`; the log prints its path. Paste that token into the web UI when prompted. Set `RAMEN_TOKEN` (or `--token`) to use a fixed token, or `--no-auth` to disable auth on loopback only.

### Upgrading from acp-connector

ramen was called acp-connector. Upgrading needs nothing: an existing `~/.local/share/acp-connector` data folder and worktree cache keep being used where they are, `ACP_CONNECTOR_*` variables still work when the matching `RAMEN_*` one is unset, and the web UI moves its saved token, drafts and settings over on first load.

### Provider setup

- **OpenCode:** by default the daemon expects OpenCode at `http://127.0.0.1:4096`. If it is unreachable and `--auto-opencode` is true (default), the daemon spawns `opencode serve --hostname 127.0.0.1 --port <port>` with a generated password. Set `OPENCODE_PASSWORD` when using an existing password-protected server.
- **Antigravity ACP:** install `agy` on PATH or Antigravity ACP under `~/.t3/tools/antigravity-acp/`; override with `--acp-bin` / `ACP_BIN`.
- **Claude Code:** run `npm i -g @agentclientprotocol/claude-agent-acp`, then sign in with `claude-agent-acp --cli auth login --claudeai` (or `--console`). `--claude-bin off` disables it; `CLAUDE_ACP_MODE` overrides the default `bypassPermissions` mode.
- **Codex:** install Codex CLI and run `codex login` (choose ChatGPT). The daemon picks the newer of `codex` on PATH and the macOS ChatGPT app bundle; override with `CODEX_BIN`.

## Configuration

| Flag | Environment | Default | Description |
| --- | --- | --- | --- |
| `--addr` | `RAMEN_ADDR` | `127.0.0.1:7337` | Listen address. Non-loopback addresses require an explicit token of at least 16 characters. |
| `--db` | `RAMEN_DB` | `~/.local/share/ramen/state.db` | SQLite database path. An existing pre-rename `~/.local/share/acp-connector/state.db` keeps being used. |
| — | `RAMEN_DEFAULT_IMAGE_ROOTS` | `true` | Set to `false` to omit automatic provider and temporary image folders. Project, thread and explicitly configured folders remain available. |
| — | `RAMEN_IMAGE_ROOTS` | empty | Extra image-only folders. Use existing absolute paths separated by `:`, e.g. `"$HOME/Downloads:$HOME/Pictures/Exports"`. |
| `--opencode-url` | `OPENCODE_URL` | `http://127.0.0.1:4096` | OpenCode server URL. |
| `--opencode-password` | `OPENCODE_PASSWORD` | empty | OpenCode Basic Auth password. |
| `--auto-opencode` | `RAMEN_AUTO_OPENCODE` | `true` | Spawn `opencode serve` when OpenCode is unreachable. |
| `--acp-bin` | `ACP_BIN` | auto-detected | Antigravity/`agy` binary. |
| `--acp-idle-timeout` | — | `10m` | Kill idle ACP child process; also applies to the Claude adapter. |
| `--claude-bin` | `CLAUDE_ACP_BIN` | auto-detected | `claude-agent-acp` binary; `off` disables the provider. |
| `--token` | `RAMEN_TOKEN` | auto-generated on loopback | Bearer token for `/api/*`. |
| `--no-auth` | `RAMEN_NO_AUTH` | `false` | Disable API authentication on loopback only. |
| `--mobile` | `RAMEN_MOBILE` | `off` | Mobile access at startup: `off`, `tailscale`, or `lan`. Restores the saved mode when neither flag nor env is set. |

Prefer environment variables for `--token` and `--opencode-password`; command-line secret flags are visible to local users via `ps` and in shell history.

## Linked images

Click a chat image link to preview it. Escape closes the viewer. The daemon streams local files on demand. Remote images load directly in your browser.

Outside projects, preview access includes Codex generated images, Gemini and Antigravity brain folders, the system temporary directory and `/tmp`. You can add folders with `RAMEN_IMAGE_ROOTS` before startup. Paired clients share this access. Only user-owned PNG, JPEG, GIF and WebP files with matching headers and a single hard link qualify outside projects. Local previews have a 20 MiB file limit. These four formats and project BMP files also have a 12,582,912 pixel limit. These checks do not cap total browser memory, especially for animations and remote images.

## Mobile access

Enable **Mobile access** in the web UI, or start with `--mobile tailscale` / `--mobile lan` (or `RAMEN_MOBILE`). Tailscale mode serves through `tailscale serve` at an HTTPS URL; LAN mode serves HTTP on the private LAN IP. Pair a phone with the QR code or pair code; paired devices get a generated token stored in SQLite, and "Sign out all" rotates it (direct loopback only, and unavailable when a fixed `--token` is configured).

**LAN mode is unencrypted: use it only on a network you trust. Tailscale mode is encrypted.**

## Development

```bash
make build           # CGO_ENABLED=0 binary with embedded web/
make check-fast      # gofmt, go mod tidy -diff, go vet, staticcheck, JS typecheck, Go tests, web tests
make check           # check-fast + -race + Playwright E2E + binary size check
make test-go         # go test ./...
make test-web        # node --test web/tests/*.test.mjs
make test-e2e        # Playwright E2E
make race            # go test -race ./...
make check-binary    # build and enforce the 25 MiB binary limit
make bench           # benchmarks across ./internal/...
make bench-history   # SQLite history read benchmark
```

Install E2E/typecheck dependencies once before `make check-fast` or `make check`:

```bash
npm --prefix e2e ci
npx --prefix e2e playwright install chromium
```

See [SPEC.md](SPEC.md) for architecture and API contracts, [docs/PROTOCOL.md](docs/PROTOCOL.md) for provider wire behavior, [DESIGN.md](DESIGN.md) for the UI design, and [SECURITY.md](SECURITY.md) for the threat model.
