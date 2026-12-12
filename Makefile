# norca-deployer
GO      ?= go
BINARY  := norca-deployer
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

.PHONY: all build build-all test test-race lint vuln fmt tidy-check notices clean help

all: fmt lint test build

## build: Build bin/norca-deployer and bin/norca-federation for this machine
build:
	$(GO) build $(LDFLAGS) -o bin/$(BINARY) ./cmd/norca-deployer
	$(GO) build $(LDFLAGS) -o bin/norca-federation ./cmd/norca-federation

## build-all: Cross-build for the platforms the deployer runs on
build-all:
	GOOS=linux   GOARCH=amd64 $(GO) build $(LDFLAGS) -o bin/$(BINARY)-linux-amd64 ./cmd/norca-deployer
	GOOS=linux   GOARCH=arm64 $(GO) build $(LDFLAGS) -o bin/$(BINARY)-linux-arm64 ./cmd/norca-deployer
	GOOS=darwin  GOARCH=arm64 $(GO) build $(LDFLAGS) -o bin/$(BINARY)-darwin-arm64 ./cmd/norca-deployer
	GOOS=windows GOARCH=amd64 $(GO) build $(LDFLAGS) -o bin/$(BINARY)-windows-amd64.exe ./cmd/norca-deployer
	GOOS=linux   GOARCH=amd64 $(GO) build $(LDFLAGS) -o bin/norca-federation-linux-amd64 ./cmd/norca-federation
	GOOS=linux   GOARCH=arm64 $(GO) build $(LDFLAGS) -o bin/norca-federation-linux-arm64 ./cmd/norca-federation
	GOOS=darwin  GOARCH=arm64 $(GO) build $(LDFLAGS) -o bin/norca-federation-darwin-arm64 ./cmd/norca-federation
	GOOS=windows GOARCH=amd64 $(GO) build $(LDFLAGS) -o bin/norca-federation-windows-amd64.exe ./cmd/norca-federation

## notices: Write the THIRD_PARTY_NOTICES files (the licenses of the modules in each program)
notices:
	$(GO) run ./tools/notices > THIRD_PARTY_NOTICES.md
	$(GO) run ./tools/notices -pkg ./cmd/norca-gitops -platforms linux/amd64,linux/arm64 > THIRD_PARTY_NOTICES-norca-gitops.md
	$(GO) run ./tools/notices -pkg ./cmd/norca-federation -platforms linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64,windows/arm64 > THIRD_PARTY_NOTICES-norca-federation.md

## test: Run the tests
test:
	$(GO) test -count=1 ./...

## test-race: Run the tests with the race detector (needs cgo; CI runs it on Linux)
test-race:
	$(GO) test -race -shuffle=on -count=1 ./...

## lint: Run golangci-lint (the code base is clean under .golangci.yml; CI fails on a finding)
lint:
	golangci-lint run ./...

## vuln: Scan the module and the standard library for known vulnerabilities
vuln:
	govulncheck ./...

## fmt: Format and vet (on Windows with autocrlf gofmt reports CRLF files; CI checks on Linux)
fmt:
	$(GO) fmt ./...
	$(GO) vet ./...

## tidy-check: Fail when go.mod or go.sum is not tidy
tidy-check:
	$(GO) mod tidy
	git diff --exit-code go.mod go.sum

## clean: Remove build output
clean:
	rm -rf bin/ coverage.out

## help: Show this help
help:
	@sed -n 's/^##//p' $(MAKEFILE_LIST) | column -t -s ':'
