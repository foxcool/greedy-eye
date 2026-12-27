# Define makefile variables for frequently used commands
# Use docker compose instead of docker-compose. deploy/.env is optional: a fresh
# clone has none, and the Atlas targets need nothing from it.
COMPOSE=docker compose -p eye $(if $(wildcard deploy/.env),--env-file deploy/.env)
# Path to the compose file
COMPOSE_FILE=deploy/compose.yaml

.PHONY: gen go-gen up debug down logs clean buf-gen buf-lint docs-api \
        test test-unit test-integration test-smoke test-smoke-loopback schema-diff \
        migrate-apply migrate-diff migrate-status migrate-baseline migrate-drift \
        lint gosec test-alerts tag-check fmt-check vet check eyectl

# Generate all code
gen: buf-gen go-gen

# Generate all files from .proto sources using buf. buf and the plugins that
# buf.gen.yaml names are installed at these exact versions into the ignored bin/,
# so nothing on PATH is needed or used. An installed version is not rebuilt.
# The plugin versions decide the generated code: move them together with it.
BUF_VERSION = v1.55.1
PROTOC_GEN_GO_VERSION = v1.36.12
PROTOC_GEN_CONNECT_GO_VERSION = v1.19.1
BUF_BIN = $(CURDIR)/bin/buf-tools

buf-gen:
	@echo "Installing buf and its plugins..."
	GOBIN="$(BUF_BIN)" go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	GOBIN="$(BUF_BIN)" go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	GOBIN="$(BUF_BIN)" go install connectrpc.com/connect/cmd/protoc-gen-connect-go@$(PROTOC_GEN_CONNECT_GO_VERSION)
	@echo "Generating protobuf files with buf..."
	PATH="$(BUF_BIN):$$PATH" "$(BUF_BIN)/buf" generate --template buf.gen.yaml
	@echo "Renaming OpenAPI spec to standard name..."
	@if [ -f docs/openapi.swagger.yaml ]; then mv docs/openapi.swagger.yaml docs/openapi.yaml; fi
	@echo "Protobuf files generated"

# Lint the .proto files with the rules in buf.yaml (CI runs this target), with the
# same pinned buf as buf-gen.
buf-lint:
	GOBIN="$(BUF_BIN)" go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	"$(BUF_BIN)/buf" lint

# Generate OpenAPI documentation
docs-api: buf-gen
	@echo "OpenAPI documentation generated in docs/api/"

# Legacy protoc command (deprecated, use buf-gen instead)
protoc: buf-gen

# Generate go code
go-gen:
	@echo "Generating go code..."
	go generate ./...

# Run all tests
test: test-unit test-integration

# Run unit tests only (matches CI: race detector + coverage)
test-unit:
	@echo "Running unit tests..."
	go test -v -race -coverprofile=coverage-unit.out -covermode=atomic ./...

# Run integration tests (requires Atlas CLI and Docker)
test-integration:
	@which atlas > /dev/null || (echo "Atlas CLI required: curl -sSf https://atlasgo.sh | sh" && exit 1)
	@echo "Running integration tests..."
	go test -v -p 1 -tags=integration ./internal/store/postgres/...

# Run smoke tests against their own stand, never against eye-dev: the suite
# truncates every table. Steps are explicit (--no-deps) so a run never recreates
# the shared postgres the dev stack is using, and each run starts from an empty,
# freshly migrated greedy_eye_smoke with a backend built from the working tree.
# API keys come from deploy/secrets.env when it exists; tests that need one skip.
#
# test-smoke-loopback runs the same suite against eye-smoke-loopback, which calls
# its own domains over the wire through a recording proxy in the test container;
# the edge tests then also assert the hops. Both use greedy_eye_smoke, so run
# them one after another. --name gives the test container the DNS name the
# stand's remotes point at.
SMOKE=$(COMPOSE) -f $(COMPOSE_FILE) --profile smoke
test-smoke: STAND=eye-smoke
test-smoke: TESTER=eye-test
test-smoke-loopback: STAND=eye-smoke-loopback
test-smoke-loopback: TESTER=eye-test-loopback
test-smoke test-smoke-loopback:
	$(SMOKE) up -d --wait postgres
	$(SMOKE) run --rm --no-deps smoke-db
	$(SMOKE) run --rm --no-deps migrate-smoke
	$(SMOKE) up -d --build --no-deps --force-recreate --wait $(STAND)
	$(SMOKE) run --rm --no-deps --name $(TESTER) $(TESTER) \
		go test -v -p 1 -tags=smoke -timeout 120s ./test/smoke/...; \
		status=$$?; $(SMOKE) rm -sf $(STAND); exit $$status

# Atlas targets all run inside the compose migrate service, against the compose
# postgres — same image and same commands an instance runs on deploy.
ATLAS=$(COMPOSE) -f $(COMPOSE_FILE) run --rm migrate
DB_URL="postgres://greedy_eye:password@postgres:5432/greedy_eye?sslmode=disable"
# The same database, scoped to the schema the application owns. Atlas keeps its
# bookkeeping in a separate "atlas" schema, so a diff must say which schema it
# is about or it reads the bookkeeping as drift.
DB_URL_PUBLIC="postgres://greedy_eye:password@postgres:5432/greedy_eye?sslmode=disable&search_path=public"
# Revisions live outside the application schema: what schema.hcl describes and
# what the database holds stay comparable.
REVISIONS=--revisions-schema atlas
# Atlas needs a scratch database to materialise schema.hcl into; the postgres
# healthcheck creates it.
ATLAS_DEV_URL="postgres://greedy_eye:password@postgres:5432/atlas_dev?sslmode=disable"

# Atlas: run the migrations this database has not run yet.
migrate-apply:
	$(ATLAS) migrate apply --url $(DB_URL) --dir "file:///migrations" $(REVISIONS)

# Atlas: turn a schema.hcl edit into a migration file.
# Usage: make migrate-diff name=holdings_excluded_source
migrate-diff:
	@test -n "$(name)" || (echo "usage: make migrate-diff name=<snake_case_what_changed>" && exit 1)
	$(ATLAS) migrate diff $(name) \
		--dir "file:///migrations" \
		--to "file:///schema.hcl" \
		--dev-url $(ATLAS_DEV_URL)

# Atlas: which migrations this database has run, and what is pending.
migrate-status:
	$(ATLAS) migrate status --url $(DB_URL) --dir "file:///migrations" $(REVISIONS)

# Atlas: mark a database that already carries the schema as being at <version>,
# so the next apply starts from there instead of trying to recreate everything.
# Run ONCE per pre-existing instance, and only after `make migrate-drift` says
# the database matches that version. Usage: make migrate-baseline version=20260902112400
migrate-baseline:
	@test -n "$(version)" || (echo "usage: make migrate-baseline version=<migration version>" && exit 1)
	$(ATLAS) migrate apply --url $(DB_URL) --dir "file:///migrations" $(REVISIONS) --baseline $(version)

# Atlas: what a database has that the desired schema does not, and vice versa.
# Read-only. This is the check to run before baselining an instance, and the
# way to find out whether an instance drifted.
migrate-drift:
	$(ATLAS) schema diff \
		--from $(DB_URL_PUBLIC) \
		--to "file:///schema.hcl" \
		--dev-url $(ATLAS_DEV_URL)

# Kept as an alias: the old name, now meaning the read-only check.
schema-diff: migrate-drift

# Build the client program into bin/, stamped so that it can say which build it
# is (see internal/eyectl/buildinfo). Releases are stamped by GoReleaser.
EYECTL_STAMP=github.com/foxcool/greedy-eye/internal/eyectl/buildinfo
eyectl:
	go build -trimpath -o bin/eyectl -ldflags "\
		-X $(EYECTL_STAMP).Version=$$(git describe --tags --always --dirty 2>/dev/null || echo dev) \
		-X $(EYECTL_STAMP).Commit=$$(git rev-parse HEAD 2>/dev/null) \
		-X $(EYECTL_STAMP).Date=$$(date -u +%Y-%m-%dT%H:%M:%SZ)" ./cmd/eyectl

# Run go vet (fast static analysis)
vet:
	go vet ./...

# gofmt ignores build tags, unlike golangci-lint, so this also covers the
# integration and smoke files that the linter's formatter never loads.
fmt-check:
	@out="$$(gofmt -l .)" || exit 1; if [ -n "$$out" ]; then echo "gofmt drift (run gofmt -w):"; echo "$$out"; exit 1; fi

# Run golangci-lint via Docker (matches CI). Build tags come from .golangci.yml.
# GOLANGCI_LINT_VERSION must move together with `version:` in the lint job of
# .github/workflows/ci.yml, or make and CI lint with different rules.
# Modules and golangci-lint's analysis cache live in named volumes, not the host
# caches: runs after the first download and re-analyse nothing unchanged, and
# the container cannot write into the host's caches.
# The digest is the multi-arch index of that exact tag, so a re-pushed tag
# cannot change what runs. Move both together.
GOLANGCI_LINT_VERSION = v2.15.0
GOLANGCI_LINT_DIGEST = sha256:fbfcfd12a6f8d7f1b97b3362ca80fc2a244d46863148c73cb88e7793af96c481
LINT_MODCACHE ?= greedy-eye-lint-gomod
LINT_CACHE ?= greedy-eye-lint-cache

# Fails when a //go:build tag is missing from run.build-tags in .golangci.yml:
# files behind an unlisted tag are not linted, and the linter does not say so.
tag-check:
	go run ./internal/tools/tagcheck

lint: fmt-check tag-check
	docker run --rm -v $(PWD):/app -v $(LINT_MODCACHE):/go/pkg/mod -v $(LINT_CACHE):/root/.cache -w /app golangci/golangci-lint:$(GOLANGCI_LINT_VERSION)@$(GOLANGCI_LINT_DIGEST) golangci-lint run -v

# Static security scan with CI's arguments (security.yml runs this target).
# Not part of `check`. The release is pinned by tag and by the digest of its
# multi-arch index, so a moved tag or new default rules cannot change the
# result without a commit here. GOTOOLCHAIN=auto lets the scanner fetch the Go
# version go.mod asks for; without it a toolchain mismatch scans zero files
# and still exits 0, so the target fails unless the summary shows Files > 0.
GOSEC_VERSION = 2.30.0
GOSEC_DIGEST = sha256:7bcf1edbab3e80d8006a28d53e7031a9c9775be8eec30679e4adc1f51d272121
GOSEC_CACHE ?= greedy-eye-gosec-gomod

gosec:
	@out="$$(docker run --rm -e GOTOOLCHAIN=auto -v $(PWD):/app -v $(GOSEC_CACHE):/go/pkg/mod -w /app ghcr.io/securego/gosec:$(GOSEC_VERSION)@$(GOSEC_DIGEST) -exclude-generated ./... 2>&1)"; \
	status=$$?; echo "$$out"; \
	if [ $$status -eq 0 ] && ! echo "$$out" | grep -Eq 'Files +: +[1-9]'; then echo "gosec scanned no files"; exit 1; fi; \
	exit $$status

# Checks the alert rules and runs their tests with promtool, in Docker. Pinned by
# tag and digest, like the linter.
PROMETHEUS_VERSION = v3.5.0
PROMETHEUS_DIGEST = sha256:63805ebb8d2b3920190daf1cb14a60871b16fd38bed42b857a3182bc621f4996

test-alerts:
	docker run --rm -v $(PWD)/deploy/monitoring:/rules:ro -w /rules --entrypoint promtool prom/prometheus:$(PROMETHEUS_VERSION)@$(PROMETHEUS_DIGEST) test rules alerts_test.yaml

# Pre-commit check: vet + lint + unit tests
check: vet lint test-unit

# Run default/development profile services in detached mode
up:
	@echo "Starting Docker Compose (default profile)..."
	$(COMPOSE) -f $(COMPOSE_FILE) --profile default up --build -d --remove-orphans

# Run debug profile services in detached mode
debug:
	@echo "Starting Docker Compose (debug profile)..."
	$(COMPOSE) -f $(COMPOSE_FILE) --profile debug up --build -d --remove-orphans

stop:
	@echo "Stopping services..."
	$(COMPOSE) -f $(COMPOSE_FILE) --profile dev stop

# Stop and remove containers, networks, volumes defined in compose
down: stop
	$(COMPOSE) -f $(COMPOSE_FILE) down --remove-orphans

# Stop and remove containers, networks, AND remove volumes (use with caution!)
clean: down
	@echo "Cleaning up Docker Compose (removing volumes)..."
	$(COMPOSE) -f $(COMPOSE_FILE) down -v --remove-orphans

# Follow logs for a eye service
logs:
	@echo "Following logs for eye_prod service..."
	$(COMPOSE) -f $(COMPOSE_FILE) logs -f eye-dev

# Follow logs for the debug service
logs-debug:
	@echo "Following logs for eye_debug service..."
	$(COMPOSE) -f $(COMPOSE_FILE) logs -f eye-debug
