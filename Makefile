VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG     := github.com/solasamuel/llmtap/internal/cli
LDFLAGS := -s -w -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT) -X $(PKG).Date=$(DATE)

# Coverage thresholds from docs/test-plan.json. Rules for packages that do
# not exist yet are skipped by covergate and start applying when they appear.
COVER_RULES := internal/...=80 internal/redact=95 internal/judge=95 internal/gate=95

.PHONY: build test lint cover vuln demo clean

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

demo: ## Offline capture-to-regression demo (arrives with F10.1)
	@echo "make demo is not available yet: it arrives with F10.1 (milestone M4)." >&2; exit 1

clean:
	rm -f llmtap coverage.out
