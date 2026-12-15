.PHONY: build check check-fast lint typecheck-web test-go test-web test-e2e race check-binary bench bench-history

STATICCHECK := go run honnef.co/go/tools/cmd/staticcheck@v0.8.2
LDFLAGS := -s -w
MAX_BINARY_BYTES := 26214400

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o acp-connector ./cmd/server

check-fast: lint typecheck-web test-go test-web

check: check-fast race test-e2e check-binary

lint:
	@files=$$(gofmt -l .) || exit 1; \
	if [ -n "$$files" ]; then echo "Run gofmt on these files"; echo "$$files"; exit 1; fi
	go mod tidy -diff
	go vet ./...
	$(STATICCHECK) ./...

typecheck-web:
	@test -x e2e/node_modules/.bin/tsc || { echo "Run 'npm --prefix e2e ci' first"; exit 1; }
	npm --prefix e2e run typecheck

test-go:
	go test ./...

test-web:
	node --test web/tests/*.test.mjs

test-e2e:
	@test -x e2e/node_modules/.bin/playwright || { echo "Run 'npm --prefix e2e ci && npx --prefix e2e playwright install chromium' first"; exit 1; }
	npm --prefix e2e test

race:
	go test -race ./...

check-binary:
	@tmp=$$(mktemp "$${TMPDIR:-/tmp}/acp-connector.XXXXXX"); \
	trap 'rm -f "$$tmp"' EXIT; \
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o "$$tmp" ./cmd/server && \
	size=$$(wc -c < "$$tmp" | tr -d ' '); \
	echo "Built acp-connector: $$size bytes (limit $(MAX_BINARY_BYTES))"; \
	if [ "$$size" -gt "$(MAX_BINARY_BYTES)" ]; then \
		echo "Binary size $$size exceeds limit $(MAX_BINARY_BYTES) bytes"; \
		exit 1; \
	fi

bench:
	go test -run '^$$' -bench . -benchmem ./internal/...

bench-history:
	go test ./internal/store -run '^$$' -bench History -benchmem
