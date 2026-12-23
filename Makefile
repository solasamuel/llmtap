VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG     := github.com/solasamuel/llmtap/internal/cli
LDFLAGS := -s -w -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT) -X $(PKG).Date=$(DATE)

# Coverage thresholds from docs/test-plan.json. Rules for packages that do
# not exist yet are skipped by covergate and start applying when they appear.
COVER_RULES := internal/...=80 internal/redact=95 internal/judge=95 internal/gate=95

.PHONY: build test lint cover vuln perf demo demo-local clean

build: ## Build a static llmtap binary
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o llmtap .

test: ## Vet and run every test with the race detector
	go vet ./...
	go test -race -count=1 ./...

lint: ## Run golangci-lint
	golangci-lint run

cover: ## Run tests with coverage and enforce the thresholds
	go test -race -count=1 -coverpkg=./internal/... -coverprofile=coverage.out ./...
	go run ./tools/covergate -profile coverage.out $(COVER_RULES)

vuln: ## Check for known vulnerabilities that the code can reach
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

perf: ## The performance budget at full size: 11,000 calls, 100 streams, a 10-minute soak (LLMTAP_SOAK=1m shortens it)
	LLMTAP_PERF=full go test -count=1 -timeout 30m -run Perf -v ./internal/cli

demo: build ## Capture, replay and a caught regression, offline, with no API key
	go run ./tools/demo -bin ./llmtap

demo-local: build ## The local regression walk-through of docs/local-regression.md, offline, against a fake llama-server
	go run ./tools/demo -local -bin ./llmtap

clean:
	rm -f llmtap coverage.out
