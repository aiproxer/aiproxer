GO ?= go
GOTOOLCHAIN ?= $(shell awk '$$1 == "toolchain" {print $$2}' go.mod)
export GOTOOLCHAIN

ifeq ($(strip $(GOTOOLCHAIN)),)
$(error go.mod must declare a toolchain, or set GOTOOLCHAIN explicitly)
endif
PKGS ?= ./...
TEST_FLAGS ?=
RACE ?= 0
OUT ?= dist
VERSION ?= dev
PACKAGE_DEST ?= .aip-package-staging
FUZZTIME ?= 5s
FUZZ_PACKAGE ?= ./internal/infra/backendplugins/manifest
FUZZ_TARGET ?= FuzzManifest
EXE := $(if $(filter Windows_NT,$(OS)),.exe,)

.PHONY: help build install test test-root test-modules test-race test-short vet fmt check package clean package-minimal package-full package-plugin-smoke backend-plugin-security-checks test-fuzz

help:
	@echo "AIProxer build targets:"
	@echo "  make build        - build $(OUT)/aipstd$(EXE)"
	@echo "  make install      - install aipstd with go install"
	@echo "  make test         - root and connector/support module suites (RACE=1 for race)"
	@echo "  make test-root / test-modules - run either module group"
	@echo "  make test-short   - run go test -short"
	@echo "  make test-race    - run the race detector (requires supported platform/C compiler)"
	@echo "  make vet / fmt    - vet the tree / report formatting changes"
	@echo "  make check        - vet, fmt, and short tests"
	@echo "  make package      - cross-compile six platform binaries into $(OUT)/"
	@echo "  make package-minimal / package-full - stage root-only / connector distributions"
	@echo "  make package-plugin-smoke - local connector installation smoke test"
	@echo "  make backend-plugin-security-checks - plugin security contract tests"
	@echo "  make test-fuzz - fuzz FUZZ_TARGET in FUZZ_PACKAGE for FUZZTIME"

build:
	@mkdir -p "$(OUT)"
	$(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o "$(OUT)/aipstd$(EXE)" ./cmd/aipstd

install:
	$(GO) install -trimpath -ldflags "-s -w -X main.version=$(VERSION)" ./cmd/aipstd

test: test-root test-modules

test-root:
	$(GO) test $(if $(filter 1,$(RACE)),-race,) -timeout=30m $(TEST_FLAGS) $(PKGS)

test-modules:
	@set -e; \
	tmp="$$(mktemp)"; \
	trap 'rm -f "$$tmp"' EXIT; \
	for root in api pkg connectors connector-support; do \
		test -d "$$root" || { echo "No such module root: $$root" >&2; exit 1; }; \
	done; \
	find api pkg connectors connector-support -name go.mod \
		-not -path "*/testdata/*" -not -path "*/node_modules/*" | sort > "$$tmp"; \
	test -s "$$tmp" || { echo "No connector/support modules found" >&2; exit 1; }; \
	failed=""; \
	while IFS= read -r module; do \
		dir="$$(dirname "$$module")"; \
		echo "== $$dir =="; \
		if ! (cd "$$dir" && GOWORK=off $(GO) test $(if $(filter 1,$(RACE)),-race,) -timeout=15m $(TEST_FLAGS) ./...); then \
			echo "FAIL $$dir" >&2; \
			failed="$$failed $$dir"; \
		fi; \
	done < "$$tmp"; \
	if [ -n "$$failed" ]; then \
		echo "FAILED modules:$$failed" >&2; \
		exit 1; \
	fi

test-race: RACE = 1
test-race: test

test-short: TEST_FLAGS += -short
test-short: test

vet:
	$(GO) vet ./...

fmt:
	@files="$$(gofmt -l cmd internal pkg api connectors connector-support tools)"; \
	if [ -n "$$files" ]; then echo "gofmt would rewrite:"; echo "$$files"; exit 1; fi

check: vet fmt test-short

package: build
	@mkdir -p "$(OUT)"
	@set -e; \
	for platform in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do \
		os=$${platform%/*}; arch=$${platform#*/}; suffix=""; \
		if [ "$$os" = windows ]; then suffix=".exe"; fi; \
		echo "building $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath \
			-ldflags "-s -w -X main.version=$(VERSION)" \
			-o "$(OUT)/aipstd-$$os-$$arch$$suffix" ./cmd/aipstd; \
	done

package-minimal:
	$(GO) run ./tools/backendplugin/package_plugins -profile minimal -dest "$(PACKAGE_DEST)/minimal"

package-full:
	$(GO) run ./tools/backendplugin/package_plugins -profile full -dest "$(PACKAGE_DEST)/full"

package-plugin-smoke:
	$(GO) run ./tools/backendplugin/installed_plugin_smoke .

backend-plugin-security-checks:
	$(GO) test $(TEST_FLAGS) ./internal/infra/backendplugins/... ./pkg/aipsdk/backendplugin/... ./internal/infra/diagredact/... ./docs/backend-plugins/...

test-fuzz:
	$(GO) test $(TEST_FLAGS) "$(FUZZ_PACKAGE)" -run "^$$" -fuzz "^$(FUZZ_TARGET)$$" -fuzztime="$(FUZZTIME)"

clean:
	rm -rf "$(OUT)"
