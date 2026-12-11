---
name: Protocol Conformance
description: Use when modifying internal/provider/opencode.go or acp.go; Not for UI or HTTP routes.
---

# Protocol Conformance

`docs/PROTOCOL.md` is the single source of truth. It records live-observed behavior; do not guess payloads, event names, or auth from upstream docs or memory. Update it in the same change when wire behavior changes.

## Before editing

1. Read the relevant section of `docs/PROTOCOL.md`.
2. Re-probe the live binary if the shape is not covered, and add the captured payload to the doc.
3. Keep normalization in `internal/provider`; leave transport details out of `internal/httpapi`.

## OpenCode v2 checklist (`opencode.go`)

- All `/api/*` calls and `GET /api/event` use HTTP Basic with username `opencode` and `$OPENCODE_PASSWORD`.
- Terminal turn signal is `session.execution.succeeded|failed|interrupted`, never `session.idle`.
- Directory filters use `location[directory]=/abs/path` (deepObject), not `directory=`.
- Prompt is fire-and-forget; completion comes from SSE, reconciled via `GET /api/session/{id}/message`.
- Dispatch SSE on the JSON `type`; there is no `event:` field. Filter on `data.sessionID` and track `durable.seq`.
- Bodies are strict (`additionalProperties:false`); omit unknown fields. Model switch returns an empty 200 body.
- Accumulate text per `assistantMessageID` + `ordinal`; timestamps are epoch milliseconds.

## ACP v1.5.27 checklist (`acp.go`)

- `antigravity acp --app-data-dir` must be relative; absolute fails `session/new` with `-32603`.
- Transport is NDJSON over stdio; use a line scanner with a large max token size and mutex-guarded writes.
- Answer every server→client `session/request_permission` immediately (full access: `{"outcome":{"outcome":"selected","optionId":"allow"}}`), echoing the raw id.
- Accept camelCase and snake_case capability aliases; emit camelCase.
- `session/cancel` is a notification; the pending `session/prompt` resolves with `stopReason:"cancelled"`.
- Handle `session/update` kinds (`agent_message_chunk`, `agent_thought_chunk`, `tool_call`, `tool_call_update`); tool args use PascalCase.
- Serialize turns per session; shut down by closing stdin, then SIGTERM, then SIGKILL.

## Verify

```bash
go test ./internal/provider/
go test -race ./...
go vet ./...
```

Add a regression test for every captured gotcha, and update `docs/PROTOCOL.md` with the adapter change.
