# Verified wire protocols: OpenCode v2 HTTP API, Antigravity ACP, Codex, Claude ACP

Captured live on this macOS machine on 2026-12-11. Everything below was observed,
not inferred from docs. Versions:

| Backend | Version | Binary |
|---|---|---|
| OpenCode | `2.4.6` | `/Users/mr.mgeli/.opencode/bin/opencode` |
| Antigravity | `1.5.27` | `/Users/mr.mgeli/.t3/tools/antigravity-acp/darwin-arm64/versions/3a6b3b50c27d2977439518818bfedb18f76df7248be7b0a9fe8cfdc2fd70e1fd/antigravity` |
| Codex | `0.164.0` (core app-server); `0.177.4` (`supportedReasoningEfforts` / `defaultReasoningEffort`) | `codex` |
| Claude Code (`claude-agent-acp`) | `0.117.1` | `claude-agent-acp` (`@agentclientprotocol/claude-agent-acp`) |

`agy` is **not on PATH** on this machine. T3 Code launches the vendored
`antigravity` binary above with `acp ...`.

§3 was verified on Codex CLI `0.164.0` (generated v2 schema, live ChatGPT
session, vanished-thread resume error), with the reasoning-effort fields added
from CLI `0.177.4`.

---

## 1. OpenCode (`opencode serve`) — v2 HTTP API

### 1.1 Launch and auth

`opencode serve --help` (v2.4.6):

```
USAGE
  opencode serve [flags]
FLAGS
  --hostname string
  --port integer
  --cors string        Additional allowed CORS origin (repeatable)
  --service
  --stdio
```

Startup log:

```
server listening on http://127.0.0.1:14096
```

**Auth is HTTP Basic, and the username must literally be `opencode`.**
Password is the value of `$OPENCODE_PASSWORD` in the server's environment.

```bash
curl -u "opencode:$OPENCODE_PASSWORD" http://127.0.0.1:14096/api/info
# 200 ... (username "x" or wrong password => 401)
```

Unauthenticated response:

```
HTTP/1.1 401 Unauthorized
www-authenticate: Basic realm="Secure Area"
content-type: application/json

{"_tag":"UnauthorizedError","message":"Authentication required"}
```

Gotchas:

- `$OPENCODE_SERVER_PASSWORD` did **not** authenticate against a server launched
  with `$OPENCODE_PASSWORD` set (401). Use `OPENCODE_PASSWORD`.
- The OpenAPI `"security": []` annotations do **not** mean public: all `/api/*`
  and `/openapi.json` calls require Basic auth in practice.
- `/doc` is the web UI HTML, not the spec. Authenticated `GET /openapi.json`
  returns the full 557 KB OpenAPI 3.1 document (`title: opencode HttpApi`,
  ~172 paths). Fetch it at adapter build time; do not hardcode the whole surface.
- This is the **v2** API. The old v1 routes (`POST /session`, `GET /event`,
  `POST /session/:id/message`) do not exist. SSE moved to `/api/event`.

A pre-existing server was already running for T3:
`opencode serve --hostname=127.0.0.1 --port=53450`.

### 1.2 Endpoint map (verified)

| Method | Path | Purpose |
|---|---|---|
| GET | `/api/info` | server identity, urls, capabilities |
| GET | `/api/provider` | configured providers + models settings |
| GET | `/api/credential` | stored credentials (OAuth tokens!) |
| GET | `/api/model?location[directory]=<abs>` | chat models (`data: []` possible, see gotcha) |
| GET | `/api/model/default?location[directory]=<abs>` | default model ref |
| GET | `/api/agent?location[directory]=<abs>` | agents (`build`, `general`, ...) |
| POST | `/api/session` | create session |
| GET | `/api/session/{id}` | session state (`outcome`, `time.busy/idle`) |
| GET | `/api/session/{id}/message` | message list, newest first |
| POST | `/api/session/{id}/model` | select model |
| POST | `/api/session/{id}/prompt` | enqueue user message + start run |
| POST | `/api/session/{id}/interrupt` | abort current run |
| GET | `/api/session/{id}/form` | list pending Form API prompts (`{"data":[Form.Info,...]}`) |
| POST | `/api/session/{id}/form/{formID}/reply` | answer a form with `{"answer":{"<fieldKey>":<value>}}` (`204`) |
| DELETE | `/api/session/{id}/form/{formID}` | cancel a form (`204`) |
| POST | `/api/experimental/session/{id}/wait` | completion wait (returned empty in probe; prefer events) |
| GET | `/api/experimental/usage/limits` | subscription usage windows + budgets (signed-in server) |
| GET | `/api/event` | SSE event stream (server-wide) |

**Form API:** the OpenAPI group is `form` (`/api/form`), but prompts are
session-scoped: `GET /api/session/{id}/form`,
`POST /api/session/{id}/form/{formID}/reply`, and
`DELETE /api/session/{id}/form/{formID}` (see 1.6).

**Location encoding:** query parameters use deepObject form,
`location[directory]=/abs/path` (URL-encoded as
`location%5Bdirectory%5D=%2Fabs%2Fpath`). A bare `directory=` did *not* filter
(returned an empty agent list). Session creation takes the directory in the body.

### 1.3 Session creation

```http
POST /api/session
Content-Type: application/json

{"title":"probe","location":{"directory":"/abs/workdir"}}
```

Response (`data` wrapper):

```json
{
  "data": {
    "id": "ses_d997b08bbffeyc8pe7LWhsIivO",
    "projectID": "8186fe1f974776895da54b54a6335a3a75af767c",
    "cost": 0,
    "tokens": {"input":0,"output":0,"reasoning":0,"cache":{"read":0,"write":0}},
    "time": {"created":1797016319816,"updated":1797016319816},
    "title": "probe",
    "location": {"directory":"/abs/workdir"}
  }
}
```

Optional body fields per spec: `id` (idempotent create), `parentID`, `agent`,
`model` (`{"providerID":"opencode-go","id":"deepseek-v4.1-flash"}`), `metadata`,
`permissions`. `additionalProperties: false` — unknown fields are rejected.

ID prefixes: `ses...`, `msg_...`, `evt_...`, tool call ids `call_...`.

### 1.4 Model selection

```http
POST /api/session/ses_.../model
{"model":{"providerID":"opencode-go","id":"deepseek-v4.1-flash"}}
```

Returns **HTTP 200 with an empty body**. Confirmation arrives as an SSE
`session.model.selected` event. Model list items carry `providerID`, `id`,
`modelID`, `name`, `variants`, `capabilities`, `limit`, etc.

Gotcha observed: `/api/model` returned `data: []` even though `/api/provider`
and `/api/config` listed `opencode-go` models and switching worked. Do not gate
session creation on a non-empty `/api/model`; fall back to
`/api/model/default`, `/api/provider`, or an explicitly configured ref.

### 1.5 Prompt (async) and abort

```http
POST /api/session/ses_.../prompt
{"text":"Reply with exactly: PONG. Do not use tools."}
```

Immediate response — this only means *queued*, not finished:

```json
{"data":{"id":"msg_266850204001ya73FqaC62z2C0",
         "sessionID":"ses_...",
         "time":{"created":1797016322565},
         "type":"user",
         "payload":{"text":"Reply with exactly: PONG. Do not use tools."},
         "delivery":"steer"}}
```

Body fields: `text` (required), `id` (idempotency key, `^msg_`), `files`,
`agents`, `skills`, `metadata`, `delivery`, `resume` (`false` = enqueue only).

Image attachments use `PromptInput.FileAttachment`: `uri` is a base64 data URI
and `name` is the display filename. Omit `files` entirely when there are no
attachments (`additionalProperties: false` rejects an unknown key):

```json
{
  "text": "What is in this screenshot?",
  "files": [
    {"uri": "data:image/png;base64,<base64>", "name": "screenshot.png"}
  ]
}
```

Abort:

```http
POST /api/session/ses_.../interrupt
-> {"interrupted":true}      # a run was active in this server process
-> {"interrupted":false}     # nothing running
```

`interrupt` is per-process: a session running under another `opencode serve`
process is not aborted.

Completion shapes:

- SSE `session.execution.succeeded` / `session.execution.failed` /
  `session.execution.interrupted` (`data.reason: "user"`).
- `GET /api/session/{id}` then shows `"outcome":"succeeded"|"interrupted"|...`
  and `time.idle`.
- `GET /api/session/{id}/message` (newest first) gets a synthetic
  `{"type":"idle","outcome":"succeeded"}` message, plus the assistant message.

### 1.6 SSE stream (`GET /api/event`)

```
Content-Type: text/event-stream

data: {"id":"evt_...","type":"server.connected","data":{"stream":"<uuid>"}}

: heartbeat

data: {"id":"evt_...","created":1797016319816,"type":"session.created","location":{"directory":"/abs/workdir"},"data":{...},"durable":{"aggregateID":"ses_...","seq":0,"version":1}}

```

Framing: standard SSE, `data: <single-line JSON>` followed by a blank line;
`: heartbeat` comment lines are sent periodically (keep-alive). No `event:` field
is used — dispatch on the JSON `type`. A frame's `data:` payload can span
multiple `data:` lines (live-verified); join them with `\n` and parse the whole
frame only at the terminating blank line.

Envelope:

```json
{"id":"evt_...","created":<epoch-ms>,"type":"<event>","location":{"directory":"/abs"},"data":{...},"durable":{"aggregateID":"ses_...","seq":12,"version":1}}
```

`created`, `location`, and `durable` are optional per event kind (`created` was
missing on `server.connected`; `session.usage.updated` had no `location`).
`seq` is per-session and monotonically increasing — usable for gap detection.

Optional filter: `GET /api/event?types=session.text.delta&types=session.tool.called`
(the spec allows a single value, an array, or repeated values; subscribe to
`rpc.*` for plugin events).

#### One successful text-only turn (exact order observed)

1. `server.connected`
2. `session.created`
3. `session.model.selected`
4. `session.inbox.enqueued`
5. `session.execution.started`
6. `session.instructions.updated`
7. `session.inbox.delivered`
8. `session.step.started`
9. `session.step.first-token`
10. `session.text.started`
11. `session.text.delta` (0..n)
12. `session.text.ended`
13. `session.step.streamed`
14. `session.step.ended` (`finish`, `tokens`, `cost`)
15. `session.usage.updated`
16. `session.execution.succeeded`

An idle record is then present in the message list; **no `session.idle` event was
observed**, even though `session.idle` exists in the enum. Treat
`session.execution.succeeded|failed|interrupted` as the terminal signal.

#### Subagent child sessions

A subagent runs as its own OpenCode session whose `parentID` is the spawning
session. The child's events arrive on the same server-wide `/api/event` stream
with `data.sessionID` = the **child** id; the parent stream does not repeat the
child's output. `GET /api/session` lists every session with its `parentID`, and
`session.created` announces a new child on the parent's stream with
`data.parentID` set. Live-captured payload for a child created with
`POST /api/session {"parentID":...}`:

```json
{"id":"evt_...","created":1797108492500,"type":"session.created","location":{"directory":"/abs"},"data":{"sessionID":"ses_d93fb3256ffev3XRLReRFUQNc7","parentID":"ses_d940366eaffeRltNwSSk3vM0NO","title":"probe-child","agent":null,"model":null,"location":{"directory":"/abs"}},"durable":{"aggregateID":"ses_d93fb3256ffev3XRLReRFUQNc7","seq":0,"version":1}}
```

`PATCH /api/session/{id}` and `DELETE /api/session/{id}` also exist. A client
mirroring a child must subscribe to the child's `data.sessionID` and read its
`GET /api/session/{id}/message` transcript.

#### Exact payloads

```json
{"id":"evt_...","created":1797016324324,"type":"session.text.started","location":{"directory":"/abs"},"data":{"sessionID":"ses_...","assistantMessageID":"msg_...","ordinal":0},"durable":{"aggregateID":"ses_...","seq":8,"version":1}}

{"id":"evt_...","created":1797016324327,"type":"session.text.delta","data":{"sessionID":"ses_...","assistantMessageID":"msg_...","ordinal":0,"delta":"PONG."}}

{"id":"evt_...","type":"session.text.ended","data":{"sessionID":"ses_...","assistantMessageID":"msg_...","ordinal":0,"text":"PONG.","native":{"itemId":"msg_b840..."}}}

{"id":"evt_...","type":"session.step.ended","data":{"sessionID":"ses_...","assistantMessageID":"msg_...","finish":"stop","native":{"responseId":"resp_ws_..."},"tokens":{"input":3738,"output":5,"reasoning":0,"cache":{"read":1408,"write":0}},"cost":0}}

{"id":"evt_...","type":"session.execution.succeeded","data":{"sessionID":"ses_..."}}

{"id":"evt_...","type":"session.execution.interrupted","data":{"sessionID":"ses_...","reason":"user"}}

{"id":"evt_...","type":"session.text.delta","data":{"sessionID":"ses_...","assistantMessageID":"msg_...","ordinal":1,"delta":" more"}}
```

`ordinal` increments per text part (a turn can emit several). Accumulate deltas
per `assistantMessageID` + `ordinal`; `session.text.ended` carries the final text
for that part.

#### Tool calls

```json
{"type":"session.tool.input.started","data":{"sessionID":"ses_...","assistantMessageID":"msg_...","id":"call_...","...": "..."}}
{"type":"session.tool.input.delta", ...}
{"type":"session.tool.input.ended", ...}

{"type":"session.tool.called","data":{
  "sessionID":"ses_...","assistantMessageID":"msg_...",
  "id":"call_6bb512f4455245e6b872a0af",
  "input":{"command":"echo TOOLPROBE_42"},
  "executed":false,
  "native":{"itemId":"fc_..."}}}

{"type":"session.tool.progress","data":{...}}

{"type":"session.tool.success","data":{
  "sessionID":"ses_...","assistantMessageID":"msg_...",
  "id":"call_6bb512f4455245e6b872a0af",
  "content":[{"type":"text","text":"TOOLPROBE_42\n"}],
  "metadata":{"status":"completed","truncated":false,"exit":0},
  "executed":false}}

{"type":"session.tool.failed","data":{...}}
```

`input` is tool-specific (here bash `{"command": "..."}`). The tool name is not
on these events; it lives on the persisted assistant message content part
(`Session.Message.Assistant.Tool`, with `ToolState.Streaming|Running|Completed|Error`).
If the adapter must show tool names live, map them from the assistant message via
`GET /api/session/{id}/message` or from `native`.

#### Form API (interactive prompts)

OpenCode v2 replaced the v1 `question.asked` event with forms. A form is an
ordered set of fields the agent wants the user to fill before it continues.

SSE events:

```json
{"id":"evt_...","created":<ms>,"type":"form.created","location":{"directory":"/abs"},"data":{"form":{"id":"frm_...","sessionID":"ses_...","title":"Deploy","fields":[...]}}}

{"id":"evt_...","created":<ms>,"type":"form.replied","data":{"id":"frm_...","sessionID":"ses_...","answer":{"branch":"release"}}}

{"id":"evt_...","created":<ms>,"type":"form.cancelled","data":{"id":"frm_...","sessionID":"ses_..."}}
```

`Form.Field`:

```json
{"key":"branch","title":"Which branch?","description":"Pick one",
 "type":"string|multiselect|boolean|number|integer|external",
 "hidden":false,"required":true,"custom":false,
 "options":[{"value":"release","label":"Release","description":"ship it"}]}
```

`Form.Value` in a reply is `string | number | boolean | []string` and is keyed
by `field.key`. `hidden: true` and `type: "external"` fields are not user input
and must not be rendered. `multiselect` maps to `[]string`, `boolean` to a JSON
bool, `integer` to an integer, `number` to a float, and everything else to a
string.

HTTP surface:

- `GET /api/session/{sessionID}/form` -> `200 {"data":[Form.Info,...]}` (the
  pending forms; clients recovering from an SSE gap re-read this).
- `POST /api/session/{sessionID}/form/{formID}/reply` with
  `{"answer":{"<fieldKey>":<value>}}` -> `204 No Content`.
- `DELETE /api/session/{sessionID}/form/{formID}` -> `204 No Content`.

Other lifecycle events you must tolerate: `session.reasoning.started|delta|ended`,
`session.step.failed`, `session.retry.scheduled`, `session.compaction.*`,
`permission.asked` / `permission.replied`, `filesystem.changed`,
`session.inbox.*`, `shell.created|exited`, `experimental.job.updated`.

#### Persisted message list

```http
GET /api/session/ses_.../message
```

```json
{"data":[
  {"id":"msg_...","time":{"created":1797016324338},"type":"idle","outcome":"succeeded"},
  {"id":"msg_...","time":{"created":...,"firstToken":...,"streamed":...,"completed":...},
   "type":"assistant","agent":"build",
   "model":{"id":"deepseek-v4.1-flash","providerID":"opencode-go","variant":"default"},
   "content":[{"type":"text","text":"PONG.","native":{"itemId":"msg_b840..."}}],
   "finish":"stop","native":{"responseId":"resp_ws_..."},
   "cost":0,"tokens":{"input":3738,"output":5,"reasoning":0,"cache":{"read":1408,"write":0}}},
  {"id":"msg_...","time":{"created":...},"text":"Reply with exactly: PONG. Do not use tools.","type":"user"},
  {"id":"msg_...","time":{"created":...},"type":"model-switched","model":{"id":"deepseek-v4.1-flash","providerID":"opencode-go"}}
],
 "cursor":{"previous":"...","next":"..."}}
```

Order defaults to newest first (`desc`). Assistant `content[]` parts are
`text` | `reasoning` | tool. Note the prompt response nests user text under
`payload.text`, while the persisted message stores it top-level as `text`.

#### Subscription usage limits

`GET /api/experimental/usage/limits` reports the OpenCode Go subscription
windows. `location[directory]=<abs>` is optional and only scopes the response's
`location` echo. Verified shape (v2.4.6):

```http
GET /api/experimental/usage/limits
```

```json
{
  "location": {"directory": "/abs/workdir"},
  "data": {
    "workspace": {"id": "wrk_...", "name": "Acme", "usageURL": "https://opencode.ai/usage"},
    "go": {
      "rolling": {"percent": 25, "limited": false, "resetsAt": 1797085000000},
      "weekly":  {"percent": 12, "limited": false, "resetsAt": 1797600000000},
      "monthly": {"percent": 8,  "limited": false, "resetsAt": 1799000000000}
    },
    "budgets": [
      {"id": "bud_...", "limit": 50, "spent": 12.5, "resetsAt": 1799000000000}
    ]
  }
}
```

- Percentages are **used** percent, not remaining; `limited: true` marks a
  window that has stopped serving requests.
- `data` is `null` when the server is not signed in to OpenCode Console.
  Treat that (and `503` when upstream is unavailable) as "no quota", never as a
  hard error: the local token/cost telemetry stays usable.
- `resetsAt` is epoch **milliseconds**. `budgets[].limit` / `spent` are USD.
- Cache the result briefly (60s is enough); do not poll per render.

### 1.7 OpenCode adapter gotchas

- Prompt is fire-and-forget. Do not block on its HTTP response for completion.
- Events are **server-wide and cross-location**: filter on `data.sessionID` and
  track `durable.seq` for gaps. **Exception:** `form.created` nests the session
  id under `data.form.sessionID`, not at `data.sessionID`.
- Form prompts must never be dropped when a subscriber queue is full: treat
  `form.*` like terminal events and evict the oldest frame. On reconnect,
  recover forms via `GET /api/session/{id}/form`.
- A turn waiting on a form is still running: do not abort it on the idle timer,
  and do not reconcile it as finished just because no terminal event arrived.
- SSE is documented as volatile: a slow consumer overflows and the stream fails;
  events during disconnection are missed. On (re)connect, reconcile via
  `GET /api/session/{id}/message`.
- A failed execution can carry `"error": {"name": ..., "message": ...}` (object,
  not string). Decode terminal `session.execution.*` events leniently: an
  optional-field decode error must never drop the terminal event.
- Use the SSE `types` filter to cut volume, but keep `session.execution.*`.
- HTTP Basic username must be `opencode`; password from `OPENCODE_PASSWORD`.
- Send `Accept: text/event-stream` for `/api/event` and read with no buffering.
- Interrupt only works in the process that owns the run.
- `/api/session/{id}/model` returns an empty 200 body — treat empty as success.
- All bodies are strict (`additionalProperties:false`); omit unknown fields.
- Timestamps are epoch **milliseconds**.
- `GET /api/experimental/usage/limits` is optional telemetry: `data: null`
  (signed out) and `503` (upstream down) are normal. Degrade to local usage
  aggregates instead of failing `/api/usage`.

---

## 2. Antigravity (`antigravity acp`) — ACP over stdio

### 2.1 Launch

```bash
antigravity acp [flags]
```

Relevant flags (from `--help`):

```
--agent <name>                  Agent for the ACP session
--app-data-dir <path>           default antigravity-cli   (must be RELATIVE)
--gemini-dir <path>             default .gemini          (may be absolute)
--add-dir <path>                repeatable workspace dir
--dangerously-skip-permissions  auto-approve tool permissions
--disable-telemetry
--login                         log in with Google interactively, then exit
--sandbox
--process-per-session
--stdio                         default transport
--worker                        internal
```

T3 Code's live invocation observed via `ps`:

```
antigravity acp \
  --gemini-dir /Users/<u>/.t3/userdata/providers/antigravity/<hash> \
  --app-data-dir antigravity-acp
```

**Critical gotcha:** `--app-data-dir` must be a *relative* path. An absolute path
fails session creation with:

```json
{"jsonrpc":"2.0","error":{"code":-32603,
 "message":"Failed to start Antigravity: language server failed to start: must not be absolute: /abs/path"},"id":2}
```

Run with a working directory you control, e.g. `cwd=<state dir>`,
`--app-data-dir antigravity-acp`. `--gemini-dir` may be absolute and contains
the Google OAuth state shared with T3.

### 2.2 Framing

- Transport: **stdio, newline-delimited JSON** (NDJSON), one complete JSON-RPC
  2.0 object per line, in both directions. No `Content-Length` headers.
- stdout is protocol-only; logs go to stderr and to `--log-file`.
- Go: read newline-delimited records without `bufio.Scanner`'s token cap (use
  `bufio.Reader.ReadSlice`/`ReadBytes` with a generous safety limit). Tool
  outputs can be several MB; a 4 MiB cap stops the reader and orphans the child.
  Serialize writes behind a mutex.
- The server sends **requests** toward the client (permission prompts) and
  **notifications** (`session/update`), not just responses. Your reader loop must
  dispatch on `method` + presence of `id`.

### 2.3 `initialize`

Request:

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{
  "protocolVersion":1,
  "clientCapabilities":{
    "fs":{"readTextFile":false,"writeTextFile":false},
    "terminal":false
  },
  "clientInfo":{"name":"acp-connector","version":"0.1.0"}
}}
```

Exact response (v1.5.27, this machine):

```json
{"jsonrpc":"2.0","id":1,"result":{
  "protocolVersion":1,
  "agentCapabilities":{
    "loadSession":true,
    "load_session":true,
    "promptCapabilities":{"image":true,"audio":true,"embeddedContext":true},
    "sessionCapabilities":{"resume":{},"close":{},"load":{},"list":{},"additionalDirectories":{},"fork":{}},
    "session_capabilities":{"resume":{},"close":{},"load":{},"list":{},"additionalDirectories":{},"fork":{}},
    "mcpCapabilities":{"http":true},
    "mcp_capabilities":{"http":true},
    "auth":{"logout":{}},
    "_meta":{"antigravity":{"tier":true,"systemPrompt":{"append":true},"autoReview":true}}
  },
  "agentInfo":{"name":"Antigravity ACP Server","version":"1.5.27"},
  "authMethods":[
    {"id":"oauth-personal","name":"Log in with Google","description":"Log in with your Google account"},
    {"id":"oauth-business","name":"Log in with Gemini Enterprise","description":"Log in with your Gemini Enterprise account"},
    {"id":"gemini-api-key","name":"Gemini API key","description":"Use an API key with Gemini Developer API"},
    {"id":"agent-platform","name":"Gemini Enterprise Agent Platform","description":"Use Gemini Enterprise Agent Platform (formerly Vertex AI) with Application Default Credentials"}
  ]
}}
```

Notes:

- `clientCapabilities` must only claim client methods the connector serves. It
  serves just `session/request_permission` and answers every other
  server→client request (`fs/*`, `terminal/*`, anything unknown) with
  `-32601 method not found`, so `fs` and `terminal` are sent as `false`.
  Verified live 2026-12-16 (Antigravity 1.5.30, `claude-agent-acp` 0.117.1)
  with `false`, `{}` and `true` alike: `initialize` and `session/new` succeed,
  and a turn that reads a file and runs a shell command completes through the
  agent's own tools (`tool_call` kinds `read` / `execute`, both `completed`).
  Neither agent sent an `fs/*` or `terminal/*` request in any variant; the only
  server→client request was `session/request_permission` (Antigravity only).
  The response below does not depend on `clientCapabilities`.
- Note the duplicated snake_case aliases (`loadSession`/`load_session`, etc.).
  Accept either; emit camelCase.
- `protocolVersion` is `1`.
- `authMethods` is always present. If the shared `--gemini-dir` already has
  OAuth state, no auth call is needed. Otherwise call:

```json
{"jsonrpc":"2.0","id":2,"method":"authenticate","params":{"methodId":"oauth-personal"}}
```

  An unknown method returns:

```json
{"jsonrpc":"2.0","error":{"code":-32602,"message":"Unsupported auth method: \"no-such-method\""},"id":2}
```

  (The interactive login is `antigravity acp --login`, which exits after login.)

### 2.4 `session/new`

Request:

```json
{"jsonrpc":"2.0","id":2,"method":"session/new","params":{
  "cwd":"/absolute/workdir",
  "mcpServers":[]
}}
```

`cwd` is required and absolute. `mcpServers` is required (may be empty).

Verified `mcpServers` shapes:

```json
[
  {"name":"probe-stdio","command":"/bin/cat","args":[],
   "env":[{"name":"FOO","value":"bar"}]},
  {"type":"http","name":"probe-http","url":"http://127.0.0.1:9/mcp",
   "headers":[{"name":"X-Test","value":"1"}]}
]
```

- stdio: `name`, `command`, `args`, `env` (array of `{name,value}`; **not** a map).
- http: `type:"http"`, `name`, `url`, `headers` (array of `{name,value}`).
- The server advertises `mcpCapabilities.http: true`; `sse` is also part of ACP.
- Unreachable servers did not fail `session/new`.

Response:

```json
{"jsonrpc":"2.0","id":2,"result":{
  "sessionId":"83477a4e-1855-4bfb-aa35-029ca6c3e349",
  "models":{
    "availableModels":[
      {"modelId":"gemini-4-neon-high","name":"Gemini 4 Neon (High)"},
      {"modelId":"gemini-4-neon-medium","name":"Gemini 4 Neon (Medium)"},
      {"modelId":"gemini-4-carbon-high","name":"Gemini 4 Carbon (High)"},
      {"modelId":"claude-opus-5-5-high","name":"Claude Opus 5.5 (High)"},
      {"modelId":"claude-sonnet-5-5-low","name":"Claude Sonnet 5.5 (Low)"}
    ],
    "currentModelId":"gemini-4-neon-high"
  },
  "modes":{
    "currentModeId":"default",
    "availableModes":[
      {"id":"default","name":"Default","description":"Ask before edits and commands, per your permission settings."},
      {"id":"accept-edits","name":"Accept edits","description":"Approve file edits in the workspace without asking."},
      {"id":"auto","name":"Auto","description":"Approve edits and safe commands; ask before irreversible actions."},
      {"id":"plan","name":"Plan","description":"Plan carefully before executing a task."}
    ]
  },
  "configOptions":[
    {"id":"model","name":"Model","category":"model","type":"select",
     "currentValue":"gemini-4-neon",
     "options":[{"value":"gemini-4-neon","name":"Gemini 4 Neon"},
                {"value":"claude-sonnet-5-5","name":"Claude Sonnet 5.5"}]},
    {"id":"thought_level","name":"Thinking Level","category":"thought_level","type":"select",
     "currentValue":"low",
     "options":[{"value":"low","name":"Low"},{"value":"medium","name":"Medium"},{"value":"high","name":"High"}]},
    {"id":"mode","name":"Mode","category":"mode","type":"select",
     "currentValue":"default",
     "options":[{"value":"default","name":"Default"},{"value":"plan","name":"Plan"}]}
  ],
  "_meta":{"antigravity":{"tier":{"name":"Google AI Pro","id":"g1-pro-tier",
           "upgradeUri":"https://antigravity.google/g1-upgrade"}}}
}}
```

Immediately after the response, the server also emits notifications:
`session/update` with `available_commands_update` and `usage_update`.

**Subscription tier (verified v1.5.27):** `session/new` exposes the plan under
`_meta.antigravity.tier`:

```json
"_meta":{"antigravity":{"tier":{"name":"Google AI Pro","id":"g1-pro-tier",
         "upgradeUri":"https://antigravity.google/g1-upgrade"}}}
```

There is **no live percentage quota RPC** in this version (`initialize` only
advertises `_meta.antigravity.tier: true`). Do not spawn an idle ACP child just
to fetch quota. Instead the adapter probes the signed-in CLI out of band with
`agy usage --json` (verified v1.5.30), after stripping `GEMINI_API_KEY`,
`GOOGLE_*`, `AGY_ACP_*`, and `GEMINI_HOME` so the probe cannot silently switch
to an API-key/Vertex account:

```json
{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
  {"name":"Gemini Models","buckets":[
    {"window":"5h","remaining_fraction":0.78,"reset_time":"2026-12-12T21:08:51Z"},
    {"window":"weekly","remaining_fraction":0.08,"reset_time":"2026-12-14T13:41:46Z"}
  ]}
]}}}
```

Map `5h` to a 5-hour window, `weekly` to a 7-day window, and
`usedPercent = (1 - remaining_fraction) × 100`. Cache the answer for 30 seconds
(failures included), and keep the tier snapshot when the CLI is missing, too
old, or signed out. A future ACP version may add `_meta.antigravity.quota` with
`rolling`/`weekly`/`monthly` or a `windows` array; parse it leniently when
present and prefer it over the CLI probe.

### 2.5 `session/prompt`

Request:

```json
{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{
  "sessionId":"83477a4e-...",
  "prompt":[{"type":"text","text":"Run bash: echo ACP_TOOL_7."}]
}}
```

The response arrives only when the turn ends:

```json
{"jsonrpc":"2.0","id":4,"result":{
  "stopReason":"end_turn",
  "usage":{"inputTokens":6323,"outputTokens":135,
           "cachedReadTokens":22951,"cachedWriteTokens":0,
           "thoughtTokens":0,"totalTokens":29409}}}
```

`stopReason` values observed: `end_turn`, `cancelled`. ACP also defines
`max_tokens` and `refusal`.

Prompt content blocks: `{"type":"text","text":...}` plus one image block per
attachment. Images carry raw base64 in `data` (not a data URI) and the MIME type
in `mimeType`; `promptCapabilities.image: true` was observed in §2.3:

```json
{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{
  "sessionId":"83477a4e-...",
  "prompt":[
    {"type":"text","text":"What is in this screenshot?"},
    {"type":"image","data":"<raw-base64>","mimeType":"image/png"}
  ]
}}
```

Audio and embedded resources are also supported per `promptCapabilities`.

### 2.6 `session/update` notifications

All streaming is notifications, never responses:

```json
{"jsonrpc":"2.0","method":"session/update","params":{
  "sessionId":"83477a4e-...",
  "update":{"sessionUpdate":"<kind>", "...":"..."}}}
```

Kinds observed:

```json
{"sessionUpdate":"session_info_update","title":"Execute Bash Command ACP_TOOL_7"}

{"sessionUpdate":"usage_update","used":14676,"size":1000000}

{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ACP_TOOL"}}
{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"_7"}}

{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"I'm going"}}

{"sessionUpdate":"tool_call","toolCallId":"toolu_vrtx_...","name":"run_command",
 "args":{"CommandLine":"echo ACP_TOOL_7","WaitMsBeforeAsync":5000,"toolSummary":"Echo test"},
 "status":"in_progress","kind":"execute","title":"echo ACP_TOOL_7",
 "rawInput":{"CommandLine":"echo ACP_TOOL_7","WaitMsBeforeAsync":5000,"toolSummary":"Echo test"}}

{"sessionUpdate":"tool_call_update","toolCallId":"toolu_vrtx_...","name":"run_command",
 "args":{"CommandLine":"echo ACP_TOOL_7","WaitMsBeforeAsync":5000,"toolSummary":"Echo test"},
 "status":"completed","kind":"execute","title":"echo ACP_TOOL_7",
 "rawOutput":{"output":"Command exited with code 0.\n\nCommand output:\nACP_TOOL_7\r\n","exit_code":0},
 "content":[{"type":"content","content":{"type":"text","text":"Command exited with code 0.\n\nCommand output:\nACP_TOOL_7\r\n"}}]}

{"sessionUpdate":"config_option_update","configOptions":[ ...same shape as session/new... ]}

{"sessionUpdate":"current_mode_update","currentModeId":"plan"}

{"sessionUpdate":"available_commands_update","availableCommands":[
  {"name":"goal","description":"Run until the specified goal is completely finished."},
  {"name":"plan","description":"Plan carefully before executing a task."}
]}
```

Tool-call gotchas:

- `tool_call_update.status`: `pending` → (permission) → `in_progress` →
  `completed` | `failed`.
- `args` is tool-specific and uses **PascalCase** keys (`CommandLine`,
  `WaitMsBeforeAsync`, `NotificationTimeoutSeconds`, `toolSummary`). Do not
  assume camelCase.
- `content` on `tool_call_update` is an array of wrapper objects:
  `[{"type":"content","content":{"type":"text","text":"..."}}]` (note the double
  nesting).
- Text deltas are incremental chunks; concatenate `agent_message_chunk.content.text`
  per turn. Thought chunks are separate (`agent_thought_chunk`).

#### Native subagent tool updates

Antigravity can fan work out to its own subagents. The parent session sees the
whole lifecycle:

1. The parent calls `invoke_subagent`. `args` carries `Role`, `TypeName`,
   `Prompt`, and `Model` (PascalCase, like other ACP tool args):

   ```json
   {"sessionUpdate":"tool_call","toolCallId":"toolu_vrtx_invoke",
    "name":"invoke_subagent","status":"in_progress",
    "args":{"Role":"Explorer","TypeName":"explore","Prompt":"Map the repo","Model":"gemini-4-neon-high"}}
   ```

   Its completion output contains the subagent's conversation id (a UUID),
   commonly as `conversationId` / `conversation_id` JSON:

   ```json
   {"sessionUpdate":"tool_call_update","toolCallId":"toolu_vrtx_invoke",
    "name":"invoke_subagent","status":"completed",
    "content":[{"type":"content","content":{"type":"text",
      "text":"{\"conversationId\":\"123e4567-e89b-12d3-a456-426614174000\"}"}}]}
   ```

2. Every tool the subagent runs arrives on the **parent** session as a normal
   `tool_call` / `tool_call_update`, but `toolCallId` is prefixed with the
   subagent's UUID:

   ```json
   {"sessionUpdate":"tool_call","toolCallId":"123e4567-e89b-12d3-a456-426614174000:call_1",
    "name":"read_file","status":"in_progress","args":{"Path":"README.md"}}
   ```

   Split on the **first** `:`; the left side is the subagent UUID, the right
   side is the call-local id. These prefixed calls belong to the subagent, not
   to the parent's flat tool list.

3. `manage_subagents` uses the same prefixed convention for its own calls;
   its completion `args.Action` is `kill` (with a target conversation id) or
   `kill_all`, after which those subagents are cancelled.

### 2.7 Permissions (server → client request)

With `default`/`plan` mode (no `--dangerously-skip-permissions`), the agent sends
a request and blocks:

```json
{"jsonrpc":"2.0","method":"session/request_permission","id":"1","params":{
  "sessionId":"83477a4e-...",
  "toolCall":{
    "sessionUpdate":"tool_call","toolCallId":"toolu_vrtx_...",
    "name":"run_command",
    "args":{"CommandLine":"echo PERM_TEST","WaitMsBeforeAsync":3000,"toolSummary":"Echo test string"},
    "status":"pending","kind":"execute","title":"echo PERM_TEST",
    "rawInput":{...}},
  "options":[
    {"optionId":"allow","name":"Allow","kind":"allow_once"},
    {"optionId":"deny","name":"Deny","kind":"reject_once"}
  ]}}
```

Reply, echoing the **same id** (here a string, `"1"` — ids are not required to be
numeric):

```json
{"jsonrpc":"2.0","id":"1","result":{"outcome":{"outcome":"selected","optionId":"allow"}}}
```

Other ACP outcomes are `{"outcome":"cancelled"}`. The request id space is
separate from client request ids, but ids can collide numerically; match on the
raw id value and direction.

### 2.8 Cancel

`session/cancel` is a **notification** (no `id`, no response):

```json
{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"83477a4e-..."}}
```

Observed effect:

- Running tool call emits `tool_call_update` with `status:"failed"`.
- The pending `session/prompt` request resolves normally with
  `{"stopReason":"cancelled","usage":{...}}`.

### 2.9 Model and mode selection

Two working mechanisms:

**A. `session/set_model`** (accepts the suffixed variant ids from
`models.availableModels`):

```json
{"jsonrpc":"2.0","id":3,"method":"session/set_model",
 "params":{"sessionId":"83477a4e-...","modelId":"claude-sonnet-5-5-low"}}
-> {"jsonrpc":"2.0","id":3,"result":{}}
```

Followed by `config_option_update` (and, when relevant, `usage_update`) with
`model.currentValue = "claude-sonnet-5-5"` and
`thought_level.currentValue = "low"`. The suffix is normalized into a base model
plus a thinking level.

**B. `session/set_config_option`** (base ids and non-model settings):

```json
{"jsonrpc":"2.0","id":10,"method":"session/set_config_option",
 "params":{"sessionId":"83477a4e-...","configId":"model","value":"claude-sonnet-5-5"}}
-> {"jsonrpc":"2.0","id":10,"result":{"configOptions":[ ...updated array... ]}}

{"jsonrpc":"2.0","method":"session/set_config_option",
 "params":{"sessionId":"...","configId":"thought_level","value":"high"}}

{"jsonrpc":"2.0","method":"session/set_config_option",
 "params":{"sessionId":"...","configId":"mode","value":"plan"}}
```

`mode` changes additionally emit `current_mode_update` (and an
`available_commands_update` may follow, e.g. in plan mode).

Model-id gotcha: `availableModels` uses variant ids
(`claude-sonnet-5-5-low|medium|high`, `gemini-4-neon-high|xhigh|medium|low`),
while `configOptions[model].options` uses base ids (`claude-sonnet-5-5`,
`gemini-4-neon`) and exposes reasoning via `thought_level`. If your Go adapter
shows a single model picker, use `set_model` with the variant id; if it shows
model + thinking level separately, use `set_config_option` on `model` and
`thought_level`.

### 2.10 ACP adapter gotchas

- `--app-data-dir` **must be relative**; absolute fails with JSON-RPC -32603.
- NDJSON only; stdout must be read line-by-line with a large buffer.
- Handle server-initiated `session/request_permission` requests and reply, or
  tool calls hang forever in default/plan mode.
- Reply `-32601` to every other server-initiated request at once, and keep
  `clientCapabilities.fs`/`terminal` false until those methods are served
  (§2.3).
- `session/cancel` is a notification; completion is the pending prompt's
  `result.stopReason` (`"cancelled"`), not an error.
- `session/new` emits `available_commands_update` and `usage_update` before the
  first prompt; ignore or surface them but don't mistake them for turn output.
- Duplicated camelCase/snake_case capability fields exist; accept both.
- `sessionId` is a UUID (not prefixed).
- Multiple concurrent prompts on one session are not a thing: serialize turns
  per session.
- To shut down cleanly, close stdin then SIGTERM, then SIGKILL; signal the whole
  process group (start with `Setpgid`) so `--process-per-session` workers die
  with the parent. Reap with `cmd.Wait` for the child's whole lifetime.

## 3. Codex App Server (CLI 0.164.0)

Verified using the local CLI's generated v2 schema and a live two-turn
ChatGPT session. Run `codex app-server generate-json-schema --out <dir>`
to inspect the installed protocol.

- Spawn `codex app-server -c 'model_provider="openai"'` over stdio. Each
  newline-delimited JSON request has an integer id, method and params.
  Send `initialize` with clientInfo, then the `initialized` notification.
- Require `account/read` to return `account.type == "chatgpt"` before listing
  models or starting a conversation. Read `model/list` pages via nextCursor,
  using the model and displayName fields from visible data entries.
  CLI 0.177.4 advertises each model’s supportedReasoningEfforts[].reasoningEffort
  and defaultReasoningEffort. Pass the selected value as effort in turn/start
  on both new and resumed threads, and pass the selected model on turn/start
  as well when it is not empty or `default` so mid-thread model switches take
  effect on resumed threads. Keep the model field free of picker suffixes.
- Use `thread/start` or `thread/resume` with cwd, modelProvider=openai,
  sandbox=danger-full-access, approvalPolicy=never and optional model. Resume
  takes threadId and excludeTurns=true. Save the returned thread.id.
- MCP servers are passed as `config.mcp_servers.<name>.url` on
  `thread/start` and `thread/resume` (the connector registers `acp-connector`
  with its local `/mcp` URL); omit `config` entirely when no MCP URL is
  configured.
- `turn/start` takes threadId and input entries of type text (text) or
  localImage (path). Match notifications to the returned turn.id.
  Stream `item/agentMessage/delta`, handle tool items via `item/started`
  and `item/completed`, and read `thread/tokenUsage/updated`. The first
  total minus last is the pre-turn usage baseline. `TokenUsageBreakdown`
  includes `cacheWriteInputTokens`; reporting it must include that field.
- Notifications can arrive before the response to an RPC call (for example
  `item/agentMessage/delta` while `turn/start` is answering). Queue them with
  fixed frame and byte bounds and let the turn stream consume them in order.
  Coalesce matching streaming deltas and replace disposable snapshots such as
  `account/rateLimits/updated`; if critical frames still exceed the bounds,
  fail explicitly rather than returning a truncated successful turn. Terminal
  `error`, `thread/status/changed` and `turn/completed` notifications queued
  before `turn/start` belong to the previous turn and are discarded. After
  `turn/start` returns the new `turn.id`, keep frames once a `turn/started` or
  a frame carrying that turn id appears, dropping only pre-turn terminals or
  terminals explicitly belonging to a different turn. Otherwise stale `idle`
  can turn a partial EOF into a false success, while fast new turns and
  immediate errors must not be discarded.
- **`idle` is a precursor, not a terminal signal.** `thread/status/changed`
  with `status.type == "idle"` arrives *before* `turn/completed` on every
  observed turn, so ending the turn there looks harmless — but a following
  `turn/completed` can carry `status: "failed"` or `"interrupted"`, and
  returning on `idle` reports that failure as success. Wait for
  `turn/completed`, bounded by a watchdog (~3s, then close stdin) so a turn
  that never sends one cannot block the reader forever.
- `systemError` **is** terminal and has no `turn/completed` on the auth and
  transport failure paths; fail with the last `error` message. Stream
  non-final token/context usage on every `thread/tokenUsage/updated` so the UI
  context meter moves live, and emit the single `Final: true` usage snapshot on
  whichever terminal path actually ends the turn.
- `error` notifications carry `{error:{message}, willRetry}` retry progress
  (`Reconnecting... 2/5`). `willRetry == false` is fatal. Keep the last
  message: it is the only explanation attached to a later `systemError`.
  `warning` and `mcpServer/startupStatus/updated` are noise.
- Item payloads are a union with polymorphic fields. `item.content` is an
  array of strings on `reasoning` items but an array of objects on
  `userMessage` items, so decoding every item into one struct fails the turn.
  Decode those fields as raw JSON. Item types observed: userMessage,
  agentMessage, reasoning, commandExecution, fileChange, mcpToolCall,
  webSearch, plan, collabAgentToolCall, subAgentActivity. Normalize tool items
  for both parent tools and child subagent tools: `commandExecution` →
  `run_command` (unwrap leading `/bin/zsh -lc '...'` or `/bin/sh -c '...'`),
  `fileChange` → `edit_file` (unique `changes[].path` joined by comma),
  `mcpToolCall` → `call_mcp_tool` (`server/tool`, else tool or server), and
  `webSearch` → `web_search` (`query`, action query, action URL, then
  `Web search`). Parent completed tools persist `toolName: summary` rows.
  An in-flight `mcpToolCall` (between `item/started` and its matching
  `item/completed`) suppresses the turn idle timeout, so long blocking MCP
  calls such as `delegate_task`/`wait_tasks` do not abort the turn.
- Reasoning streams as `item/reasoning/summaryTextDelta` (human-readable) and
  `item/reasoning/textDelta` (raw). Prefer the summary and use the text only
  when no summary was seen for that item. Not every model emits summaries:
  gpt-6.1-sol at effort=high emitted none. The completed reasoning item
  repeats the same `summary`/`content`; emit only the tail that did not
  already stream, never the whole body again.
- Subagents appear as `collabAgentToolCall` (with `receiverThreadIds` and
  `agentsStates`) and `subAgentActivity` (with `agentThreadId`). Key the card
  on the agent thread id, not on the collab call id, or every follow-up call
  duplicates the card. The agent thread id is a real Codex thread id. A
  completed `collabAgentToolCall` only means the call (spawnAgent/sendInput)
  finished, not that the subagent did: derive per-agent terminal status from
  `agentsStates[agentId].status`, a completed `closeAgent`, or a
  `failed`/`interrupted` call, otherwise keep the agent `running`.
- `account/rateLimits/updated` streams during a turn and
  `account/rateLimits/read` returns the same snapshot on demand:
  `primary`/`secondary` windows with `usedPercent`, `windowDurationMins`
  (300 and 10080 on a Plus plan) and `resetsAt` in **unix seconds**, while the
  UI compares milliseconds. `planType` is the subscription name. When both
  top-level windows are absent, read `rateLimitsByLimitId`, preferring the
  `"codex"` key, else sorted keys.
- Attachments: `localImage` with an absolute `path` is accepted by
  `turn/start` even though the generated schema only advertises `url` and
  `fileId`. A `data:` URL also works.
- Cancellation: write `turn/interrupt` with threadId and turnId, allow up to
  ~1s for the server to persist the partial rollout, but stop waiting as soon
  as the turn stream finishes, then kill the process group. A thread
  interrupted this way resumes correctly on the next turn. Capture up to 4 KiB
  of bounded stderr and append its trimmed tail to an unexpected close error
  for crash diagnostics.
- `thread/resume` failures are not interchangeable. Only a vanished thread
  is safe to recover from by starting a new one: CLI 0.164.0 reports
  `no rollout found for thread id <id>` (code -32600) for a deleted, archived,
  or never-persisted thread. Re-inject the bounded transcript prefix from the
  connector's SQLite history before the fresh thread's first turn. Every other
  resume error — `invalid session id`, `-32603 internal error`, a thread busy
  in another client — must surface: falling back silently starts a fresh
  thread and drops the conversation.
- Process pool: keep a 1-slot warm app-server process after a clean turn
  (checkout/checkin resets the turn target and pending frames, drains stale
  frames, and discards failed, cancelled, or idle-closed processes); an idle
  timer closes it after 2 minutes so idle RAM returns to zero while follow-up
  turns skip the cold spawn plus `initialize`/`account/read` tax. A single
  persistent stdout reader goroutine per process owns `bufio.Scanner.Scan()` so
  the warm process can be reused across turns; its buffer is capped at 8 MiB,
  so a longer line fails the turn; a dead cached process is
  replaced once on a pre-turn transport failure.
- Close stdin when discarding a process or after idle reaping; a clean turn
  returns the process to the warm pool instead. Unsupported server requests
  receive error -32601.

## 4. Claude Code (`claude-agent-acp`) — ACP over stdio

**Status:** captured live from `claude-agent-acp` 0.117.1 on 2026-12-15, both
signed out and signed in (Claude Pro, `haiku`), including permissions, tool
updates, usage, cost and quota.

### 4.1 Install, launch and auth

- `npm i -g @agentclientprotocol/claude-agent-acp` (Node ≥ 22). The older
  `@zed-industries/claude-code-acp` (`claude-code-acp`) and
  `@zed-industries/claude-agent-acp` names are deprecated; the connector still
  detects `claude-code-acp`.
- Launch with **no arguments**; it serves ACP v1 NDJSON on stdin/stdout and logs
  to stderr. No `--app-data-dir`. The process exits when stdin closes.
- The npm bin is a `#!/usr/bin/env node` script: `node` must be on the child's
  PATH. The connector prepends the binary's directory to PATH (nvm and Homebrew
  install node next to global npm bins).
- The adapter bundles the Claude Agent SDK's native Claude Code binary; no global
  `claude` is required. `CLAUDE_CODE_EXECUTABLE` overrides it (≥ 2.1.328).
- Sign-in is out of band: `claude-agent-acp --cli auth login --claudeai`
  (subscription) or `--cli auth login --console` (API billing). These are the
  terminal auth methods in the source, but live `initialize` returned
  `"authMethods": []`. `claude-agent-acp --cli auth status` prints
  `{"loggedIn": ...}` JSON. Signed out, `initialize` and `session/new` still
  succeed (followed by `_auth/status_update {"state":"unauthenticated"}`
  notifications) and the turn fails on `session/prompt`:

  ```json
  {"jsonrpc":"2.0","id":4,"error":{"code":-32000,"message":"Authentication required"}}
  ```

### 4.2 `initialize`

`agentCapabilities`: `loadSession: true`, `promptCapabilities.image: true`,
`mcpCapabilities.http: true` (also `sse`). The generic capability negotiation in
§2.3 applies unchanged: with `fs`/`terminal` false (or `{}`) the adapter reads
files and runs commands with Claude Code's own tools and sends no `fs/*` or
`terminal/*` requests (verified 2026-12-16, 0.117.1).

### 4.3 `session/new` and model selection

The response has `sessionId`, `modes`, and `configOptions`; there is **no**
top-level `models`, and `session/set_model` returns
`{"code":-32601,"message":"\"Method not found\": session/set_model"}`.
Observed `configOptions` (all `type:"select"`):

| id | category | values |
|---|---|---|
| `model` | `model` | `default` (Opus), `opus`, `claude-fable-5-2[1m]`, `sonnet`, `haiku` |
| `effort` | `thought_level` | `default`, `low`, `medium`, `high`, `xhigh`, `max` (same list for every model) |
| `fast` | `speed` | `off`, `on` |
| `ultracode` | `model_config` | `off`, `on` |
| `mode` | `mode` | `default`, `acceptEdits`, `plan`, `auto`, `bypassPermissions` |

```json
{"id":"model","name":"Model","category":"model","type":"select","currentValue":"default",
 "options":[{"value":"default","name":"Default (recommended)","description":"Opus"},
            {"value":"haiku","name":"Haiku 5.5","description":"..."}]}
```

The effort value **survives a model change**, so a client that drops effort
must set it back to `default` explicitly.

Entries may also be groups without `value` whose own `options` hold entries;
flatten them. Switch with:

```json
{"method":"session/set_config_option","params":{"sessionId":"...","configId":"model","value":"opus"}}
-> {"result":{"configOptions":[...]}}
```

New sessions start in `currentModeId: "auto"`, where Claude's own classifier
decides permissions and can refuse actions without asking the client. The
connector sets `configId:"mode"` to `bypassPermissions` on every new or loaded
session (override with `CLAUDE_ACP_MODE`) to match Antigravity's full access;
`session/set_mode {sessionId, modeId}` also works and returns `{}`.

`mcpServers` http entries take `headers` as an array of `{name,value}`; the
connector's `{type:"http",name,url,headers:[]}` shape (§2.4) is accepted.

### 4.4 Permissions

Sent in `default` mode (never in `bypassPermissions`). Observed for a `Write`:

```json
{"jsonrpc":"2.0","id":0,"method":"session/request_permission","params":{
  "toolCall":{"toolCallId":"toolu_01...","name":"Write","status":"pending",
    "rawInput":{"file_path":"/abs/a.txt","content":"ok\n"},"title":"Write a.txt","kind":"edit",
    "content":[{"type":"diff","path":"/abs/a.txt","oldText":null,"newText":"ok\n"}]},
  "options":[{"optionId":"allow-once","name":"Yes","kind":"allow_once"},
             {"optionId":"allow-with-updates","name":"Yes, allow all edits during this session","kind":"allow_always"},
             {"optionId":"reject","name":"No","kind":"reject_once"}]}}
```

Note the numeric id `0`. Options are always `allow-once` and `reject`,
sometimes `allow-with-updates`, plus `exit-plan-*` choices on ExitPlanMode. The ids are **not** `allow`, and an id that was not offered is
rejected, so pick the first `allow_once`/`allow_always` option. Any outcome
other than `{"outcome":{"outcome":"selected","optionId":...}}` aborts the tool.

### 4.5 `session/update`

Observed kinds: `agent_message_chunk` (with `messageId`), `tool_call`,
`tool_call_update`, `usage_update`, `current_mode_update`,
`session_info_update` (`title`), `available_commands_update`; per the source
also `agent_thought_chunk`, `plan`, `config_option_update`.

Tool calls open with a **placeholder** and fill in later:

```json
{"sessionUpdate":"tool_call","toolCallId":"toolu_01...","name":"Write","rawInput":{},
 "status":"pending","title":"Preparing file…","kind":"edit","_meta":{"claudeCode":{"toolName":"Write"}}}
{"sessionUpdate":"tool_call_update","toolCallId":"toolu_01...","rawInput":{"file_path":"/abs/a.txt"},"title":"Write a.txt"}
{"sessionUpdate":"tool_call_update","toolCallId":"toolu_01...","status":"completed","rawOutput":"File created successfully at: ..."}
```

Arguments are in `rawInput` (not `args`). Bash opens with title `"Terminal"`.
MCP tools are named `mcp__<server>__<tool>`.

`usage_update` streams `used`/`size` (context; `size` 1000000 for haiku) many
times per turn, with `_meta["_claude/model"]` and sometimes
`_meta["_claude/rateLimit"]`. The last one adds
`cost: {"amount": 0.00800877, "currency": "USD"}`.

`session/prompt` result:

```json
{"stopReason":"end_turn","usage":{"inputTokens":4,"outputTokens":107,
 "cachedReadTokens":31357,"cachedWriteTokens":37570,"totalTokens":69038},
 "_meta":{"quota":{"token_count":{...},"model_usage":[{"model":"claude-haiku-5-5",...}]}}}
```

### 4.6 Account notifications (not `session/update`)

```json
{"method":"_auth/status_update","params":{"authStatus":{"kind":"account","label":"Claude Pro","account":{...}}}}
{"method":"quota/status_update","params":{"pools":[
  {"poolId":"plan","label":"Plan usage","state":"available","meters":[
    {"meterId":"five_hour","label":"5-hour limit","usedPercent":18.9,"window":"PT5H","resetsAt":"2026-12-15T14:10:00.000Z","status":"ok"},
    {"meterId":"seven_day","label":"Weekly limit","usedPercent":2.5,"window":"P7D","resetsAt":"2026-12-18T21:00:00.000Z"}]},
  {"poolId":"extra_usage","state":"unavailable","meters":[]}]}}
```

The first `quota/status_update` (before any turn) omits `usedPercent`. The
connector keeps only the plan label and the meters; the `account` object
(email, organization) is ignored.

#### Out-of-band usage probe (verified 2026-12-15)

`claude-agent-acp` advertises `quota: {}` in `initialize` and serves the
`quota/status` JSON-RPC request, but its `QuotaStatusReporter` reads percentages
through a live session query (`usage_EXPERIMENTAL_MAY_CHANGE_DO_NOT_RELY_ON_THIS_API_YET`).
With no session it has no query, so it cannot answer with percentages before a
turn; spawning a Claude session just to probe also costs ~150 MB. The connector
therefore probes Anthropic's OAuth usage endpoint out of band.

- **Credentials:** Claude Code stores its login as a generic password in the
  macOS login keychain, service `Claude Code-credentials` (JSON:
  `claudeAiOauth.accessToken`, `subscriptionType`, `rateLimitTier`; refresh
  tokens and account identity are ignored). On disk the same JSON lives at
  `$CLAUDE_CONFIG_DIR/.credentials.json` or `~/.claude/.credentials.json`.
  Read it only in-process; never log or return the token. `security
  find-generic-password -s "Claude Code-credentials" -w` reads the keychain
  without CGO; bound it with a short timeout and fall back to the file.
- **Request:** `GET https://api.anthropic.com/api/oauth/usage?skip_spend=1`
  with headers `Authorization: Bearer <accessToken>`,
  `anthropic-beta: oauth-2025-04-20`, `anthropic-version: 2023-06-01`,
  `Accept: application/json`. Timeout 5s, response body capped at 1 MiB.
- **Response:** percentages are `usedPercent` (0–100), not remaining.
  `five_hour` and `seven_day` carry `utilization`,
  `utilization_precise` (prefer when present), `resets_at` (RFC 3339 with
  offset), and optional `locked_reason`. Optional model windows are
  `seven_day_opus` / `seven_day_sonnet`. When both top-level windows are null,
  fall back to `limits[]` entries `kind: "session"` (5-hour) and
  `kind: "weekly_all"` (weekly), using `percent_precise ?? percent`.
  `usedPercent >= 100` or a non-empty `locked_reason` marks the window limited.
- **Plan label:** derive from `subscriptionType` (with `rateLimitTier ==
  "max_20x"` naming Max as Ultra), matching the adapter's `planLabel`:
  title-case each word, prefix `Claude` once. The usage link is
  `https://claude.ai/settings/usage`.
- **Caching and degradation:** cache the probe (including failures/signed-out
  results) for 30s per provider instance so `/api/usage` polls do not hit the
  keychain or upstream repeatedly. Signed out, missing credentials, non-200,
  malformed JSON, or network failure return no quota (`nil`) without failing
  `/api/usage`. The live snapshot supplies plan + windows to both `Quota()` and
  `Tier()`; no turn or ACP child is started.

### 4.7 Cancel

`session/cancel` works as in §2.8, but a long shell command may already have
been moved into a Claude Code background task: the prompt then resolves
`stopReason:"end_turn"` immediately and the background shell keeps running
until it finishes or the adapter's per-session Claude Code process exits
(idle reap, daemon shutdown). Observed with `sleep 45`.

### 4.8 Session close and reload (memory)

Each open session is its own Claude Code process (~150–170 MB RSS observed;
the adapter itself ~30–50 MB). `initialize` advertises
`sessionCapabilities.close: {}`:

```json
{"method":"session/close","params":{"sessionId":"..."}} -> {"result":{}}
```

The session's process exits. A prompt on a closed session fails with
`{"code":-32002,"message":"Resource not found","data":{"sessionId":"..."}}`.
`session/load {sessionId, cwd, mcpServers}` restores it (replaying history as
`user_message_chunk` / `agent_message_chunk` updates before the response, which
carries `modes` and `configOptions` with the session's saved model and effort
`currentValue`s); the mode resets to `auto`, so the connector reapplies its
mode, and it reads the model/effort switch from these `configOptions`, since a
fresh process has not seen `session/new` (`session/set_model` is -32601).
`session/load` also works from a **new adapter process** after the old one
exited (verified across a daemon restart, ~240 ms), so saved ids stay valid. The connector closes the
`/api/models` probe session immediately and any session idle for 3 minutes.

## 5. Connector subagent timing

The connector adds `startedAt` and, on completion, `finishedAt` to
`subagent_update` SSE events, entries in `activeTurn.subagents` and persisted
subagent cards. Both are optional Unix timestamps in milliseconds. Delegated
tasks start at reservation and mirrored sessions start at child creation.
Older cards may omit both fields.
