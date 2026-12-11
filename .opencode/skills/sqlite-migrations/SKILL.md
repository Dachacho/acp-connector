---
name: SQLite Migrations
description: Use when changing SQLite schema, queries, or WAL settings in internal/store; Not for in-memory state.
---

# SQLite Migrations

`internal/store/` owns the schema. `SPEC.md` §2 is the contract; keep them aligned.

## Rules

- Migrations are additive and append-only: add a new migration step.
- Never edit, reorder, or delete an existing migration; already-migrated databases would diverge.
- Prefer `ALTER TABLE ... ADD COLUMN` with a default, or `CREATE TABLE IF NOT EXISTS`.
- For a destructive change, build a new table, copy rows, rename, and guard it with a migration version.
- Keep queries parameterized; never interpolate user text into SQL.
- Driver is pure-Go `modernc.org/sqlite`. Do not import `mattn/go-sqlite3`, add CGO, or change build tags.

## Connection setup

Every opened connection or pool must set:

```sql
PRAGMA journal_mode=WAL;
PRAGMA foreign_keys=ON;
PRAGMA busy_timeout=5000;
```

- WAL is persisted per database, but still set it on open.
- `foreign_keys` is per-connection; `messages.thread_id ... ON DELETE CASCADE` depends on it.
- `busy_timeout=5000` avoids immediate `SQLITE_BUSY` with the SSE writer plus HTTP readers.

## Verify

```bash
go test ./internal/store/
go test -race ./...
```

Test against `t.TempDir()` databases: reopen an already-migrated file (idempotence), and assert `PRAGMA journal_mode` and `PRAGMA foreign_keys` after open.
