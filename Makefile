VERSION ?= $(shell grep 'Version = ' internal/version/version.go | cut -d'"' -f2)
BIN := .local/bin/smartproxy
GOFLAGS := -trimpath

.PHONY: build test test-integration dashboard-build clean

build:
	mkdir -p .local/bin
	go build $(GOFLAGS) -ldflags "-s -w" -o $(BIN) ./cmd/smartproxy

test:
	go test -race -count=1 ./...

test-integration:
	SMARTPROXY_TEST_DSN="$$SMARTPROXY_TEST_DSN" go test -race -count=1 -tags=integration ./...

dashboard-build:
	cd dashboard && bun install && bun run build

clean:
	rm -rf .local/bin
