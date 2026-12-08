# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Go 1.27 REST API (module `github.com/PhantomX7/athleton`): gin + GORM (PostgreSQL) + uber-go/fx, Atlas migrations, Casbin RBAC, JWT auth, S3 storage, Bleve search. `README.md` has the full Make target list and the authorization model; this file covers what you need across files to change code safely.

## Commands

```bash
make run                      # go run cmd/main.go (needs .env and a reachable Postgres)
make test                     # go test ./... -coverprofile cp.out
go test ./internal/modules/admin_role/service -run TestAdminRoleServiceIndex -count=1   # one test
go test ./internal/integration/... -count=1                                             # HTTP-level suite
make lint                     # golangci-lint v2.15.0, pinned in CI too (make lint-fix to autofix, make fmt for gofmt+goimports)
go -C cmd/migrate-create test ./... -count=1                                            # migration tool: its own Go module, outside ./...
make swag                     # regenerate docs/ after changing handler annotations or response types
make mocks                    # regenerate moq mocks after changing a mocked interface
make gorm-gen                 # regenerate internal/generated after changing a model struct
make migrate-create name=add_widget_table   # diff GORM models vs committed migrations -> verified up/down SQL
make migrate-create name=verify_schema_sync # must print "Schema is synced. No migration needed."
make migrate-up               # apply migrations with the Atlas CLI (migrate-down / migrate-status / migrate-hash also exist)
make module module_name=widget              # scaffold a module (see "Adding a module")
make seed                     # seed root + admin users; fails without ADMIN_DEFAULT_PASSWORD
```

- Repository and integration tests run on in-memory SQLite (`glebarez/sqlite`, pure Go), so they need neither Postgres nor Docker. The exception is `cmd/migrate-create`: its tests need a local PostgreSQL whose role can create databases, skip when none is reachable, and must run in CI (`MIGRATION_TEST_DATABASE=required`). CI additionally runs `-race`, which needs cgo and is not expected to work on every dev machine.
- `cmd/migrate-create` is a **separate Go module** (own `go.mod`), so its dependencies, including pg-schema-diff's end-of-life `pgx/v4`, stay out of the server's module. Root `./...` commands skip it; run `go -C cmd/migrate-create <cmd> ./...` for it (`make test`, `make lint`, lefthook and CI already do). Changing the Go version means updating both `go.mod` files; CI reads it from the root `go.mod`.
- `make migrate-create` is a Go program (`cmd/migrate-create`), not the Atlas CLI. It needs a local PostgreSQL on a loopback `DATABASE_HOST` whose role has CREATEDB, or Docker as a fallback. It works in throwaway `athleton_migrate_*` databases and never touches `DATABASE_DATABASE`. Only `migrate-up/-down/-status/-hash` need the Atlas CLI.
- lefthook hooks run `golangci-lint fmt`, `go vet`, and fast lint on commit, and `go test ./...` on push. Fix failures rather than using `--no-verify`.
- **Pushing to `main` deploys to the production VPS** (`.github/workflows/deploy.yml`, gated on tests). Do not push to `main` unless asked.

## Architecture

### Startup and dependency injection

`cmd/main.go` loads config, initialises the logger, then builds one fx app (`appOptions`): providers for the DB, middleware bundle, validator and gin engine, then `libs.Module` (transaction manager, S3, Bleve, Casbin) and `modules.Module` (every feature module), then invokes `routes.RegisterRoutes`, `StartCron`, `StartServer`. `cmd/main_test.go` validates the whole graph with `fx.ValidateApp`, so a constructor whose dependency has no provider fails that test.

### Feature modules

Each domain lives in `internal/modules/<name>/` as `module.go`, `routes.go`, `controller/`, `service/`, `repository/`. Every layer is an exported interface, an unexported implementation, and a `New<X>` constructor that takes the layer below as an interface. `admin_role` is the reference CRUD module; copy its patterns.

`module.go` provides the three constructors and registers `NewRoutes` into the fx group `group:"routes"` as a `routes.Registrar`. The router iterates that group at startup, so a module missing that provider compiles but serves nothing. `internal/modules/modules.go` aggregates all modules.

### Routing and authorization

`routes.Context` hands each registrar three groups: `Root` (`/api/v1`), `Public` (`/api/v1/public`), and `Admin` (`/api/v1/admin`). The `Admin` group already runs `AdminRateLimiter -> RequireAuth -> RequireRole(admin, root) -> RequirePasswordChanged`. Every admin route must still add its own `ctx.MW.RequirePermission(permissions.X)` guard.

Permissions are `resource:action` constants in `pkg/constants/permissions`. A test fails if a declared constant is missing from the registry. They are enforced through Casbin (`libs/casbin`) keyed by admin-role ID; the `root` role bypasses checks.

Casbin persists policies through its own GORM adapter and **does not join application transactions**. Services therefore commit the DB transaction first and sync Casbin afterwards, with compensating logic (see `admin_role/service`). Keep that ordering.

### Request, error and response conventions

- Controllers never write error JSON. On bind failure: `_ = ctx.Error(err).SetType(gin.ErrorTypeBind)`; on any other error: `_ = ctx.Error(err)`; then return. The `ErrorHandler` middleware classifies by error value: `validator.ValidationErrors` -> 400, `*errors.AppError` -> its code, anything else -> 500. Do not use `ErrorTypePublic`/`ErrorTypePrivate`.
- Services and repositories return `pkg/errors` constructors (`NewNotFoundError`, `NewBadRequestError`, `NewConflictError`, `NewInternalServerError`, ...).
- Success bodies use the `pkg/response` envelope. List endpoints use `BuildPaginationResponse`, which requires the model to implement `ToResponse()`; return DTOs, not raw models.
- The global middleware order in `bootstrap.SetupServer` is deliberate (request ID first, error handler last).
- Custom binding tags from `pkg/validator`: `unique=table.column` (create), `unique=table.column.idcolumn.IDField` (update, self-excluding), `exist`, `filesize`, `fileext`, `filemime`. For update DTOs, set the ID field from the path param **before** `ShouldBind`.

### Data access

- Repositories embed `repository.BaseRepository[T]` (`pkg/repository`) for `Create/Update/Delete/FindByID/FindAll/Count` and add their own queries.
- Always query through `r.GetDB(ctx)`, never `r.DB`: it returns the transaction stored in the context by `txManager.ExecuteInTransaction`. Nested `ExecuteInTransaction` calls join the outer transaction.
- Use the typed field helpers in `internal/generated` (`gorm.G[models.X](db).Where(generated.X.Name.Eq(v))`) instead of string column names. See `docs/gorm-cli.md`.
- List endpoints build a whitelist `pagination.FilterDefinition` of allowed filters and sorts in the controller. See `pkg/pagination/pagination.md`.
- Audit rows are written asynchronously via `internal/audit` (`audit.RecordAction`) and drained on shutdown.

### Schema and migrations

GORM structs in `internal/models` are the schema source of truth, plus hand-written SQL in `database/schema/` for what GORM cannot express (the `user_role` enum). `go run ./database` prints the DDL for the models listed **explicitly** in `schemaModules()` in `database/main.go`. A model missing from that list is invisible to migrations. The order does not change the full schema; it only shapes the per-module scopes of `-through` / `migration_module=`, which exist for rebuilding the initial chain and are not used for ordinary changes. `casbin_rule` is deliberately absent; Casbin's adapter creates that table at startup.

`make migrate-create` replays the committed `.up.sql` files into one throwaway database, loads the model schema into another, plans up and down SQL (Atlas library for tables, indexes, constraints and enums; pg-schema-diff for functions and triggers), and applies the plan to prove it closes the gap before writing the pair and `atlas.sum`. Read the generated SQL before committing it.

Migrations live in `database/migrations` in golang-migrate format. Never edit one that has been applied anywhere: deploys validate `atlas.sum`. `make migrate-hash` is only for a new, unapplied migration you edited on purpose. `TestAtlasPlansRelationalSchemaFromProjectHistory` fails when models and migrations have drifted, so a model change needs its migration in the same commit. See `.claude/skills/db-migration/SKILL.md` for the full workflow.

### Configuration

`pkg/config` loads env vars and `.env` through viper. To add a key: add the struct field with its `mapstructure` tag, add a `setDefaults` entry (a reflection test enforces this), add validation if it is required, and mirror it in `.env.example` (manual; nothing enforces it).

### Generated code: do not edit by hand

| Path | Regenerate with |
| --- | --- |
| `internal/generated/` | `make gorm-gen` |
| `**/mocks/mock.go` | `make mocks` |
| `docs/docs.go`, `docs/swagger.{json,yaml}` | `make swag` |

## Adding a module

`make module module_name=widget` scaffolds the module, model and DTO, registers it in `modules.go`, adds `widget:create/read/update/delete` permissions, guards the generated routes, refreshes `internal/generated`, appends the model to `schemaModules()` in `database/main.go`, and generates the moq mocks the scaffolded tests use. It refuses to overwrite unless `force=1`. Steps it does not do:

1. Run `make migrate-create name=create_widgets_table`, read the SQL, then `make migrate-up`. Until that migration exists the drift test fails.
2. Run `make swag`.
3. Wire the module into `internal/integration/harness/harness.go` if it needs integration tests; the harness builds the app by hand, not through fx.
4. Grant the new permissions to admin roles (only `root` passes without them).

## Testing conventions

- Mocks are generated with **moq** into a sibling `mocks` package and used as `&mocks.FooMock{BarFunc: ...}`. Do not hand-write mocks or introduce testify/mock, mockery or gomock.
- Tests live in external packages (`package service_test`) and assert with testify `require`.
- Service tests mock the repository, Casbin client and transaction manager. Repository tests open `sqlite.Open(":memory:")` and `AutoMigrate` the models they need. `SELECT ... FOR UPDATE` is a no-op on SQLite, so locking behaviour is not exercised by tests.
- Integration tests under `internal/integration/<domain>` use `harness.New(t)`, `app.LoginAs`, `app.Request` and `harness.DecodeEnvelope` against the real router and middleware chain.

## Lint rules that affect how code is written

`.golangci.yml` enables revive's `exported` and `package-comments` rules: every exported identifier and every package needs a doc comment. goimports groups `github.com/PhantomX7/athleton` imports separately. `gosec`, `errorlint`, `contextcheck` and `noctx` are on; test files are exempt from `gosec`, `errcheck`, `unparam` and `revive`.
