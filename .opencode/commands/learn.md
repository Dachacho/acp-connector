---
description: Capture non-obvious session gotchas in the nearest AGENTS.md
---

Mine this session for non-obvious, reusable gotchas about acp-connector: wire quirks, test flakiness causes, build/tooling traps, or environment constraints. Skip anything already documented or obvious from the code.

1. Find the nearest `AGENTS.md` walking up from the files this session touched; if none exists below the repo root, use the root `AGENTS.md`.
2. Add 1–3 concise lines (about 15 words each) under the most relevant existing section, or a new `## Gotchas` section if none fits.
3. Include only durable facts that would have saved time this session. No narratives, no task summaries, no duplicates.
4. Do not edit the root `AGENTS.md` when a nearer one applies, and never grow the chosen file by more than 3 lines.
5. Show the diff and stop; do not commit.

If nothing qualifies, say so and change nothing.
