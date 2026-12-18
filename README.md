<p align="center"><img src="web/icon.svg" width="72" alt="ramen bowl logo"></p>

# ramen

**electron ate my 8 gb mac. so i made ramen.**

one go binary that runs claude code, codex, gemini and opencode side by side in your browser, on the subscriptions you already pay for. no electron, no account, no telemetry.

<img src="site/hero.jpg" width="100%" alt="ramen on a laptop: codex delegated a read-only price check to claude code and the subagent shows done. next to it, the same thread on a phone, with claude's findings and a reply being typed.">

**[try the demo in your browser →](https://dachacho.github.io/ramen/demo/)** the real ui replaying a recording. nothing to install.

| | |
| --- | --- |
| binary | 13.9 MB |
| memory, idle | ~15 MB |
| memory, after opening 20 threads five times each | ~23 MB |

measured on an m-series mac, the ramen process only. the agent CLIs it drives use their own memory either way, ramen just doesn't add a browser engine on top.

next to the electron agent app i used before, same mac, both idle with my real threads open: about 645 MB for it, about 71 MB for ramen plus its browser tab (agent CLIs left out on both sides).

## a quick look

real recordings at 1x.

**switch agents mid-thread.** pick any model from any CLI you're logged into. the thread comes along.

<img src="site/loops/switch.webp" width="100%" alt="opening the agent picker mid-thread, searching codex and picking it; the composer shows the thread handed off to codex">

**codex hands claude a task.** claude code runs it as a subagent, and the answer lands back in the thread.

<img src="site/loops/delegate.webp" width="100%" alt="asking codex to delegate a price check to claude code; the subagent runs, finishes, and its findings open beside the thread">

**same thread, on your phone.** over tailscale or your wifi.

<img src="site/loops/phone.webp" width="300" alt="the same thread on a phone, typing a reply">

## what you get

- **every agent you pay for, one window.** claude code (`claude-agent-acp`), codex (`codex`), gemini through antigravity (`agy`) and opencode. each one runs on its own CLI login, so it's your sub, not ours.
- **switch agents mid-thread,** or have one hand a task to another. the conversation comes along.
- **checkpoints every turn,** with revert and undo, for every agent.
- **git worktree per thread** if you want one, plus a diff drawer and commit, push, PR and merge buttons.
- **prompt queue.** keep typing while a turn runs, reorder, steer, or send one now.
- **your phone.** pair over tailscale (encrypted) or your LAN with a QR code.
- **usage meters** for your subs, when the agent reports them.

## how it stays small

go, a pure-go sqlite, and a vanilla js ui baked into the binary. no node build, no framework, no bundled chromium: the browser you already have open is the ui.

## install

macOS or linux, arm64 or x86_64:

```bash
curl -fsSL https://raw.githubusercontent.com/Dachacho/ramen/main/install.sh | sh
```

it downloads the release for your machine, checks it against the release's `SHA256SUMS`, and puts `ramen` in `~/.local/bin`. no sudo. set `RAMEN_INSTALL_DIR` to put it somewhere else, or `RAMEN_VERSION=v0.1.0` to pin a version.

with go 1.27.5+ instead:

```bash
go install github.com/Dachacho/ramen/cmd/ramen@latest
```

then run `ramen` and click the link it prints. that link signs your browser in, so there's nothing to paste. the token lives next to the database, and ramen prints the link again on every start.

## hook up your agents

install whichever you use, sign in with its own CLI, and ramen finds it on the next start.

- **claude code:** `npm i -g @agentclientprotocol/claude-agent-acp` (needs node 22+), then `claude-agent-acp --cli auth login --claudeai`.
- **codex:** install the codex CLI and `codex login` with your chatgpt account. ramen also finds the one inside the macOS chatgpt app.
- **gemini / antigravity:** put `agy` on your PATH.
- **opencode:** ramen talks to `opencode serve` on `127.0.0.1:4096`, and starts one for you if nothing's there.

**your logins stay yours.** ramen only starts the official CLIs. it never reads their credential files or tokens.

**agents run with full access.** they edit files and run commands in the folder you point a thread at, without asking first. that's how i use them, so it's the default. point threads at repos you'd let an agent touch, use a worktree per thread if you want a sandbox, and lean on the per-turn checkpoints to revert. claude's mode can be turned down with `CLAUDE_ACP_MODE` (for example `acceptEdits` or `default`); codex and gemini always run with full access in v0.1.

## configuration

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

Per-agent overrides:

- `CLAUDE_ACP_MODE` sets the Claude adapter's permission mode (default `bypassPermissions`).
- `CODEX_BIN` picks the codex binary; by default ramen uses the newer of `codex` on PATH and the macOS ChatGPT app's copy.
- Antigravity is found as `agy` on PATH or under `~/.t3/tools/antigravity-acp/`; `--acp-bin` overrides both.
- Set `OPENCODE_PASSWORD` to use an existing password-protected `opencode serve`.

Prefer environment variables for `--token` and `--opencode-password`; command-line secret flags are visible to local users via `ps` and in shell history.

## linked images

Click a chat image link to preview it. Escape closes the viewer. The daemon streams local files on demand. Remote images load directly in your browser.

Outside projects, preview access includes Codex generated images, Gemini and Antigravity brain folders, the system temporary directory and `/tmp`. You can add folders with `RAMEN_IMAGE_ROOTS` before startup. Paired clients share this access. Only user-owned PNG, JPEG, GIF and WebP files with matching headers and a single hard link qualify outside projects. Local previews have a 20 MiB file limit. These four formats and project BMP files also have a 12,582,912 pixel limit. These checks do not cap total browser memory, especially for animations and remote images.

## mobile access

Enable **Mobile access** in the web UI, or start with `--mobile tailscale` / `--mobile lan` (or `RAMEN_MOBILE`). Tailscale mode serves through `tailscale serve` at an HTTPS URL; LAN mode serves HTTP on the private LAN IP. Pair a phone with the QR code or pair code; paired devices get a generated token stored in SQLite, and "Sign out all" rotates it (direct loopback only, and unavailable when a fixed `--token` is configured).

**LAN mode is unencrypted: use it only on a network you trust. Tailscale mode is encrypted.**

## upgrading from acp-connector

ramen was called acp-connector. Upgrading needs nothing: an existing `~/.local/share/acp-connector` data folder and worktree cache keep being used where they are, `ACP_CONNECTOR_*` variables still work when the matching `RAMEN_*` one is unset, and the web UI moves its saved token, drafts and settings over on first load.

## development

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

## license

MIT, see [LICENSE](LICENSE).
