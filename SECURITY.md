# Security Policy

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for security problems.

Report privately via GitHub's Private Vulnerability Reporting:
<https://github.com/Dachacho/acp-connector/security/advisories/new>

Expected response:

- **Acknowledgement:** within 7 days.
- **Initial assessment and next steps:** within 14 days.
- **Fix or mitigation:** timeline depends on severity; you will be kept informed.

This is a personal, best-effort project, so these are targets rather than guarantees.

## Threat Model

- **Single-owner, local daemon.** `acp-connector` is designed for one person's personal machine. It is not a multi-tenant service.
- **Owner-only HTTP API.** Anyone holding the bearer token is treated as the owner and can drive every agent, thread, and file the daemon can reach.
- **Full-access agents by design.** OpenCode, Antigravity ACP, Claude ACP, and Codex run as your OS user with full access and auto-approved permissions. Any agent action has the same reach as your own shell.
- **Untrusted input carries real risk.** Pointing agents at untrusted repositories, or feeding them prompt-injected content (issues, web pages, files), can lead them to read, modify, or exfiltrate local data. Treat such runs as you would running an unknown script.

## Network & Auth Posture

- **Loopback by default.** The server binds to `127.0.0.1:7337`.
- **Image-only access.** Authenticated clients (including paired phones) can preview user-owned, single-link raster files under `~/.codex/generated_images`, `~/.gemini/{.acp-appdata,agy-appdata,antigravity-cli,antigravity}/brain`, `$TMPDIR`, `/tmp` and optional `ACP_CONNECTOR_IMAGE_ROOTS` directories. This includes temporary images from other apps. Set `ACP_CONNECTOR_DEFAULT_IMAGE_ROOTS=false` before starting the daemon to omit automatic provider and temporary folders. Explicit image roots and regular project access remain available. The daemon checks canonical paths, regular files, extensions and image headers. These extra locations do not extend `/api/file` or `/api/open`. SVG stays project-only and sandboxed.
- **Bearer token by default.** `/api/*` requires `Authorization: Bearer <token>` (query `?token=` is accepted only on `GET` SSE `/events`, `/attachments/` and `/api/image` routes where browsers cannot set custom headers). When `ACP_CONNECTOR_TOKEN` is unset on loopback, the daemon auto-generates a 256-bit token stored `0600` beside `state.db` (`--no-auth` / `ACP_CONNECTOR_NO_AUTH=1` disables auth on loopback only). Non-loopback binds refuse to start without a token of at least 16 characters. Failed bearer attempts are rate-limited per IP. `/mcp` uses a separate 256-bit per-process key.
- **Host-header validation & security headers.** Requests must carry an allowed `Host` (loopback, IP literal, configured base URL, or active Tailscale name) to block DNS rebinding. Every response sets `X-Frame-Options: DENY`, `Content-Security-Policy: frame-ancestors 'none'`, and `X-Content-Type-Options: nosniff`.
- **Cross-site write rejection.** Browser writes from other origins are refused.
- **Mobile modes.** Explicit `lan` and `tailscale` modes exist for phone access. Both are off unless you enable them. Mobile pairing uses short-lived rate-limited codes and a generated token stored in local SQLite state.

## Local State Permissions

- The state database directory, attachment directories, checkpoint directories, and fallback ACP workdir are created `0700`.
- `state.db` (`-wal`, `-shm`), `state.db.lock`, the auto-generated `token` file, and attachment files are created `0600`.

## Supported Versions

Only the latest `main` and the latest release are supported. Security fixes land on `main`. Build with the latest Go patch toolchain (the module targets Go 1.27.4+).
