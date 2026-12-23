# Revyl CLI Makefile
# Build, test, and development commands

# Version info (set via ldflags during build)
VERSION ?= $(shell cat VERSION 2>/dev/null | tr -d '[:space:]' || git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
DATE ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")

# Build flags
LDFLAGS := -ldflags "-X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)"

# Binary name
BINARY := revyl
COMPUTER_BINARY := revyl-computer

# Go commands
GOCMD := go
GOBUILD := $(GOCMD) build
GOTEST := $(GOCMD) test
GOGET := $(GOCMD) get
GOMOD := $(GOCMD) mod
GOFMT := gofmt

# Directories
CMD_DIR := ./cmd/revyl
COMPUTER_CMD_DIR := ./cmd/revyl-computer
BUILD_DIR := ./build
SCRIPTS_DIR := ./scripts

.PHONY: all build build-all build-linux-amd64 clean test lint fmt deps dev generate check-openapi-allowlist install help check vet-all setup-merge-drivers version bump-patch bump-minor bump-major device-prod-smoke device-prod-smoke-ios device-prod-smoke-android fresh-box-readiness e2e e2e-quick e2e-device e2e-local

## help: Show this help message
help:
	@echo "Revyl CLI - Development Commands"
	@echo ""
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@sed -n 's/^##//p' $(MAKEFILE_LIST) | column -t -s ':' | sed -e 's/^/ /'

## all: Build both CLI binaries
all: build

## check: Quick compile and vet check (used by pre-commit)
check:
	@echo "Checking Go code..."
	@$(GOBUILD) $(CMD_DIR)/... $(COMPUTER_CMD_DIR)/...
	@$(GOCMD) vet ./...
	@echo "✅ Go checks passed"

## vet-all: Run go vet for all release platforms (catches cross-compilation errors)
vet-all:
	@echo "Running go vet for all platforms..."
	@for os in darwin linux windows; do \
		echo "  vet $$os/amd64..." ; \
		GOOS=$$os GOARCH=amd64 $(GOCMD) vet ./... || exit 1 ; \
	done
	@echo "✅ Cross-platform vet passed"

## build: Build the revyl and revyl-computer binaries
build: revstack
	@echo "Building $(BINARY) and $(COMPUTER_BINARY)..."
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY) $(CMD_DIR)
	$(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/$(COMPUTER_BINARY) $(COMPUTER_CMD_DIR)
	@echo "Built: $(BUILD_DIR)/$(BINARY) and $(BUILD_DIR)/$(COMPUTER_BINARY)"

## build-linux-amd64: Cross-compile linux/amd64 for proof-sandbox dogfood
## Use with PROOF_SANDBOX_CLI_BINARY=$(PWD)/build/revyl-linux-amd64 on the workflow worker.
## Modal cannot run the darwin binary from revyl-copenhagen / `make build`.
build-linux-amd64: revstack
	@echo "Building $(BINARY) for linux/amd64 (proof-sandbox dogfood)..."
	@mkdir -p $(BUILD_DIR)
	GOOS=linux GOARCH=amd64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY)-linux-amd64 $(CMD_DIR)
	@echo "Built: $(BUILD_DIR)/$(BINARY)-linux-amd64"
	@echo "Dogfood: export PROOF_SANDBOX_CLI_BINARY=\"$$(cd $(BUILD_DIR) && pwd)/$(BINARY)-linux-amd64\""

## build-all: Build both CLI binaries for all release platforms
build-all: revstack
	@echo "Building for all platforms..."
	@VERSION="$(VERSION)" COMMIT="$(COMMIT)" DATE="$(DATE)" $(SCRIPTS_DIR)/build-all.sh

## install: Install both CLI binaries to $GOBIN or $GOPATH/bin
install: revstack
	@echo "Installing $(BINARY) and $(COMPUTER_BINARY)..."
	$(GOCMD) install $(LDFLAGS) $(CMD_DIR) $(COMPUTER_CMD_DIR)

## clean: Remove build artifacts
clean:
	@echo "Cleaning..."
	@rm -rf $(BUILD_DIR)
	@rm -f $(BINARY) $(COMPUTER_BINARY)

## test: Run tests with summary
test: revstack skill-copies
	@echo "Running tests..."
	@$(SCRIPTS_DIR)/go-test-summary.sh ./...

## test-coverage: Run tests with coverage
test-coverage:
	@echo "Running tests with coverage..."
	$(GOTEST) -v -coverprofile=coverage.out ./...
	$(GOCMD) tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

## lint: Run linters
lint:
	@echo "Running linters..."
	@if command -v golangci-lint &> /dev/null; then \
		golangci-lint run; \
	else \
		echo "golangci-lint not installed. Run: go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest"; \
	fi

## fmt: Format code
fmt:
	@echo "Formatting code..."
	$(GOFMT) -s -w .

## deps: Download dependencies
deps:
	@echo "Downloading dependencies..."
	$(GOMOD) download
	$(GOMOD) tidy

## generate: Generate types from cached OpenAPI spec (for CI/contributors)
generate:
	@echo "Generating types from cached OpenAPI spec..."
	@$(SCRIPTS_DIR)/generate-types.sh

## check-openapi-allowlist: Fail if runtime API paths are not explicitly reviewed
check-openapi-allowlist:
	@tmp="$$(mktemp)"; trap 'rm -f "$$tmp"' EXIT; \
	python3 $(SCRIPTS_DIR)/filter_openapi_for_cli.py \
		--input openapi.json \
		--output "$$tmp" \
		--project-dir . \
		--allowlist $(SCRIPTS_DIR)/openapi-allowlist.txt \
		--excluded-paths $(SCRIPTS_DIR)/openapi-excluded-paths.txt \
		--schema-roots $(SCRIPTS_DIR)/openapi-schema-roots.txt

## generate-fetch: Fetch fresh OpenAPI spec and generate types (for internal devs)
generate-fetch:
	@echo "Fetching fresh OpenAPI spec and generating types..."
	@$(SCRIPTS_DIR)/generate-types.sh --fetch

## dev: Run with hot reload (uses air)
dev:
	@if command -v air &> /dev/null; then \
		echo "Starting hot reload with air..."; \
		air; \
	elif command -v watchexec &> /dev/null; then \
		$(MAKE) watch; \
	else \
		echo "Neither air nor watchexec installed."; \
		echo "Install air: go install github.com/air-verse/air@latest"; \
		echo "Or watchexec: brew install watchexec"; \
		echo "Running single build instead..."; \
		$(MAKE) build; \
	fi

## watch: Watch for changes and rebuild (requires watchexec)
watch:
	@if command -v watchexec &> /dev/null; then \
		echo "Watching for changes... (Ctrl+C to stop)"; \
		watchexec -e go -- $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY) $(CMD_DIR); \
	else \
		echo "watchexec not installed. Run: brew install watchexec"; \
		exit 1; \
	fi

## setup-merge-drivers: Register custom merge drivers for generated files
setup-merge-drivers:
	@echo "Registering custom merge drivers..."
	git config merge.gen-ours.name "Auto-accept ours for generated files"
	git config merge.gen-ours.driver true
	@echo "✓ Merge driver 'gen-ours' registered (accepts ours for generated files on merge)"

## setup: Install development tools and configure merge drivers
## Tool versions are pinned for reproducibility — update explicitly when upgrading.
setup: setup-merge-drivers
	@echo "Installing development tools..."
	go install github.com/air-verse/air@v1.61.7
	go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.6.0
	go install github.com/golangci/golangci-lint/cmd/golangci-lint@v1.64.8
	go install gotest.tools/gotestsum@v1.13.0
	brew install watchexec || true
	@echo "Done! Run 'make dev' to start development with hot reload."

## run: Run the CLI (pass ARGS for arguments)
run:
	@$(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY) $(CMD_DIR)
	@$(BUILD_DIR)/$(BINARY) $(ARGS)

## device-prod-smoke: Build the local CLI and run the prod device smoke script
device-prod-smoke: build
	@REVYL_BIN=$(BUILD_DIR)/$(BINARY) $(SCRIPTS_DIR)/device_prod_smoke.sh $(ARGS)

## device-prod-smoke-ios: Build the local CLI and run the iOS prod device smoke script
device-prod-smoke-ios: build
	@REVYL_BIN=$(BUILD_DIR)/$(BINARY) $(SCRIPTS_DIR)/device_prod_smoke.sh --platform ios $(ARGS)

## device-prod-smoke-android: Build the local CLI and run the Android prod device smoke script
device-prod-smoke-android: build
	@REVYL_BIN=$(BUILD_DIR)/$(BINARY) $(SCRIPTS_DIR)/device_prod_smoke.sh --platform android $(ARGS)

## fresh-box-readiness: From an empty Linux container, install the released CLI and reach a live iOS and Android device
fresh-box-readiness:
	@$(SCRIPTS_DIR)/fresh_box_readiness.sh $(ARGS)

# ---------- Version management ----------

# Read the current version from the VERSION file
CURRENT_VERSION := $(shell cat VERSION 2>/dev/null | tr -d '[:space:]')

## version: Print the current version from the VERSION file
version:
	@echo "$(CURRENT_VERSION)"

## bump-patch: Bump patch version (e.g. 0.1.1 -> 0.1.2) and sync all version files
## bump-minor: Bump minor version (e.g. 0.1.1 -> 0.2.0) and sync all version files
## bump-major: Bump major version (e.g. 0.1.1 -> 1.0.0) and sync all version files
bump-patch:
	@OLD="$(CURRENT_VERSION)" ; \
	MAJOR=$$(echo "$$OLD" | cut -d. -f1) ; \
	MINOR=$$(echo "$$OLD" | cut -d. -f2) ; \
	PATCH=$$(echo "$$OLD" | cut -d. -f3) ; \
	NEW="$$MAJOR.$$MINOR.$$((PATCH + 1))" ; \
	$(MAKE) _set-version OLD="$$OLD" NEW="$$NEW"

bump-minor:
	@OLD="$(CURRENT_VERSION)" ; \
	MAJOR=$$(echo "$$OLD" | cut -d. -f1) ; \
	MINOR=$$(echo "$$OLD" | cut -d. -f2) ; \
	NEW="$$MAJOR.$$((MINOR + 1)).0" ; \
	$(MAKE) _set-version OLD="$$OLD" NEW="$$NEW"

bump-major:
	@OLD="$(CURRENT_VERSION)" ; \
	MAJOR=$$(echo "$$OLD" | cut -d. -f1) ; \
	NEW="$$((MAJOR + 1)).0.0" ; \
	$(MAKE) _set-version OLD="$$OLD" NEW="$$NEW"

# Internal target: write the new version to all version files.
# Called by bump-patch, bump-minor, bump-major with OLD and NEW variables.
_set-version:
	@echo "Bumping version: $(OLD) -> $(NEW)"
	@printf "$(NEW)\n" > VERSION
	@sed -E -i.bak 's/"version": "[0-9]+\.[0-9]+\.[0-9]+"/"version": "$(NEW)"/' npm/package.json && rm -f npm/package.json.bak
	@sed -E -i.bak 's/^version = "[0-9]+\.[0-9]+\.[0-9]+"/version = "$(NEW)"/' python/pyproject.toml && rm -f python/pyproject.toml.bak
	@uv lock --project python
	@sed -E -i.bak 's/^__version__ = "[0-9]+\.[0-9]+\.[0-9]+"/__version__ = "$(NEW)"/' python/revyl/_binary.py && rm -f python/revyl/_binary.py.bak
	@sed -E -i.bak 's#(img\.shields\.io/badge/version-)[0-9]+\.[0-9]+\.[0-9]+(-[^"]*)#\1$(NEW)\2#' README.md && rm -f README.md.bak
	@echo "Updated files:"
	@echo "  VERSION                    $(NEW)"
	@echo "  npm/package.json           $(NEW)"
	@echo "  python/pyproject.toml      $(NEW)"
	@echo "  python/uv.lock             $(NEW)"
	@echo "  python/revyl/_binary.py    $(NEW)"
	@echo "  README.md                  $(NEW)"
	@echo ""
	@echo "Next steps:"
	@echo "  git add -A && git commit -m 'chore: bump version to $(NEW)'"
	@echo "  Then merge to main to trigger a release."

# ---------- E2E regression suite ----------

## e2e: Run all e2e regression tests (auto-detects local backend or staging)
e2e:
	@echo "Running e2e regression tests..."
	@if command -v gotestsum &> /dev/null; then \
		gotestsum --format testdox -- -tags e2e -v -timeout 15m ./e2e/... ; \
	else \
		$(GOTEST) -tags e2e -v -timeout 15m ./e2e/... ; \
	fi

## e2e-quick: Run non-device e2e tests only (faster, no device session needed)
e2e-quick:
	@echo "Running quick e2e tests (no device)..."
	@if command -v gotestsum &> /dev/null; then \
		gotestsum --format testdox -- -tags e2e -v -timeout 10m -run 'Test(Auth|Test|Workflow|App|Module|Tag|Variable|Script|Sync|CLI|Error|TUI)' ./e2e/... ; \
	else \
		$(GOTEST) -tags e2e -v -timeout 10m -run 'Test(Auth|Test|Workflow|App|Module|Tag|Variable|Script|Sync|CLI|Error|TUI)' ./e2e/... ; \
	fi

## e2e-device: Run device e2e tests only (requires REVYL_E2E_DEVICE=true)
e2e-device:
	@echo "Running device e2e tests..."
	@REVYL_E2E_DEVICE=true $(GOTEST) -tags e2e -v -timeout 15m -run TestDevice ./e2e/...

## e2e-local: Run CLI-local tests only (zero backend, always passes)
e2e-local:
	@echo "Running local CLI tests (no backend needed)..."
	@$(GOTEST) -tags e2e -v -timeout 2m -run TestCLILocal ./e2e/...

.PHONY: computer-integration
## computer-integration: Run the synthetic computer HTTP/CLI test (monorepo environment)
computer-integration: build
	@env -i HOME="$$HOME" PATH="$$PATH" OTEL_SDK_DISABLED=true \
		PYTHONPATH="$(abspath ../cognisim_backend):$(abspath ../cognisim_schemas):$(abspath ../cognisim_python_cli)" \
		../.venv/bin/python -m pytest -o addopts= -q e2e/test_computer_cli.py

# Development shortcuts
.PHONY: r b t

## r: Shortcut for 'make run'
r: run

## b: Shortcut for 'make build'
b: build

## t: Shortcut for 'make test'
t: test

.PHONY: sync-skills skill-copies check-skills

## sync-skills: Regenerate every skill copy from integrations/skills/ and the packages that copy them
sync-skills:
	@$(GOCMD) run ./cmd/sync-skills
	@$(MAKE) --no-print-directory sync-router-references sync-cursor-plugin-skills sync-codex-plugin

## skill-copies: Write the skill copies Git ignores, which packages publish but the monorepo does not commit
skill-copies:
	@$(GOCMD) run ./cmd/sync-skills --ignored

## check-skills: Fail when a skill copy is stale
check-skills:
	@$(GOCMD) run ./cmd/sync-skills --check
	@$(MAKE) --no-print-directory check-router-references check-codex-plugin

.PHONY: sync-codex-plugin check-codex-plugin

sync-codex-plugin:
	@$(GOCMD) run ./cmd/sync-codex-plugin
	@$(MAKE) --no-print-directory record-pinned-commands

check-codex-plugin:
	@$(GOCMD) run ./cmd/sync-codex-plugin --check
	@$(MAKE) --no-print-directory record-pinned-commands CHECK=1
	@$(GOCMD) test ./cmd/sync-codex-plugin ./plugins/revyl ./cursor-plugin ./internal/cursorpluginrelease

.PHONY: package-openai-plugin check-openai-plugin prepare-openai-plugin-icon

prepare-openai-plugin-icon:
	@command -v rsvg-convert >/dev/null || { echo "Install librsvg's rsvg-convert to render the OpenAI plugin icon" >&2; exit 1; }
	@mkdir -p plugins/revyl-openai/assets
	@rsvg-convert --width 400 --height 400 --output plugins/revyl-openai/assets/icon.png cursor-plugin/assets/icon.svg

package-openai-plugin: skill-copies
	@$(GOCMD) run ./cmd/package-openai-plugin $(ARGS)

check-openai-plugin:
	@$(GOCMD) test ./cmd/package-openai-plugin

# Router skill references
# skills/revyl-cli/references/ is generated from the model-invocable leaf
# packages, which stay the maintained source of each workflow guide.
.PHONY: sync-router-references check-router-references

## sync-router-references: Regenerate skills/revyl-cli/references/ from the leaf skills
sync-router-references:
	@$(GOCMD) run ./cmd/sync-router-references --root "$(CURDIR)"

## check-router-references: Fail when skills/revyl-cli/references/ is stale
check-router-references:
	@$(GOCMD) run ./cmd/sync-router-references --root "$(CURDIR)" --check

# revstack skills
# skills/revstack.json pins one RevylAI/revstack release asset by version and
# SHA-256. `revstack` downloads, verifies and extracts it into the gitignored
# internal/revstack/bundle/ that go:embed reads, and skips the download when
# the bundle already matches. REVSTACK_DIR=<checkout> builds an unpinned
# bundle from a local revstack checkout, offline; releases refuse it.
.PHONY: revstack check-revstack bump-revstack

## revstack: Download, verify and extract the pinned revstack skills for go:embed
revstack:
	@$(GOCMD) run ./cmd/revstack fetch --root "$(CURDIR)"

## check-revstack: Fail unless the embedded revstack skills are the pinned release
check-revstack:
	@$(GOCMD) run ./cmd/revstack check --root "$(CURDIR)"

## bump-revstack: Pin revstack release VERSION=vX.Y.Z (rewrites version and sha256)
bump-revstack:
	@$(GOCMD) run ./cmd/revstack bump --root "$(CURDIR)" --version "$(VERSION)"

# Cursor plugin skill sync
# Copied skills come from skills/ (source of truth, embedded by embed.go),
# rendered for the plugin's pinned CLI runtime by internal/pinnedskills.
# revyl-cloud-agent and revyl-ci-sync are maintained directly in
# cursor-plugin/skills/; revyl-proof-ci and revyl-proof-automation come from
# integrations/skills/ through sync-skills.
.PHONY: record-pinned-commands sync-cursor-plugin-skills prepare-cursor-plugin-release cursor-plugin-release cursor-plugin-bump-patch cursor-plugin-bump-minor cursor-plugin-bump-major

CURSOR_PLUGIN_COPY_SKILLS := \
	revyl-cli-dev-loop \
	revyl-cli-auth-bypass

CLI_PACKAGE_DIR := $(patsubst %/,%,$(dir $(abspath $(lastword $(MAKEFILE_LIST)))))

## record-pinned-commands: Record the command tree of each release the plugins pin and remove the others (CHECK=1 only verifies)
record-pinned-commands:
	@$(GOCMD) -C "$(CLI_PACKAGE_DIR)" run ./cmd/record-pinned-commands --root "$(CLI_PACKAGE_DIR)" $(if $(filter 1 true yes,$(CHECK)),--check,)

## sync-cursor-plugin-skills: Regenerate the copied skills under cursor-plugin/skills/
sync-cursor-plugin-skills:
	@$(GOCMD) -C "$(CLI_PACKAGE_DIR)" run ./cmd/sync-cursor-plugin-skills --root "$(CURDIR)" $(CURSOR_PLUGIN_COPY_SKILLS)

## prepare-cursor-plugin-release: Pin a published CLI runtime into the Cursor plugin
prepare-cursor-plugin-release:
	@$(GOCMD) run ./cmd/prepare-cursor-plugin-release \
		$(if $(PLUGIN_VERSION),--plugin-version "$(PLUGIN_VERSION)",) \
		$(if $(RUNTIME_VERSION),--runtime-version "$(RUNTIME_VERSION)",) \
		$(if $(BUMP),--bump "$(BUMP)",) \
		$(if $(filter 1 true yes,$(CHECK)),--check,)
	@$(MAKE) --no-print-directory record-pinned-commands CHECK="$(CHECK)"

## cursor-plugin-release: Sync copied skills, pin the runtime, and verify in one invocation
cursor-plugin-release:
	@$(MAKE) sync-cursor-plugin-skills
	@$(MAKE) prepare-cursor-plugin-release PLUGIN_VERSION="$(PLUGIN_VERSION)" RUNTIME_VERSION="$(RUNTIME_VERSION)" BUMP="$(BUMP)"
	@$(MAKE) prepare-cursor-plugin-release PLUGIN_VERSION="$(PLUGIN_VERSION)" RUNTIME_VERSION="$(RUNTIME_VERSION)" BUMP="$(BUMP)" CHECK=1

## cursor-plugin-bump-patch: Bump plugin patch (e.g. 0.1.1 -> 0.1.2) and pin VERSION
cursor-plugin-bump-patch:
	@$(MAKE) cursor-plugin-release BUMP=patch
	@$(MAKE) _cursor-plugin-print-next-steps

## cursor-plugin-bump-minor: Bump plugin minor (e.g. 0.1.2 -> 0.2.0) and pin VERSION
cursor-plugin-bump-minor:
	@$(MAKE) cursor-plugin-release BUMP=minor
	@$(MAKE) _cursor-plugin-print-next-steps

## cursor-plugin-bump-major: Bump plugin major (e.g. 0.1.2 -> 1.0.0) and pin VERSION
cursor-plugin-bump-major:
	@$(MAKE) cursor-plugin-release BUMP=major
	@$(MAKE) _cursor-plugin-print-next-steps

# Internal target: print bump-patch-style next steps after a plugin pin write.
_cursor-plugin-print-next-steps:
	@PLUGIN_VERSION=$$(sed -n 's/^[[:space:]]*"plugin_version": "\([^"]*\)".*/\1/p' cursor-plugin/runtime-manifest.json | head -1) ; \
	RUNTIME_VERSION=$$(sed -n 's/^[[:space:]]*"runtime_version": "\([^"]*\)".*/\1/p' cursor-plugin/runtime-manifest.json | head -1) ; \
	echo "Next steps:" ; \
	echo "  git add cursor-plugin/.cursor-plugin/plugin.json .cursor-plugin/marketplace.json cursor-plugin/runtime-manifest.json internal/pinnedskills/commands && git commit -m 'chore: bump Cursor plugin to $$PLUGIN_VERSION (runtime $$RUNTIME_VERSION)'" ; \
	echo "  Merge to main so public RevylAI/revyl-cli updates." ; \
	echo "  Marketplace re-index is separate and approval-gated."
