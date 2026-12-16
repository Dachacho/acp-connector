# ramen — UI Design

**Status:** locked. This document is the single source of truth for the embedded web UI (`web/`). It describes the intended design, not the current implementation state. Keep it in sync when a deliberate visual decision changes.

Studio keeps the current project, branch and active model in view. Collapsing navigation centers the conversation and removes the frame and timestamps. On phones the sidebar becomes a drawer.

---

## 1. Palette

ramen: warm broth surfaces, cream text, one chili brand colour. Surfaces step up in warmth and lightness; nothing is neutral grey.

| Token | Value | Role |
| --- | --- | --- |
| `--bg` / `--canvas` | `#16130f` | App background, timeline canvas (broth) |
| `--sidebar` | `#110f0c` | Sidebar, drawer chrome |
| `--surface` (alias `--raise`) | `#201c17` | Cards, composer dock, popovers |
| `--surface-2` (alias `--raise-2`) | `#27221c` | Raised rows, hover wells, user bubbles, inputs |
| `--code-bg` | `#0f0d0a` | Code blocks and mono wells |
| `--text` | `#f3ebdd` | Primary text (cream) |
| `--dim` | `#b5ab9b` | Secondary text, metadata |
| `--faint` | `#a2988a` | Timestamps, placeholders, disabled |
| `--accent` | `#f3ebdd` | Monochrome emphasis: focus, active states, switches, primary buttons |
| `--chili` | `#e2502f` | Brand only: the bowl logo |
| `--send` / `--send-ink` | `#d4452a` / `#fff5ea` | The send button |
| `--sage` / `--emerald` | `#7cc79a` | Success, connected, running |
| `--warn` | `#d9a959` | Warning, queued, waiting, quota attention |
| `--danger` | `#e86a8a` | Errors, destructive, failed, stopped (rose, never chili) |

Supporting rules:

- Borders and overlays are translucent cream, not white (`--line: rgba(255, 240, 220, 0.07)`, `--line-strong: rgba(255, 240, 220, 0.13)`).
- Chili is brand, never status. It appears on the logo and the send button and nowhere else in the app. Errors are rose (`--danger`) and keep their icon or square dot, so they never read as chili.
- Amber (`#f0b24a`) belongs to the website and launch art. In the app, yellow means waiting.
- Text on accent fills is `--accent-ink` (`#16130f`), not white.
- Status dots use sage = running/connected, amber = queued/waiting, danger = failed/stopped, faint = idle.

---

## 2. Typography

- JetBrains Mono and Geist Latin variable fonts ship in `web/fonts/` with their SIL Open Font licenses. System fonts cover other scripts.
- The app chrome is mono (`--font: var(--mono)`): sidebar, topbar, buttons, pickers, tool rows, metadata and code.
- Prose is sans (`--prose`, Geist): assistant replies (`.md`), user bubbles and the composer input. Inline code and code blocks inside prose stay mono, so paths and identifiers stand out.
- The **Mono replies** setting (`localStorage acp-connector.replyFont = "mono"`, applied as `:root[data-reply-font="mono"]`) switches `--prose` to mono for people who want mono everywhere.
- UI labels use sentence case (no forced uppercase), with one exception: `10px` uppercase micro labels with wide tracking are allowed for the sidebar's section label only.
- Baseline UI text `12–13px`; timeline prose `15px / 1.65`; code `12.5px / 1.55`. Compact, not cramped.
- Titles are single-line with ellipsis; never wrap sidebar or topbar titles.
- Weight carries hierarchy more than size: `500` for titles and actions, `400` for body, `600` only for the active thread or a primary button.

---

## 3. Shape, Depth, Motion

- Use 8px controls, 16px popovers, 18px prompt bubbles, a 17px composer and circular send controls.
- Shadows: restrained, neutral-black, low spread. Depth comes from surface steps and 1px borders first; shadow is the last resort.
- Motion: `120ms ease-out` for hover, press, open/close, and drawer slides. No bounce, no spring, no looping animation except a single live indicator pulse.
- Respect `prefers-reduced-motion: reduce`: disable non-essential transitions, keep state changes instant.

---

## 4. Layout

```
┌──────────────┬──────────────────────────────────────────────┐
│  sidebar     │  topbar 56px                                 │
│  260px       ├──────────────────────────────────────────────┤
│              │        reading column 738px                  │
│  projects    │        messages, 22px gaps                   │
│  threads     │                                              │
│              │        ┌ composer dock ─────────────┐         │
│              │        └─────────────────────────────┘         │
└──────────────┴──────────────────────────────────────────────┘
                                       drawers slide from right
```

### Sidebar — `260px`

- The header shows the current folder, with the ramen bowl and "ramen" as the fallback.
- New thread and search use quiet 36px rows with right-aligned keyboard hints. Search matches titles, folders, repositories and branches. Use ⌘K or Ctrl+K to focus search and Escape to clear it.
- The sidebar shrinks from 260px to 246px at 980px. The sidebar becomes a drawer at 768px.
- Collapsible via header toggle and `⌘B` / `Ctrl+B`; collapsed state persists.
- One flat **Recents** list (micro uppercase label), most recently updated first — no repo/CWD headings between rows.
- Thread rows: single line, full-width title, a conversation or worktree icon replaced by a status dot during activity (sage pulsing = running, amber = waiting on your answer, dim = subagent, danger red = failed, idle = outline icon — never text badges; the tooltip/aria-label carries the word), relative time always visible at the right edge, and the worktree branch pill only on hover/focus/active (always on touch).
- Resolved threads collapse into a `Resolved threads (24)` toggle pinned below the stretching `flex: 1` list, so it never scrolls away; when popped up, resolved rows appear in their own scroll area directly above the toggle, capped at half the sidebar height. The toggle carries the only resolved count, inline as plain tabular text — no pill/badge and no second tally in the Recents label.
- No per-row action clutter; rename/delete live in a row context menu.
- **Usage line:** the pinned toggle sits above one quiet footer line at the very bottom: each provider name sits beside its remaining quota or plan in neutral text (`OpenCode 5% left   ACP 0% left`). It is a click target for the Usage drawer, hidden when no provider reports quota. RSS and provider chips belong in the Usage drawer header.

### Topbar — `56px`, single row

- Left: a **repo / branch / thread breadcrumb** — `acp-connector / ⎇ main / thread title`. Repo and branch are `12px` faint text (branch carries a small git glyph; worktree threads use their worktree branch, normal checkouts ask git once per thread detail), separators are dim, and the title stays `13px` and double-click renamable.
- Right side: a single bell button opens the notification and connection popover. A slash marks muted notifications. No running/model pills in the topbar — live-turn state stays in the sidebar dot and the composer's Stop button, and the active model stays only in the composer picker.
- Responsive: below `900px` the repo segment drops; at `768px` and below only the title remains (branch hides — the composer's Stop still signals a live turn).
- The light beside the bell is neutral while connecting, green when live, amber while reconnecting and red and square when offline or authentication is required. The popover names the state and a toast announces a dropped live stream.
- Sidebar-collapse stays in the sidebar head; when the sidebar is collapsed its expand affordance joins the topbar.
- No tabs, no second row.

### Timeline

- Reading column + composer dock share the same aligned column width (`--maxw: 778px` outer / `738px` text column); `28px` gap between messages.
- **Code blocks:** capped at `360px` height and scrollable; The header shows the language, Wrap and Copy. Unwrapped snippets up to 500 lines and 24,000 characters show a line gutter.
- **Activity group:** collapsible, streaming live while running, then folding to a readable summary (e.g. "Read 12 files · edited 3 files · ran 8 commands", never an opaque "Used N tools"); inside, consecutive same-kind calls group into expandable run rows (e.g. "Read ×12") with small monochrome icons.
- **Empty state:** centered brand mark, "What are we building?" heading, recent projects sorted by last activity with `~/` paths (no git pill), primary "New thread" button, and compact keyboard shortcut hints.
- **Subagents** open from a count in the top right. The drawer lists agents in a stable order with status and elapsed time. Selecting a row shows its transcript or native activity. Opening the drawer leaves chat width and scroll position unchanged.
- **User messages:** compact bubbles, not full-width cards. Attachments render as `52px` thumbnails opening in a lightbox.
- **Jump-to-bottom pill:** floating `↓` appears when scrolled away from the latest message.

### Composer dock

- Center the new-thread composer under the heading. At 520px and below, give the project folder a separate row. Keep both pickers within the composer width.

- Unified floating dock aligned to the reading column, subtle focus ring on `:focus-within`, disabled send button muted and enabled send button using `--accent` / `--accent-ink`, borderless quiet effort chip next to the model name.
- Single-line input grows modestly; attachment tray sits above the input.
- Queue rows: compact `28px` single-line items, editable/reorderable/removable.
- The searchable model picker uses the same provider icons as assistant messages. Stars pin favorites. A check marks the selected model, and keyboard hints appear on wider pointer devices.
- `/slash` commands open a keyboard-navigable popover above the input.
- Primary action morphs between **Send**, **Queue**, and **Stop** based on turn state.

### Right-side drawers and modal

- Drawers slide from the right: **Git Diff**, **Code Viewer**, **Usage**. The Usage header shows provider status and RSS. Group quota windows by provider with reset times beside the labels and remaining percentages aligned right. Separate providers with hairlines. A single token table compares today, the last seven days and all time, with totals, turns and reported cost.
- `ask_question` modal: numbered options `1`–`9`, `Enter` confirms, keyboard-first, single focused question at a time.

---

## 5. Frontend Architecture

- **Zero bundler, zero framework.** Native ES modules served directly and embedded with `//go:embed`. No Vite, no npm runtime deps, no CDN.
- Module split in `web/js/`:
  - `state.js` — app/store state, thread + turn snapshots, persistence.
  - `logo.js` — the ramen bowl mark (chili bowl, noodle wave, chopsticks) built with `createElementNS`.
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
6. Status color is signal, never decoration: the sidebar quota line is informational, so its labels and values stay neutral even when a window runs low.
