---
name: db-migration
description: Use before changing the database schema in this repo — adding or changing a GORM model, column, index, enum or foreign key, or creating, editing, applying, rolling back or verifying a migration in database/migrations. Covers make migrate-create (no Atlas CLI or login), schemaModules() registration, atlas.sum, down files, and the drift test.
---

# Database migrations (athleton)

The schema source of truth is the GORM models in `internal/models/` plus the hand-written SQL in `database/schema/schema.sql` (today: the `user_role` enum). Migrations in `database/migrations/` are **generated** from that, never written from scratch.

## Workflow for a schema change

1. **Change the model** in `internal/models/`. For a new model, `make module module_name=foo` scaffolds it, appends it to `schemaModules()` in `database/main.go` and runs gorm-gen.
2. **Model added by hand? Register it** in `schemaModules()` in `database/main.go`. A model missing from that list is invisible to migrations. Append it at the end.
3. **Objects GORM cannot describe** (enum types, functions, triggers) go in `database/schema/schema.sql`.
4. **Refresh generated helpers** if a model struct changed: `make gorm-gen` (writes `internal/generated/`; never hand-edit those files).
5. **Generate the migration:**

   ```bash
   make migrate-create name=add_foo_column
   ```

   It writes `database/migrations/<UTC YYYYMMDDHHMMSS>_<name>.up.sql` and `.down.sql` and rewrites `atlas.sum`. It prints `Schema is synced. No migration needed.` if nothing changed.
   - Always pass `name=` (the default is `new_migration`). Use snake_case: `create_<table>_table`, `add_<column>_to_<table>`, or a short verb phrase.
   - Do **not** pass `migration_module=` for normal changes. It only exists to rebuild the initial chain module by module from an empty directory. Against today's history it would plan drops of every later table.
6. **Read the generated SQL.** Check that the up file does what you intended and that the down file reverses it. Look for unintended drops: a renamed column is planned as drop + add, which loses data.
7. **Verify sync:**

   ```bash
   make migrate-create name=verify_schema_sync
   ```

   It must print `Schema is synced. No migration needed.` If it writes files instead, delete that stray pair and restore `atlas.sum`: `git checkout database/migrations/atlas.sum` if your real migration is already committed, otherwise `make migrate-hash`. Then fix the mismatch and repeat.
8. **Run the tests:** `go -C cmd/migrate-create test ./... -count=1` and `go test ./database/ -count=1`, then `make test` (it runs both modules).
9. **Apply locally:** `make migrate-up` (needs the Atlas CLI; `make migrate-status` shows what is pending).

Commit the model change and its migration together. The drift test fails on a model change that has no migration.

## What migrate-create needs

No Atlas CLI and no Atlas login. It is a Go program (`cmd/migrate-create/`) built on the Atlas library and pg-schema-diff. It replays every committed `.up.sql` into a throwaway database, loads the schema the models describe into a second one, plans the up and down SQL, and applies the plan to prove that it closes the gap before it writes anything.

It needs **one** of:

- A local PostgreSQL on a loopback `DATABASE_HOST` whose role has **CREATEDB**. `make` passes `DATABASE_*` from `.env`; the defaults are `postgres`/`postgres` on `localhost:5432`. It creates and drops `athleton_migrate_<hex>` databases and never touches `DATABASE_DATABASE`.
- Docker running. This is the fallback: it starts a `postgres:15` container and removes it afterwards. A `DATABASE_HOST` outside loopback forces this path.

Common failures:

- **Checksum mismatch in `atlas.sum`**: a committed migration was edited, or a file was saved with CRLF endings. Restore the file. Run `make migrate-hash` only for a new, unapplied migration that you edited on purpose.
- **`missing down migration for ...`**: every `.up.sql` needs its `.down.sql`. Restore the missing file.
- **`schema still differs after applying plan`**: the planners cannot express the change, usually a function, trigger or check expression. Simplify it.
- **`migration history changed during planning; rerun make migrate-create`**: rerun. A stale lock or `pending.json` in `database/migrations/tmp/migrate-create/` is resumed automatically.
- **Leftover `athleton_migrate_*` databases**: a run that was killed cannot clean up. Those databases are disposable; drop them.

## Rules

- **Never edit a migration that has been applied anywhere.** Pushing to `main` runs `make migrate-up` on the production VPS (`.github/workflows/deploy.yml`), and Atlas refuses a directory whose files no longer match `atlas.sum`. To change past behaviour, add a new migration.
- **Keep migrations backward compatible.** The deploy applies the migration and then restarts the app, so the previous binary runs against the new schema for a moment. Split a breaking change into an expand step and a later contract step.
- **LF line endings only.** `.gitattributes` forces `*.sql`, `*.sum` and `*.hcl` to LF, and the checksum is computed from LF content. On Windows, do not save these files with CRLF.
- **`casbin_rule` stays out of `schemaModules()`.** Casbin's own adapter creates that table at startup. Adding it would generate a `CREATE TABLE` that fails on every existing database.
- **Non-transactional DDL** (for example `CREATE INDEX CONCURRENTLY`) needs `-- atlas:txmode none` at the top of the file. The generator honours it when it replays history.

## How the schema is tested

Repository and integration tests build their schema with GORM `AutoMigrate` on in-memory SQLite. They never run the migration SQL. The migrations themselves are checked by:

| Check | Where | Catches |
| --- | --- | --- |
| Plan verification | `make migrate-create` itself | a plan that does not turn the migrated schema into the model schema, in either direction |
| `TestAtlasPlansRelationalSchemaFromProjectHistory` | `cmd/migrate-create/atlas_test.go` | models and committed migrations that have drifted apart |
| `TestSchemaModulesAreCumulativeWithoutAssociationDiscovery` | `database/main_test.go` | a module registered twice, a table pulled in through an association, a foreign key that points outside its scope |

The tests in `cmd/migrate-create` need a local PostgreSQL. Without one they skip, so run them before you push a schema change. CI (`.github/workflows/test.yml`) runs them against `postgres:15` with `MIGRATION_TEST_DATABASE=required`, which turns a skip into a failure.

What to update by hand when the schema changes:

| Change | Update |
| --- | --- |
| New table | Nothing in the schema tests: they read `schemaModules()` |
| Renamed or removed foreign key on `users`, `refresh_tokens` or `logs` | The constraint strings at the end of `TestSchemaModulesAreCumulativeWithoutAssociationDiscovery` |
| New model that integration tests use | The `AutoMigrate` list in `internal/integration/harness/harness.go` |

## Cheat sheet

```bash
make migrate-create name=<snake_name>        # generate verified up/down + atlas.sum
make migrate-create name=verify_schema_sync  # must say "Schema is synced"
make migrate-up | migrate-status             # Atlas CLI + .env DATABASE_*
make migrate-down                            # Atlas CLI, `gorm` env in atlas.hcl
make migrate-hash                            # only after editing a NEW, unapplied file
make gorm-gen                                # refresh internal/generated
go -C cmd/migrate-create test ./... -count=1        # drift check (the tool is its own Go module)
go test ./database/ -count=1                        # schema loader tests
```
