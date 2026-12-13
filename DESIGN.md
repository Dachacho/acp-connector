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
- UI labels use sentence case in sans-serif (no forced uppercase).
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
│  sidebar     │  topbar 46px                                 │
│  260px       ├──────────────────────────────────────────────┤
│              │        reading column 640px                  │
│  projects    │        messages, 16px gaps                   │
│  threads     │                                              │
│              │        ┌ composer dock ─────────────┐         │
│              │        └─────────────────────────────┘         │
└──────────────┴──────────────────────────────────────────────┘
                                       drawers slide from right
```

### Sidebar — `260px`

- Brand mark (geometric two-dot logo SVG) + `acp-connector` in the sidebar header, and the full-width "New thread" button with its platform shortcut hint (`⌘N` / `Ctrl+N`, hidden on touch/mobile).
- Collapsible via header toggle and `⌘B` / `Ctrl+B`; collapsed state persists.
- Groups: project/CWD headings with thread rows underneath.
- Thread rows: single line, full-width title, status dot before the title (sage pulsing dot for running, amber for waiting, static danger red dot for failed — never text badges), with relative time and worktree badge overlaying the right edge on hover/focus/active (always visible on touch).
- Resolved threads collapse into a "Resolved" toggle pinned at the bottom of the sidebar below the stretching `flex: 1` thread list, so it never scrolls away; when popped up, the resolved rows appear in their own scroll area directly above the pinned toggle, capped at half the sidebar height so the active list stays visible above it. The toggle carries the only resolved count, as plain tabular text — no pill/badge and no duplicate tally in the Recents label.
- No per-row action clutter; rename/delete live in a row context menu.
- **No quota/connection footer** (the pinned Resolved toggle above is the only thing below the list). Quota lives in the topbar; connection state lives behind the topbar overflow trigger. RSS and provider chips belong in the Usage drawer header.

### Topbar — `46px`, single row

- Compact sans thread title on the left (ellipsis, no subtitle).
- Right side, left to right: **quota readout** (quiet mono numbers over a hairline meter, one per provider; color only when a window runs low), then a single **overflow trigger** (`⋯`) that opens the settings/status popover.
- Connection state is never its own topbar element: the trigger tints amber while reconnecting and red while offline/auth, a toast announces a dropped live stream, and the popover spells the state out. No status dots in the topbar.
- Sidebar-collapse stays in the sidebar head; when the sidebar is collapsed its expand affordance joins the topbar.
- No breadcrumbs, no tabs, no second row.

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
  - `api.js` — REST + SSE client, retries, `Last-Event-ID` resume.
  - `markdown.js` — streaming-safe markdown renderer (code, inline code, emphasis, lists, links).
  - `sidebar.js` — groups, thread rows, collapse, quota readout, connection status.
  - `timeline.js` — messages, activity groups, subagent chips, attachments, lightbox, jump pill.
  - `composer.js` — dock, queue, model/effort picker, slash popover, send/queue/stop.
  - `drawers.js` — Diff, Code Viewer, Usage, `ask_question` modal.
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
