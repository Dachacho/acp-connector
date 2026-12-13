.PHONY: check lint test-go test-web race bench-history

check: lint test-go test-web race

lint:
	@files=$$(gofmt -l .) || exit 1; \
	if [ -n "$$files" ]; then echo "Run gofmt on these files"; echo "$$files"; exit 1; fi
	go mod tidy -diff
	go vet ./...

test-go:
	go test ./...

test-web:
	node --test web/tests/*.test.mjs

race:
	go test -race ./...

bench-history:
	go test ./internal/store -run '^$$' -bench History -benchmem
