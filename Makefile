BUILD_DATE := `date -u +%Y%m%d`
VERSION := $(shell git describe --tags --dirty 2>/dev/null || echo v0.0.1)

PKGS = $(or $(PKG),$(shell go list ./...))
FIXFILES = $(shell go tool goimports -l $(shell go list -f '{{.Dir}}' ./...))

# Where install copies binaries: GOBIN, or GOPATH/bin when GOBIN is unset, the same place go install
# uses. Both come from go env, which knows the defaults even when the environment sets neither.
BINDIR = $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)

V = 0
Q = $(if $(filter 1,$V),,@)

all: debug

clean:
	$Q rm -f bin/ssp

# Debug build: enable race detection, don't strip symbols
debug: fmt vet
	$Q go build -v -ldflags "-X main.BuildVersion=$(VERSION) -X main.BuildDate=$(BUILD_DATE)" -o bin/ssp -race ./cmd/ssp

# goimports and pkgsite are go.mod tool dependencies, so `go tool` builds the pinned version on
# demand. `go get` would only add them to go.mod, never install them.
doc:
	go tool pkgsite -http=:8080

docker-build:
	$Q docker build -t ripta/ssp:latest --build-arg BUILD_DATE=$(BUILD_DATE) --build-arg VERSION=$(VERSION) .

fmt:
	$Q for src in $(FIXFILES); \
		do \
			go tool goimports -w $$src; \
		done

install: all
	$Q mkdir -p "$(BINDIR)"
	$Q for bin in bin/*; \
		do \
			dest="$(BINDIR)/$$(basename $$bin)"; \
			[ -e "$$dest" ] && rm "$$dest"; \
			cp -pv $$bin "$$dest"; \
		done

release: fmt vet
	$Q go build -v -ldflags "-s -w -X main.BuildVersion=$(VERSION) -X main.BuildDate=$(BUILD_DATE) -X main.BuildEnvironment=prod" -o bin/ssp ./cmd/ssp
	$Q codesign -f --deep -s 'Ripta Pasay' bin/ssp

run: fmt
	$Q go run cmd/ssp/*.go

test:
	$Q go test -timeout 20s $(PKGS)

vet:
	$Q go vet ./...
