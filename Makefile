.PHONY: build install homebrew test test-short test-stress test-federation-docker lint vet vet-windows clean fmt nilaway openapi api-generate api-check api-breaking tui tui-demo docs-install docs-build docs-serve docs-preview docs-check docs-screenshots docs-assets-branch kata-ui-check kata-ui-test kata-ui-pack-check web-install web-generate web-check web-audit web-test web-test-unit web-test-browser web-e2e web-build web-embed web-assets-check web-release-check web-dev

GOFLAGS_TEST := -shuffle=on
FEDERATION_STRESS_TIMEOUT ?= 2m
GOBIN ?= $(HOME)/.local/bin
VERSION := $(shell v=$$(git describe --tags --always --dirty 2>/dev/null || printf dev); printf '%s' "$$v" | LC_ALL=C tr -c 'A-Za-z0-9._+~:-' '-')
COMMIT := $(shell v=$$(git rev-parse --short=7 HEAD 2>/dev/null || printf unknown); printf '%s' "$$v" | LC_ALL=C tr -c 'A-Za-z0-9._+~:-' '-')
BUILD_DATE := $(shell v=$$(git show -s --format=%cI HEAD 2>/dev/null || printf unknown); printf '%s' "$$v" | LC_ALL=C tr -c 'A-Za-z0-9._+~:-' '-')
# Public PostHog ingest key. Builds without it send no telemetry.
POSTHOG_PROJECT_KEY ?= phc_AzHd9YvuHR7M5poKzC6eW654d3SgKyBdoQPuwkWhimUf
# Package manager that owns the binary. Values other than empty or kenn
# disable self-update.
DISTRIBUTION ?=
BINDIR ?= .
LDFLAGS = -X go.kenn.io/kata/internal/version.Version=$(VERSION) -X go.kenn.io/kata/internal/version.Commit=$(COMMIT) -X go.kenn.io/kata/internal/version.BuildDate=$(BUILD_DATE) -X go.kenn.io/kata/internal/version.Distribution=$(DISTRIBUTION) -X go.kenn.io/kit/telemetry/posthog.distribution=$(DISTRIBUTION) -X go.kenn.io/kit/telemetry/posthog.projectKey=$(POSTHOG_PROJECT_KEY)
export GOBIN

# Compile without absolute source paths so every checkout and worktree shares
# one Go build cache instead of each compiling its own copy of every package.
# Read `go env` first so flags saved with `go env -w GOFLAGS=...` survive the
# export. GOFLAGS=-trimpath=false opts out. Debuggers need a source mapping:
# docs/development/contributing.md#shared-build-cache-and-debugging.
ifeq ($(origin GOFLAGS),undefined)
GOFLAGS := $(shell go env GOFLAGS)
endif
ifeq ($(filter -trimpath -trimpath=%,$(GOFLAGS)),)
override GOFLAGS += -trimpath
endif
export GOFLAGS

build: web-embed
	@set -e; trap 'cd web && bun run scripts/embed-assets.ts --restore-stub' EXIT; \
		go build -ldflags="$(LDFLAGS)" -o kata ./cmd/kata

install: web-embed
	@set -e; trap 'cd web && bun run scripts/embed-assets.ts --restore-stub' EXIT; \
		go install -ldflags="$(LDFLAGS)" ./cmd/kata

# Homebrew build profile: the normal build with cgo and DISTRIBUTION=homebrew.
homebrew: DISTRIBUTION := homebrew
homebrew: web-embed
	@set -e; trap 'cd web && bun run scripts/embed-assets.ts --restore-stub' EXIT; \
		CGO_ENABLED=1 go build -ldflags="$(LDFLAGS)" -o "$(BINDIR)/kata" ./cmd/kata

test:
	env -u KATA_AUTH_TOKEN -u KATA_TRUST_PRIVATE_NETWORK go test $(GOFLAGS_TEST) ./...

# Regenerate the committed OpenAPI schema and generated Go client.
# `make api-check` fails if the OpenAPI artifacts or generated client differ from this output.
api-generate:
	mise run api-generate

api-check:
	mise run api-check

# Fail when the committed OpenAPI contract introduces breaking changes for
# existing clients relative to BASE_REF (default origin/main).
api-breaking:
	API_VERSION_BASE_REF="$(if $(BASE_REF),$(BASE_REF),origin/main)" go test ./internal/daemon -run '^TestAPIVersionBaseRecords$$' -count=1
	bash scripts/openapi-breaking.sh $(BASE_REF)
	SCHEMA_VERSION_BASE_REF=$(or $(BASE_REF),origin/main) go test ./internal/db/pgstore -run '^TestSchemaVersionContract$$'

web-install:
	cd web && bun install --frozen-lockfile

web-generate:
	cd web && bun run generate

kata-ui-check:
	bun run --cwd packages/kata-ui check

kata-ui-test:
	bun run --cwd packages/kata-ui test

kata-ui-pack-check:
	bun run --cwd packages/kata-ui test pack.test.ts --outputFile.json=test-results/vitest/kata-ui-pack.json

web-check: kata-ui-check
	cd web && bun run check

web-audit:
	cd web && bun run audit

web-test: kata-ui-test kata-ui-pack-check
	cd web && bun run test

web-test-unit:
	cd web && bun run test $(WEB_TEST_ARGS)

web-test-browser:
	cd web && bun run test:e2e -- tests/dev-proxy.spec.ts $(if $(WEB_TEST_GREP),--grep "$(WEB_TEST_GREP)",)

web-e2e:
	cd web && bun run test:e2e $(WEB_TEST_ARGS)

web-e2e-firefox:
	cd web && bun run test:e2e:firefox

web-build:
	cd web && bun run build

web-dev:
	cd web && bun run scripts/dev.ts

web-assets-check:
	cd web && bun run scripts/validate-assets.ts dist

web-embed: web-build
	cd web && bun run scripts/embed-assets.ts dist

web-release-check: web-embed
	env -u KATA_AUTH_TOKEN -u KATA_TRUST_PRIVATE_NETWORK KATA_RUN_WEB_RELEASE_CHECK=1 go test ./e2e -run '^TestReleaseBinaryContainsValidatedWebUI$$' -count=1

openapi: api-generate

test-short:
	env -u KATA_AUTH_TOKEN -u KATA_TRUST_PRIVATE_NETWORK go test -short $(GOFLAGS_TEST) ./...

# Hegel reads these settings. Shrinking reruns a workload thousands of times, so
# leave that phase out: a failure still prints an option that replays it. In CI
# Hegel fixes its seed and saves no failures, so ask for new workloads on every
# run and a database, which lets a rerun repeat the failure it follows.
test-stress:
	HEGEL_TEST_CASES=5 HEGEL_PHASES=explicit,reuse,generate HEGEL_DERANDOMIZE=false HEGEL_DATABASE=.hegel/examples \
		go tool gotestsum --format pkgname-and-test-fails --format-icons text \
		--jsonfile gotestsum/federation-stress.json --rerun-fails=2 \
		--rerun-fails-report gotestsum/federation-stress-reruns.txt --packages ./e2e -- \
		-tags federation_stress -run 'TestFederationStress|TestFederationFailpoint' -count=1 -timeout $(FEDERATION_STRESS_TIMEOUT)

test-federation-docker:
	./scripts/test-federation-docker.sh

docs-install:
	cd docs && uv sync --frozen --no-dev

docs-build:
	cd docs && uv run --frozen bash ./zensical-docs.sh build

docs-serve:
	cd docs && uv run bash ./zensical-docs.sh serve

docs-preview:
	python3 -m http.server 8000 --directory docs/site

docs-check:
	bash scripts/check-docs.sh

# With DOCS_SCREENSHOTS_OUTPUT set, build the complete docs-assets tree into
# $(DOCS_SCREENSHOTS_OUTPUT)/assets using only Docker on the host.
docs-screenshots:
ifdef DOCS_SCREENSHOTS_OUTPUT
	bash docs/screenshots/generate-in-docker.sh "$(DOCS_SCREENSHOTS_OUTPUT)"
else
	mise -C docs/screenshots run generate
endif

docs-assets-branch:
	mise -C docs/screenshots run update-assets-branch

# Kit's sleeptest has an existing backlog (fy7j); check new findings until it is cleared.
# Pushes to main lint every package, which also fills the cache that pull
# requests restore. Other runs lint only the packages the change touches, unless
# the caller sets LINT_NEW_FLAGS and so chooses another baseline.
ifeq ($(GITHUB_EVENT_NAME),push)
LINT_NEW_FLAGS ?= --new-from-rev=HEAD^
endif
ifeq ($(origin LINT_NEW_FLAGS),undefined)
LINT_NEW_FLAGS := --new-from-merge-base=origin/main
else
LINT_PACKAGES ?= ./...
endif

# fastgcl builds custom-gcl: golangci-lint with the plugins in .custom-gcl.yml and
# a faster engine. The directory also holds the per-package results that lint and
# nilaway reuse.
GOLANGCI_LINT_DIR := $(CURDIR)/.cache/golangci-lint
CUSTOM_GCL := $(GOLANGCI_LINT_DIR)/custom-gcl

.PHONY: custom-gcl
custom-gcl: $(CUSTOM_GCL)

$(CUSTOM_GCL): .custom-gcl.yml go.mod mise.toml
	mise run custom-gcl

# LINT_GOOS=linux,windows lints for several systems in one run. Each system is a
# process of its own, with its own memory limit.
LINT_RUN := $(if $(LINT_GOOS),platforms --goos $(LINT_GOOS) --,run)

# Leave room for the OS and Go tools on 8 GiB queue runners when linting ./... cold.
lint: $(CUSTOM_GCL) lint-workflow-retries lint-install-scripts
	@if [ "$${GITHUB_ACTIONS:-}" = true ] && [ "$$(git rev-parse --is-shallow-repository)" = true ]; then \
		git fetch --no-tags --unshallow origin main:refs/remotes/origin/main; \
	fi
	@set -e; packages="$(LINT_PACKAGES)"; \
	if [ -z "$$packages" ]; then base=$$(git merge-base origin/main HEAD); packages=$$(LINT_GOOS="$(LINT_GOOS)" scripts/lint-packages.sh "$$base"); fi; \
	if [ -z "$$packages" ]; then echo 'No changed Go packages to lint.'; exit 0; fi; \
	echo "Linting:" $$packages; \
	export GOMEMLIMIT="$${GOMEMLIMIT:-5GiB}" GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_DIR)"; \
	"$(CUSTOM_GCL)" run --config .golangci.size.yml $$packages; \
	"$(CUSTOM_GCL)" $(LINT_RUN) --config .golangci.yml $(LINT_NEW_FLAGS) $$packages

vet:
	go vet ./...

# Type checks and vets the Windows build of every package. go vet compiles all
# dependencies for Windows first; golangci-lint reads their source instead.
vet-windows: $(CUSTOM_GCL)
	GOOS=windows GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_DIR)" "$(CUSTOM_GCL)" run --config .golangci.vet.yml ./...

nilaway: $(CUSTOM_GCL)
	GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_DIR)" "$(CUSTOM_GCL)" run --config .golangci.nilaway.yml ./...

fmt:
	gofmt -w .

tui:
	@tmp=$$(mktemp -d); \
	trap 'rm -rf "$$tmp"' EXIT; \
	GOFLAGS="$(GOFLAGS) -buildvcs=false" go build -o "$$tmp/kata" ./cmd/kata; \
	KATA_COLOR_MODE="$${KATA_COLOR_MODE:-dark}" "$$tmp/kata" tui

tui-demo:
	@tmp=$$(mktemp -d); \
	trap 'KATA_HOME="$$tmp/home" "$$tmp/kata" daemon stop >/dev/null 2>&1 || true; rm -rf "$$tmp"' EXIT; \
	mkdir -p "$$tmp/ws"; \
	GOFLAGS="$(GOFLAGS) -buildvcs=false" go build -o "$$tmp/kata" ./cmd/kata; \
	KATA_HOME="$$tmp/home" "$$tmp/kata" --workspace "$$tmp/ws" init --project github.com/wesm/kata --name kata >/dev/null; \
	KATA_HOME="$$tmp/home" "$$tmp/kata" --workspace "$$tmp/ws" --as alice create "fix login bug on Safari" --owner claude-4.7 --label tui --label ux >/dev/null; \
	KATA_HOME="$$tmp/home" "$$tmp/kata" --workspace "$$tmp/ws" --as wesm create "rebuild search index" --owner wesm --label infra >/dev/null; \
	KATA_HOME="$$tmp/home" "$$tmp/kata" --workspace "$$tmp/ws" --as bob close 2 >/dev/null; \
	KATA_HOME="$$tmp/home" "$$tmp/kata" --workspace "$$tmp/ws" --as alice create "purge stale tokens" --label cleanup >/dev/null; \
	KATA_HOME="$$tmp/home" KATA_COLOR_MODE=dark "$$tmp/kata" --workspace "$$tmp/ws" tui

.PHONY: clean-build clean-worktree
clean-build:
	rm -f kata kata.exe coverage.out
	rm -rf dist site docs/site web/dist

clean: clean-build
	cd web && bun run scripts/embed-assets.ts --restore-stub

# Restoring the embed stub requires installed web dependencies.
clean-worktree: clean-build
	rm -rf node_modules packages/*/node_modules web/node_modules .venv docs/.venv .cache/golangci-lint

# Workflow actions run at the commits in .github/workflows/actions.lock,
# including actions that other actions call. The organization requires
# SHA-pinned actions, and the lockfile is what satisfies that for nested refs.
# The version comes from constraints.ghActionsLock in renovate.json.
# Renovate uses the same version when it regenerates the lockfile after
# bumping an action.
GH_ACTIONS_LOCK_VERSION ?= $(shell sed -nE "s/^[[:space:]]*\"?ghActionsLock\"?:[[:space:]]*[\"']([^\"']*)[\"'].*/\1/p" renovate.json)

.PHONY: gh-actions-lock-install actions-lock actions-lock-check-local actions-lock-check

gh-actions-lock-install:
	@test -n "$(GH_ACTIONS_LOCK_VERSION)" || { echo "constraints.ghActionsLock is missing from renovate.json" >&2; exit 1; }
	@if [ "$$(gh actions-lock --version 2>/dev/null)" != "actions-lock version $(GH_ACTIONS_LOCK_VERSION)" ]; then \
		gh extension remove actions-lock >/dev/null 2>&1 || true; \
		gh extension install github/gh-actions-lock --pin $(GH_ACTIONS_LOCK_VERSION); \
	fi

# Lock every workflow action after adding or bumping a `uses:` line
actions-lock: gh-actions-lock-install
	gh actions-lock --no-interactive

# Offline check that every workflow action has a lockfile entry
actions-lock-check-local: gh-actions-lock-install
	gh actions-lock --verify-local

# Network check that the lockfile is complete and every locked commit is still valid
actions-lock-check: gh-actions-lock-install
	gh actions-lock --verify

.PHONY: install-scripts lint-install-scripts
install-scripts:
	mise run install-scripts

lint-install-scripts:
	mise run lint-install-scripts

.PHONY: lint-workflow-retries
lint-workflow-retries:
	mise run lint-workflow-retries
