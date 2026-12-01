# Development gate for proc-sentry.
#
# CI (.github/workflows/ci.yml) runs the same checks, so when `make check` is
# green locally, CI differs only by the Linux-only race and /proc jobs.
#
# Requires a POSIX shell. On Windows, run from Git Bash / WSL, or run the
# individual `go` commands directly — each target is a single documented command.
# `go test -race` needs cgo and cannot run on windows/amd64 at all, so test-race
# is Linux-only by nature, not by choice.

VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
IMAGE   ?= ghcr.io/deziss/proc-sentry
PLATFORMS := linux/amd64 linux/arm64 windows/amd64 darwin/arm64

.PHONY: all check build test test-race cover fmt fmt-check vet tidy-check \
        cross-build contract image manifest repro clean help

all: check

## check: the full pre-commit gate (fmt, vet, tidy, cross-build, tests)
check: fmt-check vet tidy-check cross-build test

## build: binary for the current platform, version-stamped
build:
	go build -trimpath \
	  -ldflags "-s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)" \
	  -o proc-sentry .

## test: unit tests (synthetic /proc fixtures, so they run on any OS)
test:
	go test ./... -count=1

## test-race: race detector + coverage. LINUX ONLY (needs cgo).
test-race:
	go test -race -count=1 -cover ./...

## cover: coverage profile plus per-function totals
cover:
	go test -count=1 -covermode=atomic -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

## fmt: rewrite sources with gofmt
fmt:
	gofmt -w .

## fmt-check: fail if anything is not gofmt-clean
fmt-check:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
	  echo "not gofmt-clean:"; echo "$$unformatted"; exit 1; \
	fi

## vet: vet the host and linux (the linux pass compiles //go:build linux tests)
vet:
	go vet ./...
	GOOS=linux go vet ./...

## tidy-check: fail if `go mod tidy` would change go.mod/go.sum.
## Compares the files against their own pre-tidy contents rather than against
## git, so it stays meaningful with uncommitted work in progress: a `git diff`
## check (what CI uses) reports unrelated pending changes as a tidiness failure.
tidy-check:
	@cp go.mod .go.mod.tidy && cp go.sum .go.sum.tidy
	@go mod tidy
	@if diff -q go.mod .go.mod.tidy >/dev/null && diff -q go.sum .go.sum.tidy >/dev/null; then \
	  rm -f .go.mod.tidy .go.sum.tidy; \
	else \
	  echo "go.mod/go.sum are not tidy; 'go mod tidy' changed them (see diff):"; \
	  diff -u .go.mod.tidy go.mod || true; \
	  rm -f .go.mod.tidy .go.sum.tidy; exit 1; \
	fi

## cross-build: the shipping binaries must keep compiling on every target
cross-build:
	@for p in $(PLATFORMS); do \
	  os="$${p%/*}"; arch="$${p#*/}"; \
	  printf '  build %s/%s\n' "$$os" "$$arch"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -o /dev/null . || exit 1; \
	done

## contract: metric contract, documentation and cardinality gates
contract:
	go test ./config/ -run 'Readme|DocumentedDefaults' -count=1
	go test ./collector/ -run 'Schema|Cardinality|EveryErrorStage' -count=1

## image: build the container image
image:
	docker build -t $(IMAGE):$(VERSION) \
	  --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) .

## manifest: validate the Kubernetes manifest against your kubectl schema
manifest:
	kubectl apply --dry-run=client -f k8s-manifest.yaml

## repro: SC-011, two no-cache builds of this commit must yield one image ID.
## --no-cache is the point: a warm BuildKit cache reuses the layer and the check
## passes without testing anything. Attestations are off because they are a
## separate, intentionally non-deterministic manifest around the image.
repro:
	@set -e; \
	for n in a b; do \
	  docker build --no-cache --provenance=false --sbom=false \
	    --build-arg SOURCE_DATE_EPOCH=0 -t $(IMAGE):repro-$$n . >/dev/null; \
	done; \
	ida=$$(docker image inspect --format='{{.Id}}' $(IMAGE):repro-a); \
	idb=$$(docker image inspect --format='{{.Id}}' $(IMAGE):repro-b); \
	echo "a=$$ida"; echo "b=$$idb"; \
	docker rmi $(IMAGE):repro-a $(IMAGE):repro-b >/dev/null; \
	if [ "$$ida" = "$$idb" ]; then echo "reproducible: identical image IDs"; \
	else echo "NOT reproducible"; exit 1; fi

## clean: remove local build output only (never caches or dependencies)
clean:
	rm -f proc-sentry proc-sentry.exe coverage.out

## help: list targets
help:
	@grep -E '^## ' Makefile | sed 's/^## /  /'
