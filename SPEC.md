# ramen v0.1 Specification

Goal: Ship a self-hosting, single-binary Go daemon (~20 MB RSS) + embedded vanilla web UI that replaces T3 Code for daily Gemini 4 Neon (`antigravity acp`) + DeepSeek V4.1 Flash (`opencode serve`) development, including inline mid-thread provider switching and Gemini → parallel DeepSeek subagent delegation.

All wire-protocol details are defined in [docs/PROTOCOL.md](docs/PROTOCOL.md).

---

## 1. Runtime & CLI (`cmd/ramen/main.go`)

Flags / environment variables (with sensible defaults):
- Every `RAMEN_*` variable also accepts its pre-rename `ACP_CONNECTOR_*` name when the `RAMEN_*` one is unset.
- `--addr` / `RAMEN_ADDR` (default `127.0.0.1:7337`)
- `--db` / `RAMEN_DB` (default `~/.local/share/ramen/state.db`; when only a pre-rename `~/.local/share/acp-connector/state.db` exists, that one is used)
- `--opencode-url` / `OPENCODE_URL` (default `http://127.0.0.1:4096`)
- `--opencode-password` / `OPENCODE_PASSWORD`
- `--auto-opencode` / `RAMEN_AUTO_OPENCODE` (default `true`; if OpenCode is unreachable, spawn `opencode serve --hostname 127.0.0.1 --port <URL port>` with a generated `OPENCODE_PASSWORD`)
- `--acp-bin` / `ACP_BIN` (auto-detect `agy` on PATH, else newest `~/.t3/tools/antigravity-acp/darwin-arm64/versions/*/antigravity`)
- `--acp-idle-timeout` (default `10m`, kills idle ACP child process to reclaim RAM; also applies to the Claude adapter)
- `--claude-bin` / `CLAUDE_ACP_BIN` (auto-detect `claude-agent-acp`, then `claude-code-acp`, on PATH and in nvm/Homebrew/`~/.npm-global` bin dirs; `off` disables the Claude provider)
- `--token` / `RAMEN_TOKEN` (bearer token for `/api/*`; an unset loopback token is auto-generated as 256 bits and stored `0600` beside the DB as `token`; non-loopback `--addr` requires an explicit token of at least 16 characters)
- `--no-auth` / `RAMEN_NO_AUTH` (default `false`; disables API authentication on loopback only)
- `--mobile` / `RAMEN_MOBILE` (default `off`; `off`, `tailscale` or `lan`; when neither flag nor env is set, a saved mode from the store is restored)

The daemon holds an exclusive advisory lock on `<db>.lock` before opening SQLite and recovering interrupted turns. The lock file remains after exit.

Graceful shutdown on `SIGINT`/`SIGTERM`: cancel active turns, close ACP child processes, close SQLite.

---

## 2. SQLite Data Model (`internal/store/`)

`sqlite.go` owns connection setup and shared types. Schema changes live in `migrations.go`. Thread, message, context handoff and usage queries live in `threads.go`, `messages.go`, `handoff.go` and `usage.go`.

Pure Go `modernc.org/sqlite`. Connection pragmas are bound via the DSN
(`busy_timeout(5000)`, `foreign_keys(1)`, `journal_mode(WAL)`) and transactions
use `_txlock=immediate`, so a concurrent `Open()` cannot race the WAL switch or
migration check-and-apply. The first open additionally retries `SQLITE_BUSY`
with bounded backoff, because SQLite can return it (bypassing the busy handler)
while another process converts a brand-new database to WAL.

```sql
CREATE TABLE IF NOT EXISTS threads (
  id                  TEXT PRIMARY KEY,
  title               TEXT NOT NULL,
  cwd                 TEXT NOT NULL,
  worktree_branch     TEXT,                      -- nullable
  worktree_repo       TEXT,                      -- nullable; source repo of a worktree thread
  worktree_base       TEXT,                      -- nullable; base commit of a worktree thread
  parent_thread_id    TEXT,                      -- non-null for delegated subagent threads
  active_provider     TEXT NOT NULL,             -- 'opencode' | 'acp' | 'claude' | 'codex'
  active_model        TEXT NOT NULL,
  opencode_session_id TEXT,
  acp_session_id      TEXT,
  codex_session_id    TEXT,
  codex_synced_seq    INTEGER NOT NULL DEFAULT 0,
  opencode_synced_seq INTEGER NOT NULL DEFAULT 0,
  acp_synced_seq      INTEGER NOT NULL DEFAULT 0,
  status              TEXT NOT NULL DEFAULT 'idle', -- 'idle' | 'running' | 'error'
  resolved_at         INTEGER,                   -- nullable
  created_at          INTEGER NOT NULL,
  updated_at          INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS messages (
  id         TEXT PRIMARY KEY,
  thread_id  TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
  seq        INTEGER NOT NULL,
  role       TEXT NOT NULL,                      -- 'user' | 'assistant' | 'tool_summary' | 'system'
  provider   TEXT,
  model      TEXT,
  content    TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE(thread_id, seq)
);
```

### Prompt queues

Migration 9 adds `queued_prompts` keyed by `(thread_id, id)` with a cascading thread foreign key, position, content, provider, model, creation time and JSON attachment metadata. Image bytes stay on disk. Dispatch deletes the pending row in the same transaction that inserts its user message. Only pending prompts are restored, always paused. Steer requests do not replay after restart.

Migration 10 adds `thread_sessions(thread_id, provider, session_id, synced_seq, updated_at)` keyed by `(thread_id, provider)` and backfills the legacy per-provider columns; providers without legacy columns such as `claude` use only this table.

Migration 13 adds JSON model mappings to queued prompts and an `app_prefs` table keyed by preference name with a text value and millisecond update timestamp.

### Checkpoints

Migration 7 adds `checkpoints(root TEXT PRIMARY KEY, thread_id TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE, record BLOB NOT NULL)` with an index on `thread_id`. Each canonical Git worktree has one current checkpoint, shared across its threads. The JSON record holds a version ID, prompt sequence, Git state fingerprint, changed paths, content hashes, file permissions, restore direction and an in-progress flag.

`internal/checkpoint` streams raw regular files to private, content-addressed storage under `<db>.checkpoints/<worktree-hash>/`. The database must be outside the worktree. A pre-turn manifest (`before.json`) remains available for manual recovery if the daemon exits during the provider call. A completed checkpoint keeps only the blobs needed for revert and undo. Starting another turn in that worktree replaces the checkpoint, including when a queued prompt dispatches. Deleting the owning thread removes its checkpoint.

### Mid-thread Handoff Rule (`BuildDeltaHandoff`)
When sending a user message to `targetProvider` (`opencode`, `acp`, `claude` or `codex`):
1. If `targetProvider`'s session ID is empty (first use or after idle-reap), treat `synced_seq = 0`.
2. Query `messages WHERE thread_id = ? AND seq > synced_seq ORDER BY seq DESC`
   in a read transaction, stopping once the rune budget is reached (the
   transcript is never fully loaded to be truncated).
3. If rows exist, format a compact `<context_handoff>` block (newest messages kept, capped to **16,000 chars**, oldest dropped with `[...earlier context truncated]`) and prepend it before the new user prompt.
   When older messages are dropped, the first unseen user message (usually the original task) stays pinned above the marker, clipped to a quarter of the budget (max 2,000 chars); it is skipped at budgets too small to fit it. History recovery (step 5) uses the same rule.
4. On turn completion, append the assistant reply (plus compact 1-line `tool_summary` rows for tool calls) and update `<targetProvider>_synced_seq = latest_seq`.
5. If a saved provider session has verifiably vanished (Codex `no rollout found for thread id`), recover with a bounded history block built from messages at or before that provider's `synced_seq`. The normal delta handoff already covers everything after the cursor, so the two blocks must not overlap. Both blocks share the same **16,000-char** budget: recovery receives only what the delta handoff did not use.

---

## 3. Provider Interface (`internal/provider/provider.go`)

```go
type EventType string

const (
	EventTextDelta        EventType = "text_delta"
	EventThought          EventType = "thought_delta"
	EventToolStart        EventType = "tool_start"
	EventToolEnd          EventType = "tool_end"
	EventSubagent         EventType = "subagent_update"
	EventChildSession     EventType = "child_session"
	EventDone             EventType = "done"
	EventError            EventType = "error"
	EventSnapshotRequired EventType = "snapshot_required"
	EventThreadUpdated    EventType = "thread_updated"
	EventUsage            EventType = "usage_update"
	EventQuestion         EventType = "question"
	EventQuestionResolved EventType = "question_resolved"
	EventQueueUpdated     EventType = "queue_updated"
	EventUserMessage      EventType = "user_message"
)

type SubagentTiming struct {
	StartedAt  int64 `json:"startedAt,omitempty"`
	FinishedAt int64 `json:"finishedAt,omitempty"`
}

type StreamEvent struct {
	SubagentTiming
	Type           EventType `json:"type"`
	ThreadID       string    `json:"threadId"`
	Seq            int64     `json:"seq,omitempty"`
	TurnID         string    `json:"turnId,omitempty"`
	Text           string    `json:"text,omitempty"`
	Offset         int       `json:"offset,omitempty"`
	ToolID         string    `json:"toolId,omitempty"`
	ToolName       string    `json:"toolName,omitempty"`
	Status         string    `json:"status,omitempty"`
	Summary        string    `json:"summary,omitempty"`
	Error          string    `json:"error,omitempty"`
	ChildThreadID  string    `json:"childThreadId,omitempty"`
	ChildSessionID string    `json:"childSessionId,omitempty"`
	Provider       string    `json:"provider,omitempty"` // subagent_update target
	Model          string    `json:"model,omitempty"`
	Native         bool      `json:"native,omitempty"`
	SubagentTool   *SubagentToolUpdate `json:"subagentTool,omitempty"`
	Usage          *UsageInfo          `json:"usage,omitempty"`
	Question       *PendingQuestion    `json:"question,omitempty"`
	Queue          *QueueState         `json:"queue,omitempty"`
	Attachments    []AttachmentMeta    `json:"attachments,omitempty"`
}

type ModelInfo struct {
	ReasoningEfforts []string `json:"reasoningEfforts,omitempty"`
	DefaultEffort    string   `json:"defaultEffort,omitempty"`
	Provider         string   `json:"provider"` // opencode | acp | claude | codex
	ID               string   `json:"id"`
	Label            string   `json:"label"`
}

type ImageAttachment struct {
	Name     string
	MimeType string
	Path     string
}

type SendParams struct {
	ThreadID   string
	SessionID  string // empty => create new provider session
	CWD        string
	Model      string
	Prompt     string
	MCPURL     string // optional HTTP MCP endpoint for ACP delegation
	// RecoverContext lazily rebuilds a bounded history prefix after a verified
	// missing-session error; normal turns never call it.
	RecoverContext func() (string, error)
	Attachments    []ImageAttachment // images read from disk while building the request
	Busy           func() bool       // long blocking tool call in flight; silence is not idle
}

type Provider interface {
	Name() string
	Models(ctx context.Context, cwd string) ([]ModelInfo, error)
	Send(ctx context.Context, p SendParams, emit func(StreamEvent)) (sessionID string, finalText string, toolSummaries []string, err error)
	Cancel(ctx context.Context, sessionID string) error
	Close() error
}

// Optional: a provider that can mirror an existing session without prompting it.
type SessionWatcher interface {
	WatchSession(ctx context.Context, sessionID, threadID, model string, emit func(StreamEvent)) (finalText string, toolSummaries []string, err error)
}
```

### Provider 1: `internal/provider/opencode.go`

The `opencode_*.go` files separate stream handling, turns, reconciliation, forms, models and quota reporting.

- HTTP Basic Auth (`opencode:<password>`).
- Single shared background SSE reader on `GET /api/event` dispatching events by `data.sessionID` to active turn subscribers (with reconnect backoff). Multi-line `data:` frames are joined per the SSE spec; a reconnect triggers reconciliation of active turns against `GET /api/session/{id}/message`, as does the idle timeout before a turn is failed.
- **Subagent child sessions:** a `session.created` whose `data.parentID` is a subscribed session is also delivered to that parent's subscribers. The orchestrator mirrors each child as a delegated thread (`parent_thread_id` set, `opencode_session_id` = child id) and `WatchSession` streams the child's own events into it without prompting. Mirrored children are full threads: openable, persisted, and recursively mirrored when they spawn their own subagents.
- `Send` waits (bounded to 5s) for the SSE stream to be connected before prompting, and fails the turn with a clear error instead of prompting blind if it never connects. Provider shutdown interrupts a running turn on the server.
- `Send`: if `SessionID == ""`, `POST /api/session` with `{"title":..., "location":{"directory": p.CWD}}`. Then `POST /api/session/{id}/model` (split `providerID/modelID` on first `/`), then `POST /api/session/{id}/prompt` with `{"text": p.Prompt}`. Wait for `session.execution.succeeded|failed|interrupted`.
- `Cancel`: `POST /api/session/{id}/interrupt`.
- `Models`: combines `GET /api/provider` (display names and legacy model maps), the authoritative `GET /api/model` chat list (retrying without the location filter when a directory returns empty), and `GET /api/model/default`. Returns `ErrNoModels` when nothing is available; the HTTP layer substitutes placeholder models and flags `fallbackProviders`.

### Provider 2: `internal/provider/acp.go`

The `acp_*.go` files separate process lifecycle, RPC handling, turn updates, native subagents and quota reporting.

- Lazy-spawns `antigravity acp` (or `agy acp`) with **relative** `--app-data-dir` (e.g. `.acp-appdata` inside a stable per-user work directory, not the daemon CWD).
- NDJSON records are read with `bufio.Reader` under a generous 16 MiB safety cap (never `bufio.Scanner`), and `cmd.Wait` runs in a process watcher for the child's lifetime. Leaving the reader kills the child's process group, so a failed read or a crash cannot orphan `antigravity acp` or its workers.
- Single persistent NDJSON JSON-RPC 2.0 connection over stdin/stdout with request ID demuxing and mutex-guarded stdin writes.
- Auto-replies asynchronously (never from the read loop) to server→client `session/request_permission` requests, selecting the first `allow_once`/`allow_always` option with `"allow"` as fallback.
- `initialize` sends `clientCapabilities: {fs: {readTextFile: false, writeTextFile: false}, terminal: false}`: the client `fs/*` and `terminal/*` methods are not implemented, so every server→client request other than `session/request_permission` is answered with `-32601` and agents use their own built-in file and shell tools.
- `session/new` passes `cwd` and, when `MCPURL != ""`, `mcpServers: [{"type":"http","name":"ramen","url": p.MCPURL, "headers":[]}]`.
- Sets model via `session/set_model` when `Model != ""` and different from current session model.
- Streams `session/update` (`agent_message_chunk`, `agent_thought_chunk`, `tool_call`, `tool_call_update`) until `session/prompt` returns.
- **Native subagents:** `invoke_subagent` children have no separate ACP conversation; their tools arrive on the parent session with `<subagent-uuid>:<call-id>` ids. Each is mirrored as a synthetic read-only child thread fed from those updates, so its card opens like a delegated child instead of staying a chip.
- `Cancel`: sends `session/cancel` notification.
- **Idle reaper:** background timer kills the ACP process after `IdleTimeout` with no active turns. Reaping (and unexpected child death) invokes `OnReap(sessionIDs)` with only the session ids that dead process served; `cmd/ramen` passes them to `Store.ClearProviderSessionIDs(store.ProviderACP, sessionIDs)`, so ids from a newer replacement process are never wiped. The next turn re-initializes and triggers delta handoff.

---

### Provider 3: `internal/provider/codex.go`

Install Codex CLI on the daemon host, run `codex login` as the daemon user,
and choose ChatGPT. At startup the daemon chooses the newer Codex CLI from PATH and the macOS ChatGPT app bundle. Set
`CODEX_BIN` to override its location. Restart the daemon and choose a model
under Codex in the picker. The connector uses the host account for all
clients. No API-key fallback is allowed. Each request starts a short-lived
app server. Threads resume from Codex's own local history. Tools run with
workspace write access and cannot request elevated permissions in the UI.

### Provider 4: Claude Code (`claude`, generic ACP client)

Claude Code runs through its ACP adapter as a second `ACPProvider` instance
named `claude` (`cmd/ramen/claude.go`); there is no Claude-specific Go client.
Install it with `npm i -g @agentclientprotocol/claude-agent-acp` (Node ≥ 22),
sign in once with `claude-agent-acp --cli auth login --claudeai` (or
`--console`), and restart the daemon. The provider is registered only when the
binary is found. The adapter takes no arguments and no `--app-data-dir`; the
model is a `configOptions` select switched with `session/set_config_option`.
Every session is switched to the `bypassPermissions` mode (`CLAUDE_ACP_MODE`
overrides it) and permission requests are auto-approved, matching Antigravity's
full access. Effort levels are exposed as `<model>#effort=<level>` variants like
Codex. The delegation MCP is attached on `session/new`, and per-turn spend comes from `usage_update.cost`.
Each open Claude session is its own ~150 MB Claude Code process, so the
connector closes the model-list probe session at once and any session idle for
3 minutes (`session/close`); the next turn reloads it with `session/load`,
keeping Claude's native context. Claude stores sessions on disk, so the
provider reports `PersistentSessions`: saved `claude` session ids are kept
across the 10-minute adapter reap and daemon restarts (no `OnReap` clearing,
no startup clearing) and resumed with `session/load`, whose `configOptions`
also tell a fresh process how to switch model and effort. If the load fails,
the turn starts a new session with the normal bounded history handoff. Wire details: docs/PROTOCOL.md §4.

## 4. Built-in Delegation MCP (`internal/mcp/server.go`)

Served directly at `POST /mcp` (Streamable HTTP JSON-RPC 2.0) inside the same Go binary.
Every request is scoped to a calling thread and must carry that thread's key, `HMAC-SHA256(per-process secret, thread_id)` in hex, passed as `?thread_id=...&key=...` (the URL placed in `session/new` `mcpServers`) or via `X-Thread-ID` / `X-MCP-Key` headers; otherwise the endpoint returns `401`. The bare process secret is not accepted. Browser cross-site writes are rejected before dispatch.
Task-scoped tools (`cancel_task`, `task_result`, `wait_tasks`) only see tasks delegated by the calling MCP thread; any other task id reads as `unknown task`.
Exposes 6 tools to ACP agents (so Gemini 4 Neon can spawn parallel DeepSeek V4.1 Flash workers):
1. `delegate_task({ title?, task, provider?, model?, cwd?, wait? })`:
   - Creates a child thread (`parent_thread_id` set), uses the configured worker when both provider and model are omitted, falling back to `opencode` + `opencode-go/deepseek-v4.1-flash`. Explicit model queries resolve against the live catalog. Unknown and ambiguous choices return suggestions.
   - Runs the child turn asynchronously in a goroutine, emits `subagent_update` events to the parent thread's SSE stream, and returns `{ taskId, childThreadId, status: "running", provider, model, next }` immediately. `wait: true` blocks at most 45 s; a timeout returns `waitTimedOut: true` and never cancels the child. The persisted `subagentCard` and `subagent_update` events carry the child's `provider` and `model`.
   - **Completion wakes the parent** (`wake.go`). A finished task is owed to its parent until a tool call returns its terminal status (`wait_tasks`, `task_result`, `cancel_task`, `delegate_task` with `wait`). Otherwise the server sends the parent a user-role message starting with `[subagent results]` that carries each task's status and summary: immediately when the parent is idle, or when its current turn ends (siblings that finish meanwhile are batched into one message). Stop on the parent drops its pending wakes. `next` tells agents to end their turn instead of waiting or polling; the UI renders wake messages as a collapsed notice.
   - At most 4 active tasks per parent thread and 8 globally; extra calls return a tool error instead of forking more provider turns.
2. `cancel_task({ taskId })` — cancels the running child turn via `provider.Cancel` and returns the task's actual `DelegateStatus`; the first terminal transition (done/error/cancelled) wins.
3. `task_result({ taskId, wait? })` — returns a delegated task's `DelegateStatus` (`taskId`, `childThreadId`, `status`, `summary`, `provider`, `model`, and wait fields) immediately, or blocks at most 45 s for it when `wait` is true.
4. `wait_tasks({ taskIds })`:
   - Blocks until every listed delegated task finishes, the request is cancelled, or 45 s pass, then returns `{"results": [...]}` in the requested order. Still-running tasks carry `waitTimedOut` and `next`, keep running, and wake the parent when they finish. The cap stays under Node MCP clients' ~5 min header timeout and the providers' turn idle timers.
   - Bounded to 16 task ids; every id must be owned and non-empty.
5. `ask_question({ questions: [{ question, options, is_multi_select? }] })`:
   - Publishes `question` on the parent SSE stream and blocks until the UI answers, the turn is cancelled, or the thread is deleted.
   - Bounded to 8 questions, 12 options each, 2000-byte question text, and 500-byte options.
   - JSON-RPC envelopes, ids, and tool arguments are validated strictly (`additionalProperties: false`).
6. `list_models({ provider?, query? })` — lists matching live model IDs and labels. The delegation tool descriptions include the default worker and pinned IDs.

---

## 5. HTTP & SSE API (`internal/httpapi/`)

`server.go` registers routes and manages server lifetime. Start with `threads.go` for thread operations, `orchestrator.go` for turn execution, `turn_state.go` for live snapshots and `sse.go` for event delivery. Delegation lives in `delegation.go`. Provider child sessions and native ACP subagents use `mirrors.go` and `native_mirrors.go` respectively.

Both the main `cmd/ramen` HTTP server and the mobile LAN listener (`newLANHTTPServer`) set `ReadHeaderTimeout` 10s, `ReadTimeout` 60s, `IdleTimeout` 120s, `MaxHeaderBytes` 1 MiB, and no `WriteTimeout` so SSE streams stay open.

- `GET /` — serves embedded `web/index.html` (+ `js/*.js` ES modules, `style.css`).
- `GET /api/health` — `{ ok, rssMB, providers }`. `rssMB` is the peak resident set size since start (`getrusage` max RSS).
- `GET /api/prefs` and `PATCH /api/prefs` read and partially update `pinnedModels` (up to 12 `provider::baseId` strings), `defaultDelegateProvider` and `defaultDelegateModel`.
- `GET /api/models` — unified model list across `opencode`, `acp`, `claude` and `codex`; `fallback` plus `fallbackProviders` name any provider serving a placeholder list.
- `GET /api/threads` — list top-level threads (with child task counts and any live `pendingQuestion` blocking a thread).
- `POST /api/threads` — `{ title?, cwd, provider, model, createWorktree?, branch? }` → creates thread (and optional `git worktree add`; a worktree thread records the source repo in `worktreeRepo`).
- `GET /api/threads/{id}` — thread details + newest 75 messages in ascending sequence order + `hasMore` + `children` child summaries (persisted `subagentCard` messages and `subagent_update` events carry `provider` and `model`); includes the live `activeTurn` snapshot while a turn runs, the checked-out `gitBranch` (transient, empty for detached HEAD/non-git; taken from the worktree branch when set), and, when non-empty or paused, the persisted `queue` + `queuePaused`.
- `GET /api/threads/{id}?before=<seq>` — returns only `messages` and `hasMore` for the preceding 75 messages, excluding the cursor.
- `PATCH /api/threads/{id}` — update `title`, `active_provider`, `active_model`, `resolved`; rejects blank/invalid values, client-forced `status: "running"`, and provider switches while a turn runs (`409`).
- `DELETE /api/threads/{id}` — deletes the thread tree recursively, cancels its turns, pending questions, delegated tasks, and queued prompts. Removes clean managed worktrees only. Returns 204 when cleanup succeeds or 200 with `keptWorktrees` paths when local changes, untracked or ignored files, or Git errors prevent removal.
- `POST /api/threads/{id}/messages` — `{ content, provider?, model?, modelMentions? }` (camelCase `activeProvider`/`activeModel` accepted) → starts turn (triggers delta handoff if provider changed). Selected `@model` references carry `{token, provider, model, label}` mappings. Only the provider prompt receives the routing note. While a turn is running it enqueues instead, returning `202 { queued: true, item, queue, queuePaused }`; a full queue (20 items) returns `400`.
- `POST /api/threads/{id}/messages/{mid}/edit` — `{ content, provider?, model?, attachments?, revert?, checkpoint_id? }` (camelCase `activeProvider`/`activeModel` accepted) → edits only the latest persisted user message. Earlier user messages return 409, checked again inside the truncation transaction. The editor defaults to `revert: true` for a matching revertible checkpoint and sends its version as `checkpoint_id`. Restore runs before truncation without adding a system note. A stale version, mismatched turn or restore conflict returns 409 and preserves the transcript. Omitting or disabling `revert` keeps workspace changes. Truncates the target message and every later message in one transaction, clears all cached provider sessions and `synced_seq` cursors for the thread, preserves the target message's attachments unless replacements are uploaded, cleans up removed attachment files, broadcasts `snapshot_required` (`summary: "edit"`) on the thread SSE stream, and launches the edited prompt through the normal turn pipeline (fresh provider session seeded by `BuildDeltaHandoff` with only messages before the target). Returns `202 { message, status: "running", title? }`, `404` for a missing thread/message, `400` for a non-user message or empty content without attachments, `409` while a turn is running or the thread is a passive mirror, and `503` while shutting down.
- Include `redirectTurnId` on a message to stop the specified turn and run this prompt next, preserving the rest of the FIFO. Use the `turnId` from `user_message` or `activeTurn`. Returns `202 { redirected: true, item }` or `409` if the target changed, ended, is mirrored, already has a priority prompt, or the queue is full. Each redirect starts a separate turn with its own checkpoint. A delegated task reports its original outcome to the parent and follow-ups run in the child thread. Passive mirrors (`activeTurn.mirrored`) reject queued messages and redirects.
- `POST /api/threads/{id}/cancel` — cancels active turn.
- `GET /api/threads/{id}/queue` — `{ items, paused }` for the persisted queue.
- `POST /api/threads/{id}/queue/reorder` — `{ before, ids }` contains the current and requested ordered prompt ID lists. Returns the updated queue, or 409 for a stale order or invalid permutation.
- `PATCH /api/threads/{id}/queue/{qid}` — edits a queued prompt's `content` (required) and optional `provider`/`model`.
- `DELETE /api/threads/{id}/queue/{qid}` — removes one queued prompt (clearing `paused` when it empties the queue).
- `DELETE /api/threads/{id}/queue` — clears every prompt and `paused`.
- `POST /api/threads/{id}/queue/{qid}/send-now` — arms the chosen prompt for the next turn, cancels an active turn if needed, and dispatches immediately when idle.
- `POST /api/threads/{id}/queue/resume` — clears `paused` and dispatches the head when idle.
- `GET /api/threads/{id}/events` — SSE stream (`text_delta`, `thought_delta`, `tool_start`, `tool_end`, `subagent_update`, `queue_updated`, `user_message`, `done`, `error`). Each thread keeps a bounded replay ring; a slow client is disconnected and resumes from its `Last-Event-ID` (or `?after=`) cursor, receiving `snapshot_required` when the gap is no longer retained. The server-wide subscriber cap is 64; when full, the endpoint returns `503` with `Retry-After: 5`.
- `GET /api/threads/{id}/handoff?provider=<p>` — read-only preview of the `<context_handoff>` block `p` (default: the active provider) would receive on the next send: `{ provider, activeProvider, handoff: { text, mode: "fresh"|"delta", total, included, dropped, anchorPinned, chars, approxTokens } }`. `400` for an unknown provider, `404` for a missing thread. The composer shows it as a pill whenever `total > 0`.
- `GET /api/threads/{id}/checkpoint` returns `{checkpoint}`, also included in idle thread detail when available. A checkpoint lists its version ID, prompt sequence, changed file count, the first 100 paths, undo and pending flags, exclusions and any unavailability notice.
- `POST /api/threads/{id}/revert` accepts `{id}` with the displayed checkpoint version. Success rotates the ID, reverses the direction for Undo Revert and appends a system message for provider handoff. Stale versions, newer edits on affected paths, active turns, changed Git state or damaged backups return 409. A journaled restore interrupted between files can resume with the same version.
- `GET /api/threads/{id}/diff` — runs `git status --short` + `git diff` in thread `cwd`. With `?view=files`, returns `{files, truncated}` for up to 1,000 files. Tracked files include net line counts and unified patches against HEAD (empty tree before the first commit). Non-ignored untracked text files count as additions and include previews. Untracked reads are limited to 1 MiB per file and 4 MiB total. Tracked and untracked patches share a 1 MiB budget. Binary files, symlinks and nested repositories contribute no untracked lines. The top bar uses `?view=summary` for `{added, deleted, truncated}` without generating patches.
- `GET /api/mobile/status`, `POST /api/mobile/enable` (`{mode}`: `tailscale` or `lan`), `POST /api/mobile/disable`, `POST /api/mobile/pair`, `POST /api/mobile/pair/exchange` (`{code}` → `{token}`), `POST /api/mobile/token/rotate` — manage mobile access and pairing; token rotation is direct-loopback only and unavailable with a fixed `--token`.
- `POST /mcp` — MCP JSON-RPC endpoint for delegation (requires the calling thread's HMAC-derived key).

Turn lifecycle invariants:
- A turn publishes exactly one terminal `done`/`error` event, before its slot is released, so a follow-up turn can never receive the previous turn's terminal event.
- The turn slot is released before a queued prompt dispatches. A clean `done` pops the head of an unpaused queue and starts it; a cancel/error sets `paused` so queued prompts stay intact and editable. An armed `send-now` item bypasses the pause once.
- While shutting down, new turns, SSE streams, questions, and delegations are rejected with `503`; background turn goroutines get a bounded drain before the store is closed. Pending prompts and their attachments survive shutdown and are cleared with the thread.
- Deleted thread IDs are released on the next cleanup pass with no active writers, stream setup or background jobs. Idle replay rings, finished delegated tasks, and stale live-usage readings are pruned after a grace window to keep the daemon within its memory budget.

Security invariants:
- `GET /api/image?target=…&cwd=…` streams a local image on click into the shared lightbox. It accepts the same query token as attachment loads. Adding `check=1` validates without sending bytes (204 on success). Local previews are capped at 20 MiB. PNG, JPEG, GIF and WebP headers must match the extension and declare at most 12,582,912 pixels. Only these four raster formats are allowed outside project and thread roots, in the image-only directories described in SECURITY.md. Project BMP files have the same pixel limit. Missing and out-of-scope paths share a 403 response. Invalid dimensions return 415 and oversized images return 413.
- `GET /api/file` and `POST /api/open` resolve symlinks and confine the result to canonical project roots plus registered thread working directories; devices, FIFOs, sockets, non-local `file://` hosts, and escapes return `403`/`400`.
- Every route rejects a `Host` that is not `localhost`, an IP literal, the configured base URL host, or the active Tailscale name (`421`), blocking DNS rebinding.
- State-changing methods (`POST`/`PUT`/`PATCH`/`DELETE`) reject cross-site `Origin`/`Sec-Fetch-Site` values (`403`) and require `Content-Type: application/json`; JSON bodies may not be `null` or carry trailing data.
- `POST /api/threads` (and `delegate_task`) requires an absolute existing cwd that is not `/`, the home directory or its ancestors, a hidden folder directly under home, or a credentials folder (`~/.ssh`, `~/.aws`, …); `/api/file` and `/api/open` ignore stored thread cwds that fail this check. An optional `parentThreadId` must name an existing thread, and a created worktree is rolled back if the insert fails.
- `GET /api/threads/{id}/diff` bounds status (256 KiB) and diff (1 MiB) output and reports `truncated`.

---

## 6. Web UI (`web/`)

Vanilla HTML + CSS + native ES modules (`web/index.html`, `web/style.css`, `web/js/*.js`), organized by feature as described in [DESIGN.md](DESIGN.md). Zero build step, zero frameworks.
- Dark, minimal, fast, mobile-responsive (collapsing sidebar; mobile access modal for Tailscale or LAN pairing; LAN is unencrypted).
- Features:
  - Thread sidebar + draft-first creation: "New" (or ⌘N) opens an unsaved thread in the composer with inline folder, model, and worktree chips; the thread is only created on the first send, so abandoned drafts leave nothing behind. Threads group by project, and worktree threads stay under the repo they branched from with a branch badge instead of becoming a project of their own.
  - Unified model dropdown (`Gemini 4 Neon` / `DeepSeek V4.1 Flash` / `DeepSeek V4 Pro`) that switches provider mid-thread seamlessly
  - Streaming markdown renderer (lightweight inline parser for code blocks, inline code, bold, lists, links—zero heavy CDN deps)
  - Collapsible tool calls, elapsed turn times and a top-right drawer for subagent status, elapsed time and transcripts
  - During a turn, press Enter to queue, choose Stop to interrupt, or choose Steer on a queued prompt to interrupt and send it next. ⌘/Ctrl+Enter steers with the current draft. Drag a queue number or focus it and press ↑/↓ to reorder pending prompts. Click the Queue heading to collapse multiple prompts.
  - Stop/Cancel button + quick Git Diff drawer + live server RSS badge in the sidebar footer!
  - Prompt queue while a turn streams: compact queue bar with pause badge, resume/clear, per-item send-now/edit/remove, and live hydration across tabs.
  - Image paste/drop attachments: up to 4 images per message, persisted on disk and rendered as thumbnails with a lightbox.
  - Live subscription quota meters (Antigravity tier, Claude plan + 5-hour/weekly windows, OpenCode Go windows/budgets, Codex rate limits) in the sidebar footer and usage drawer.



### Revert changes

Open the changed-file list under the latest turn to review what **Revert changes** will affect. **Undo revert** restores those files to their end-of-turn versions. This also works after a failed or cancelled provider call when both captures succeed. Chat history stays intact.

- All edits made during the turn count, including manual saves. Avoid editing while a restore runs. The daemon checks all affected files before starting, then checks each file immediately before replacing it. Each replacement is atomic, but the whole set is not. External applications do not participate in the daemon’s lock.
- Capture includes existing unstaged and eligible untracked files. The Git index stays untouched, preserving staged and partially staged edits. A changed HEAD, branch or index, overlapping agents, unresolved index entries, submodules or a missing first commit disable automatic revert.
- Ignored untracked files, common sensitive filenames, symlinks, special files and files over 16 MiB are excluded. Filename rules cannot detect every secret. Snapshots are local and unencrypted. Each capture limits file listings to 4 MiB per Git command and 20,000 paths per list, with a 250 MiB limit on distinct file contents per checkpoint.
- Revert covers working file contents and permission bits. It cannot reverse external actions, Git operations, directory metadata or extended attributes.

## History benchmark

Run `go test ./internal/store -run '^$' -bench History -benchmem` to compare full and paged SQLite reads of 10,000 messages with 1 KiB bodies. B/op measures cumulative Go allocations per read. Process RSS and browser memory require separate measurements.
