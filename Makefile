SHELL := bash -o pipefail
.DEFAULT_GOAL := help
.DELETE_ON_ERROR:
.SUFFIXES:
MAKEFLAGS += --warn-undefined-variables

# Version embedded in build artifacts. Override with make build VERSION=1.2.3.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

# Build date embedded in build artifacts, as YYYYMMDD in UTC.
BUILD_DATE ?= $(shell date -u +%Y%m%d)

# Package pattern for test, e.g. make test PKG=./proxy/s3. Empty tests every package.
PKG ?=

# Space-separated paths, relative to the repo root, for fmt-select. Empty formats nothing.
FILES ?=

# Where install-bin copies binaries: GOBIN, or GOPATH/bin when GOBIN is unset, the same place go
# install uses. Both come from go env, which knows the defaults even when the environment sets neither.
BINDIR ?= $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)

PKGS = $(or $(PKG),./...)
GODIRS = $(shell go list -f '{{.Dir}}' ./...)
LDFLAGS = -X main.BuildVersion=$(VERSION) -X main.BuildDate=$(BUILD_DATE)

.PHONY: help
help: ## Show this help
	@awk 'BEGIN { FS = ":.*## " } \
		/^##@ / { printf "\n%s\n", substr($$0, 5) } \
		/^[a-zA-Z0-9_.\/-]+:([^=]|$$).*## / { printf "  %-24s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

##@ Build

.PHONY: build
build: ## Format, lint, then build bin/ssp with the race detector and debug symbols
	$(MAKE) fmt
	$(MAKE) lint
	go build -v -ldflags "$(LDFLAGS)" -race -o bin/ssp ./cmd/ssp

.PHONY: release
release: ## Format, lint, then build a stripped bin/ssp and codesign it
	$(MAKE) fmt
	$(MAKE) lint
	go build -v -ldflags "-s -w $(LDFLAGS) -X main.BuildEnvironment=prod" -o bin/ssp ./cmd/ssp
	codesign -f --deep -s 'Ripta Pasay' bin/ssp

# The old binary is removed before the copy, so the copy gets a new inode. Overwriting a signed
# binary in place makes macOS kill it on its next launch.
.PHONY: install-bin
install-bin: build ## Build, then copy bin/ssp into BINDIR, e.g. make install-bin BINDIR=~/bin
	mkdir -p "$(BINDIR)"
	rm -f "$(BINDIR)/ssp"
	cp -pv bin/ssp "$(BINDIR)/ssp"

.PHONY: docker-build
docker-build: ## Build the ripta/ssp:latest container image
	docker build -t ripta/ssp:latest --build-arg BUILD_DATE=$(BUILD_DATE) --build-arg VERSION=$(VERSION) .

##@ Test

.PHONY: test
test: ## Run the tests, e.g. make test PKG=./proxy/s3
	go test -timeout 20s $(PKGS)

.PHONY: ci
ci: fmt-check lint test ## Run exactly what CI runs, without changing any files

##@ Lint

# go run builds golangci-lint at the pinned version against its own go.mod, so its dependencies stay
# out of ssp's module graph. The standard linter set includes go vet.
.PHONY: lint
lint: ## Run golangci-lint with the checks in .golangci.yml
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run ./...

.PHONY: fmt
fmt: ## Format every Go file in place with goimports
	go tool goimports -w $(GODIRS)

# goimports recurses into each directory, so a nested package's files are listed once per parent.
# sort -u drops the repeats.
.PHONY: fmt-check
fmt-check: ## Fail when goimports would change any Go file
	out="$$(go tool goimports -l $(GODIRS) | sort -u)" || exit 1; \
	if [ -n "$$out" ]; then echo "goimports would change these files; run make fmt:"; echo "$$out"; exit 1; fi

.PHONY: fmt-select
fmt-select: ## Format only the named files, e.g. make fmt-select FILES='cmd/ssp/main.go'
	$(if $(filter %.go,$(FILES)),go tool goimports -w $(filter %.go,$(FILES)))

##@ Run

.PHONY: run
run: fmt ## Format, then run ssp from source; set SSP_CONFIG to pick a config
	go run ./cmd/ssp

# goimports and pkgsite are go.mod tool dependencies, so `go tool` builds the pinned version on
# demand. `go get` would only add them to go.mod, never install them.
.PHONY: doc
doc: ## Serve the package docs with pkgsite on http://localhost:8080
	go tool pkgsite -http=:8080

##@ Clean

.PHONY: clean
clean: ## Remove bin/ssp
	rm -f bin/ssp
