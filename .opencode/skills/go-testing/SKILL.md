---
name: Go Testing
description: Use when writing or debugging Go tests in acp-connector; Not for frontend JS or protocol probing.
---

# Go Testing

## Workflow

1. Read the package under test and the matching section of `SPEC.md`.
2. Write a table-driven test with named cases.
3. Isolate filesystem and network state.
4. Run the focused package, then the full suite.

## Table-driven tests

```go
func TestX(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"delta", "a", "a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := X(tt.in); got != tt.want {
				t.Fatalf("X(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
```

- Name cases so `go test -run 'TestX/delta'` works.
- Use `t.Fatalf` when later assertions are meaningless, `t.Errorf` otherwise.
- Add `t.Parallel()` only when cases share no mutable state.

## Isolation

- Use `t.TempDir()` for SQLite files, worktrees, and config; never write into the repo.
- Prefer `httptest.NewServer` and fake HTTP handlers over a live `opencode serve`.
- For stdio/NDJSON, use `io.Pipe` or an in-memory reader, not a real ACP subprocess.

## Determinism (never `time.Sleep`)

Synchronize with channels, `context.Context` deadlines, `sync.WaitGroup`, or server readiness. If a test needs a sleep to pass, the production code is missing a signal — expose and wait on that signal instead. A `-race` failure often means an event was delivered before the subscriber registered.

## Commands

```bash
go test ./internal/store/                  # focused package
go test ./internal/provider/ -run TestACP -v
go test -race ./...                        # required for concurrency changes
go test ./...                              # full suite before committing
go vet ./...                               # required alongside tests
gofmt -l .                                 # must print nothing
```
