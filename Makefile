app-name=athleton

# -include: don't die in a fresh checkout that has no .env yet
-include .env
export

# Database settings from .env file, with defaults
DATABASE_DRIVER   ?= postgres
DATABASE_HOST     ?= localhost
DATABASE_PORT     ?= 5432
DATABASE_USERNAME ?= postgres
DATABASE_PASSWORD ?= postgres
DATABASE_DATABASE ?= athleton
DATABASE_SSLMODE  ?= disable
name    		  ?= new_migration
migration_module  ?=
module_name       ?=
model             ?= 1
dto               ?= 1
permissions       ?= 1
force             ?= 0

# Construct database URL for Atlas
DATABASE_URL := "$(DATABASE_DRIVER)://$(DATABASE_USERNAME):$(DATABASE_PASSWORD)@$(DATABASE_HOST):$(DATABASE_PORT)/$(DATABASE_DATABASE)?sslmode=$(DATABASE_SSLMODE)"
# The generator defaults -model/-dto/-permissions to true, so only opt-outs and -force are passed through.
GENERATOR_FLAGS := $(if $(filter 0 false no,$(model)),-model=false,) $(if $(filter 0 false no,$(dto)),-dto=false,) $(if $(filter 0 false no,$(permissions)),-permissions=false,) $(if $(filter 1 true yes,$(force)),-force,)

.PHONY: dep vendor dev run migrate-create migrate-up migrate-down migrate-status migrate-hash \
	debug swag swag-format lint lint-fix fmt lint-install vuln hooks-install hooks-uninstall \
	hooks-run test test-html module generate-module gorm-gen mocks seed build

dep:
	go mod tidy
	go -C cmd/migrate-create mod tidy

vendor:
	go mod vendor

dev:
	go build -o bin/${app-name} cmd/main.go
	./bin/${app-name}

run:
	@echo "Running the application..."
	go run cmd/main.go

# Usage: make migrate-create name=my_migration_name
# Compares the committed migrations with the GORM models and writes a verified
# up/down pair when they differ. Needs a local PostgreSQL whose role can create
# databases, or Docker; it does not need the Atlas CLI. See cmd/migrate-create.
# Fresh per-module chain: add migration_module=admin_role, then user, etc.
# The module scope is cumulative; omit it for ordinary full-schema changes.
# The tool is its own Go module, so its dependencies (pg-schema-diff pulls in
# the end-of-life pgx/v4) never reach the server's module graph.
migrate-create: export MIGRATION_NAME = $(name)
migrate-create: export MIGRATION_MODULE = $(migration_module)
migrate-create:
	@go -C cmd/migrate-create run -mod=readonly . -root ../..

migrate-up:
	@echo "Applying migrations..."
	@atlas migrate apply --dir file://database/migrations?format=golang-migrate --url "$(DATABASE_URL)"

migrate-down:
	@echo "Reverting migrations..."
	@atlas migrate down --env gorm --dir file://database/migrations?format=golang-migrate --url "$(DATABASE_URL)"

migrate-status:
	@echo "Checking migration status..."
	@atlas migrate status --dir file://database/migrations?format=golang-migrate --url "$(DATABASE_URL)"

migrate-hash:
	@echo "Re-hashing migration files..."
	@atlas migrate hash --dir file://database/migrations?format=golang-migrate

debug:
	@echo "MIGRATION_NAME: $(name)"

swag:
	swag fmt
	swag init -g cmd/main.go -q

swag-format:
	swag fmt

# cmd/migrate-create is a separate module, which ./... does not reach.
lint:
	@echo "Running golangci-lint..."
	@golangci-lint run ./...
	@cd cmd/migrate-create && golangci-lint run ./...

lint-fix:
	@echo "Running golangci-lint with --fix..."
	@golangci-lint run --fix ./...
	@cd cmd/migrate-create && golangci-lint run --fix ./...

fmt:
	@echo "Running formatters..."
	@golangci-lint fmt
	@cd cmd/migrate-create && golangci-lint fmt

# Keep in step with the version pinned in .github/workflows/lint.yml.
lint-install:
	@echo "Installing golangci-lint v2.15.0..."
	@go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0

# Scan the dependency tree for known vulnerabilities. govulncheck is path-aware:
# it only reports advisories that reach code the binary actually calls, so the
# signal is low-noise. Run via `go run` so nothing needs installing first.
# The second scan covers the dev-only migration tool. It reports the pgx/v4
# advisories that have no fix, so it never fails the target (leading -).
vuln:
	@echo "Running govulncheck..."
	@go run golang.org/x/vuln/cmd/govulncheck@latest ./...
	@echo "Running govulncheck on cmd/migrate-create (informational)..."
	-@go -C cmd/migrate-create run golang.org/x/vuln/cmd/govulncheck@latest ./...

hooks-install:
	@echo "Installing lefthook and git hooks..."
	@go install github.com/evilmartians/lefthook/v2@latest
	@lefthook install

hooks-uninstall:
	@echo "Uninstalling git hooks..."
	@lefthook uninstall

hooks-run:
	@lefthook run pre-commit --all-files

test:
	go test ./... -coverprofile cp.out
	go -C cmd/migrate-create test ./...

test-html:
	go test $$(go list ./... | grep -v /mock/) -coverprofile cp.out
	go tool cover -html=cp.out

# Usage: make generate-module module_name=inventory_item [model=0] [dto=0] [permissions=0] [force=1]
generate-module:
	$(if $(strip $(module_name)),,$(error Usage: make generate-module module_name=<feature_name> [model=0] [dto=0] [permissions=0] [force=1]))
	@echo "Generating module '$(module_name)' with flags: $(GENERATOR_FLAGS)"
	go run ./cmd/generate/main.go -name $(module_name) $(GENERATOR_FLAGS)

module: generate-module

# Regenerate GORM CLI field helpers from internal/models into internal/generated.
# Uses the go.mod tool directive (gorm.io/cli/gorm) — nothing to install.
gorm-gen:
	@echo "Generating GORM CLI field helpers..."
	go generate ./internal/models/...

# Regenerate interface mocks (moq). Runs only the //go:generate directives whose
# command matches "moq", so it never triggers gorm-gen. moq is a go.mod tool
# directive (github.com/matryer/moq) — nothing to install.
mocks:
	@echo "Generating interface mocks..."
	go generate -run moq ./...

seed:
	go run ./database/seeder/main.go

build:
	GOOS=linux GOARCH=amd64 go build -o bin/${app-name} cmd/main.go
