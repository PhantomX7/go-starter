// Command migrate-create generates paired PostgreSQL migrations for the Makefile.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := run(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// targetSchema runs the schema loader in ./database (relative to root) and
// returns the DDL for the models registered there, through the given module.
func targetSchema(ctx context.Context, root, module string) ([]byte, error) {
	loader := exec.CommandContext(ctx, "go", "run", "-mod=readonly", "./database", "-through", module) //nolint:gosec // The fixed schema loader validates its single module argument.
	loader.Dir = root
	// The GORM schema provider links every GORM dialect, including a cgo
	// SQLite driver the loader never opens. Building without cgo uses that
	// driver's stub, so generating a migration needs no C toolchain.
	loader.Env = append(os.Environ(), "CGO_ENABLED=0")
	loader.Stderr = os.Stderr
	ddl, err := loader.Output()
	if err != nil {
		return nil, fmt.Errorf("load target schema: %w", err)
	}
	return ddl, nil
}

func run(ctx context.Context) (err error) {
	desiredSQL, err := targetSchema(ctx, ".", os.Getenv("MIGRATION_MODULE"))
	if err != nil {
		return err
	}
	history, err := openMigrationHistory("database/migrations")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, history.Close()) }()
	dbs, err := openMigrationDatabases(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dbs.close(ctx)) }()
	if err := replayMigrations(ctx, dbs.current, history.Files); err != nil {
		return err
	}
	if err := loadDesiredSchema(ctx, dbs.desired, desiredSQL); err != nil {
		return err
	}
	up, down, err := migrationSQL(ctx, dbs.current, dbs.desired)
	if err != nil {
		return err
	}
	name := os.Getenv("MIGRATION_NAME")
	if name == "" {
		name = "new_migration"
	}
	stem, err := history.Write(name, up, down)
	if err != nil {
		return err
	}
	if stem == "" {
		fmt.Println("Schema is synced. No migration needed.")
		return nil
	}
	fmt.Printf("Created %s.up.sql and %s.down.sql\n", stem, stem)
	return nil
}

func migrationSQL(ctx context.Context, current, desired *sql.DB) (up, down string, err error) {
	for _, db := range []*sql.DB{current, desired} {
		if err := normalizeChecks(ctx, db); err != nil {
			return "", "", err
		}
	}
	forward, err := verifiedPlan(ctx, current, desired)
	if err != nil {
		return "", "", fmt.Errorf("plan up migration: %w", err)
	}
	if len(forward) == 0 {
		return "", "", nil
	}
	reverse, err := verifiedPlan(ctx, desired, current)
	if err != nil {
		return "", "", fmt.Errorf("plan down migration: %w", err)
	}
	return strings.Join(forward, "\n\n") + "\n", strings.Join(reverse, "\n\n") + "\n", nil
}
