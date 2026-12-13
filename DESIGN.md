# acp-connector — UI Design

**Status:** locked. This document is the single source of truth for the embedded web UI (`web/`). It describes the intended design, not the current implementation state. Keep it in sync when a deliberate visual decision changes.

Dark monochrome tooling: crisp near-black charcoal surfaces, neutral white/grey ink, and a monochrome white primary accent (`#ededef`), with colour reserved strictly for semantic status signals (emerald/sage for running/connected, amber/warn for queued/waiting/quota attention, danger red for errors/failed). Still no AI glow, no glassmorphism, no decorative gradients, no purple/indigo/violet/blue accents.

---

## 1. Palette

Dark monochrome only. Every surface is a layered near-black charcoal — never blue-gray, never pure black or white.

| Token | Value | Role |
| --- | --- | --- |
| `--bg` / `--canvas` | `#111113` | App background, timeline canvas |
| `--sidebar` | `#151517` | Sidebar, drawer chrome |
| `--surface` (alias `--raise`) | `#1b1b1e` | Cards, composer dock, popovers |
| `--surface-2` (alias `--raise-2`) | `#232327` | Raised rows, hover wells, inputs |
| `--code-bg` | `#0e0e10` | Code blocks and mono wells |
| `--text` | `#ededef` | Primary text |
| `--dim` | `#98989f` | Secondary text, metadata |
| `--faint` | `#82828c` | Timestamps, placeholders, disabled |
| `--accent` | `#ededef` | Monochrome primary action, active/focus emphasis |
| `--sage` / `--emerald` | `#6ec89b` | Success, connected, running |
| `--warn` | `#d9a959` | Warning, queued, waiting, quota attention |
| `--danger` | `#df6b6b` | Errors, destructive, failed, stopped |

Supporting rules:

- Borders are subtle translucent white (`--line: rgba(255, 255, 255, 0.07)`, `--line-strong: rgba(255, 255, 255, 0.13)`).
- Text on accent fills is `--accent-ink` (`#111113`), not white.
- **Forbidden:** purple, indigo, violet, blue accents; neon/glow shadows; rainbow gradients. Color is signal, not decoration.
- Status dots use sage = running/connected, amber = queued/waiting, danger = failed/stopped, faint = idle.

---

## 2. Typography

- **Sans:** `-apple-system, "SF Pro Text", system-ui, sans-serif`. UI and prose. No serif anywhere.
- UI labels use sentence case in sans-serif (no forced uppercase), with one exception: `10px` uppercase micro labels with wide tracking are allowed for the sidebar's section label only.
- Monospace (`--mono`) is reserved for code, file paths, model IDs, and tabular numbers (`tabular-nums`).
- Baseline UI text `12–13px`; timeline prose `14px / 1.6`; code `12.5px / 1.55`. Compact, not cramped.
- Titles are single-line with ellipsis; never wrap sidebar or topbar titles.
- Weight carries hierarchy more than size: `500` for titles and actions, `400` for body, `600` only for the active thread or a primary button.

---

## 3. Shape, Depth, Motion

- Radii: `8px` controls, `10px` cards/composer/dock, `999px` pills/dots. Nothing above `10px`.
- Shadows: restrained, neutral-black, low spread. Depth comes from surface steps and 1px borders first; shadow is the last resort.
- Motion: `120ms ease-out` for hover, press, open/close, and drawer slides. No bounce, no spring, no looping animation except a single live indicator pulse.
- Respect `prefers-reduced-motion: reduce`: disable non-essential transitions, keep state changes instant.

---

## 4. Layout

```
┌──────────────┬──────────────────────────────────────────────┐
│  sidebar     │  topbar 44px                                 │
│  400px       ├──────────────────────────────────────────────┤
│              │        reading column 640px                  │
│  projects    │        messages, 16px gaps                   │
│  threads     │                                              │
│              │        ┌ composer dock ─────────────┐         │
│              │        └─────────────────────────────┘         │
└──────────────┴──────────────────────────────────────────────┘
                                       drawers slide from right
```

### Sidebar — `400px`

- Brand mark (geometric two-dot logo SVG) + `acp-connector` in the sidebar header.
- `16px` horizontal inset, `36px` search and "New thread" controls, `14px` thread titles: the sidebar reads at the wider, roomier scale of the design reference rather than the dense `260px` version.
- Responsive width steps: `400px` above `1400px`, then `360px` / `320px` / `280px` at `1400` / `1180` / `980px`, and the overlay drawer (`min(82vw, 300px)`) at `768px` and below. The reading column keeps at least ~600px on desktop.
- Thread search field under the header: `36px`, inset charcoal, magnifier, the platform shortcut hint (`⌘K` / `Ctrl+K`) between the icon and the placeholder "Search threads…". Filtering is client-side over title, cwd, repo and worktree branch; `⌘K` focuses it (expanding a collapsed sidebar first), `Esc` clears and blurs, and a zero-result query shows one quiet note.
- Full-width "New thread" button with its platform shortcut hint (`⌘N` / `Ctrl+N`, hidden on touch/mobile).
- Collapsible via header toggle and `⌘B` / `Ctrl+B`; collapsed state persists.
- One flat **Recents** list (micro uppercase label), most recently updated first — no repo/CWD headings between rows.
- Thread rows: single line, full-width title, one status dot before the title (sage pulsing = running, amber = waiting on your answer, dim = subagent, danger red = failed, neutral = idle — never text badges; the tooltip/aria-label carries the word), relative time always visible at the right edge, and the worktree branch pill only on hover/focus/active (always on touch).
- Resolved threads collapse into a `Resolved threads (24)` toggle pinned below the stretching `flex: 1` list, so it never scrolls away; when popped up, resolved rows appear in their own scroll area directly above the toggle, capped at half the sidebar height. The toggle carries the only resolved count, inline as plain tabular text — no pill/badge and no second tally in the Recents label.
- No per-row action clutter; rename/delete live in a row context menu.
- **Usage line:** the pinned toggle sits above one quiet footer line at the very bottom: a neutral dot, provider name and remaining quota per provider, with no separator glyph (`● OpenCode 5% left   ● ACP 0% left`). Quota is informational here and never colored amber/red; the dot stays faint. It is a click target for the Usage drawer, hidden when no provider reports quota. Quota no longer lives in the topbar; connection state lives behind the topbar overflow trigger. RSS and provider chips belong in the Usage drawer header.

### Topbar — `44px`, single row

- Left: a **repo / branch / thread breadcrumb** — `acp-connector / ⎇ main / thread title`. Repo and branch are `12px` faint text (branch carries a small git glyph; worktree threads use their worktree branch, normal checkouts ask git once per thread detail), separators are dim, and the title stays `13px` and double-click renamable.
- Right side: only the **overflow trigger** (`⋯`) that opens the settings/status popover. No running/model pills in the topbar — live-turn state stays in the sidebar dot and the composer's Stop button, and the active model stays only in the composer picker.
- Responsive: below `900px` the repo segment drops; at `768px` and below only the title remains (branch hides — the composer's Stop still signals a live turn).
- Connection state is never its own topbar element: the trigger tints amber while reconnecting and red while offline/auth, a toast announces a dropped live stream, and the popover spells the state out. No status dots in the topbar.
- Sidebar-collapse stays in the sidebar head; when the sidebar is collapsed its expand affordance joins the topbar.
- No tabs, no second row.

### Timeline

- Reading column + composer dock share the same aligned column width (`--maxw: 680px` outer / `640px` text column); `16px` gap between messages.
- **Code blocks:** capped at `360px` height and scrollable; 1-line header (language + Copy). No line numbers by default.
- **Activity group:** collapsible, streaming live while running, then folding to a readable summary (e.g. "Read 12 files · edited 3 files · ran 8 commands", never an opaque "Used N tools"); inside, consecutive same-kind calls group into expandable run rows (e.g. "Read ×12") with small monochrome icons.
- **Empty state:** centered brand mark, "What are we building?" heading, recent projects sorted by last activity with `~/` paths (no git pill), primary "New thread" button, and compact keyboard shortcut hints.
- **Subagent chips:** compact, one line, expandable. MCP-delegated workers show `Open chat →`; native ACP tools are read-only chips.
- **User messages:** compact bubbles, not full-width cards. Attachments render as `52px` thumbnails opening in a lightbox.
- **Jump-to-bottom pill:** floating `↓` appears when scrolled away from the latest message.

### Composer dock

- Unified floating dock aligned to the reading column, subtle focus ring on `:focus-within`, disabled send button muted and enabled send button using `--accent` / `--accent-ink`, borderless quiet effort chip next to the model name.
- Single-line input grows modestly; attachment tray sits above the input.
- Queue rows: compact `28px` single-line items, editable/reorderable/removable.
- Searchable model/effort picker in the dock, not a modal.
- `/slash` commands open a keyboard-navigable popover above the input.
- Primary action morphs between **Send**, **Queue**, and **Stop** based on turn state.

### Right-side drawers and modal

- Drawers slide from the right: **Git Diff**, **Code Viewer**, **Usage**. Usage drawer header carries RSS + provider chips.
- `ask_question` modal: numbered options `1`–`9`, `Enter` confirms, keyboard-first, single focused question at a time.

---

## 5. Frontend Architecture

- **Zero bundler, zero framework.** Native ES modules served directly and embedded with `//go:embed`. No Vite, no npm runtime deps, no CDN.
- Module split in `web/js/`:
  - `state.js` — app/store state, thread + turn snapshots, persistence.
  - `logo.js` — geometric brand mark SVG built with `createElementNS`.
  - `notify.js` — notifications, attention state, settings popover.
  - `api.js` handles REST requests. `normalize.js` converts API responses into UI data.
  - `streams.js` manages SSE connections, retries and resume. `live.js` merges live updates with snapshots.
  - `usage.js` formats quota and usage data. `models.js` groups model variants for `model-picker.js`.
  - `markdown.js` — streaming-safe markdown renderer (code, inline code, emphasis, lists, links).
  - `sidebar.js` — thread search, flat Recents rows, collapse, resolved toggle, usage line, connection status.
  - `timeline.js` renders conversation history and live turns. `tools.js` groups tool calls and `subagents.js` manages child cards and streams.
  - `composer.js` handles attachments, sending and cancellation. `draft.js` creates threads and `queue.js` manages follow-up prompts.
  - `commands.js` handles slash commands. `questions.js` handles agent questions and quick replies.
  - `drawers.js` — Diff, Code Viewer and Usage.
  - `main.js` — boot, routing, keyboard shortcuts, wiring.
- **XSS hygiene is non-negotiable:** never assign untrusted content through `innerHTML`. Build nodes with `document.createElement` / `textContent`, or use the renderer's explicit allowlist. Sanitize links and never execute model output.
- Memory budgets: daemon under ~30 MB RSS, browser tab under ~60 MB. No unbounded caches, no retained DOM for folded/hidden history, prune replay and usage state.

---

## 6. Guardrails

1. If a new element needs a second row, a badge stack, or a gradient to read, the hierarchy is wrong — simplify it.
2. New colors must map to an existing semantic token. Do not introduce a new hue for a one-off state.
3. Every interactive element has visible hover, focus-visible, and pressed states within `120ms`.
4. Keyboard access is not optional: sidebar toggle, drawers, picker, slash menu, and question modal all work without a mouse.
5. When in doubt, remove chrome and widen whitespace before adding another surface.
6. Status color is signal, never decoration: the sidebar quota line is informational, so its dot and values stay neutral even when a window runs low.
