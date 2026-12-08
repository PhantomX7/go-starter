package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// scratchDatabasePrefix names the disposable databases this tool creates and
// drops. It never matches the application database from DATABASE_DATABASE.
const scratchDatabasePrefix = "athleton_migrate_"

type migrationDatabases struct {
	current, desired *sql.DB
	admin            *sql.DB
	created          []string
	container        string
}

func openMigrationDatabases(ctx context.Context) (*migrationDatabases, error) {
	local, localErr := openLocalDatabases(ctx)
	if localErr == nil {
		return local, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	isolated, dockerErr := openDockerDatabases(ctx)
	if dockerErr != nil {
		return nil, errors.Join(fmt.Errorf("local PostgreSQL: %w", localErr), fmt.Errorf("start PostgreSQL with Docker: %w", dockerErr))
	}
	return isolated, nil
}

func openLocalDatabases(ctx context.Context) (*migrationDatabases, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	env := func(key, fallback string) string {
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
		return fallback
	}
	host := env("DATABASE_HOST", "localhost")
	if !strings.EqualFold(host, "localhost") && !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("the configured host is outside loopback")
	}
	cfg, err := adminConfig(host, env("DATABASE_PORT", "5432"),
		env("DATABASE_USERNAME", "postgres"), env("DATABASE_PASSWORD", "postgres"),
		env("DATABASE_SSLMODE", "disable"))
	if err != nil {
		return nil, err
	}
	return createMigrationDatabases(ctx, cfg)
}

func adminConfig(host, port, user, password, sslMode string) (*pgx.ConnConfig, error) {
	// DATABASE_DATABASE is intentionally never consulted. Only the postgres
	// maintenance database issues CREATE/DROP, and it receives no migration SQL.
	u := url.URL{
		Scheme:   "postgres",
		Host:     net.JoinHostPort(host, port),
		Path:     "/postgres",
		User:     url.UserPassword(user, password),
		RawQuery: url.Values{"sslmode": {sslMode}}.Encode(),
	}
	cfg, err := pgx.ParseConfig(u.String())
	if err != nil {
		// A DSN parsing error can contain the input string, including credentials.
		return nil, errors.New("invalid PostgreSQL connection settings")
	}
	cfg.ConnectTimeout = 3 * time.Second
	return cfg, nil
}

func createMigrationDatabases(ctx context.Context, cfg *pgx.ConnConfig) (_ *migrationDatabases, err error) {
	dbs := &migrationDatabases{admin: stdlib.OpenDB(*cfg)}
	defer func() {
		if err != nil {
			err = errors.Join(err, dbs.close(ctx))
		}
	}()
	dbs.current, err = dbs.create(ctx, cfg)
	if err != nil {
		return nil, err
	}
	dbs.desired, err = dbs.create(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return dbs, nil
}

func (dbs *migrationDatabases) create(ctx context.Context, cfg *pgx.ConnConfig) (*sql.DB, error) {
	name := scratchDatabasePrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := dbs.admin.ExecContext(ctx, "CREATE DATABASE "+name+" TEMPLATE template0"); err != nil {
		return nil, fmt.Errorf("create disposable database: %w", err)
	}
	dbs.created = append(dbs.created, name)
	conn := cfg.Copy()
	conn.Database = name
	db := stdlib.OpenDB(*conn)
	// The schema planner parallelizes catalog queries. Bound each invocation's
	// connections so independent runs can share the local PostgreSQL server.
	db.SetMaxOpenConns(6)
	return db, nil
}

func (dbs *migrationDatabases) close(ctx context.Context) error {
	var err error
	for _, db := range []*sql.DB{dbs.current, dbs.desired} {
		if db != nil {
			err = errors.Join(err, db.Close())
		}
	}
	for _, name := range dbs.created {
		err = errors.Join(err, dbs.dropDatabase(ctx, name))
	}
	err = errors.Join(err, dbs.admin.Close())
	if dbs.container != "" {
		err = errors.Join(err, removePostgresContainer(ctx, dbs.container))
	}
	return err
}

func (dbs *migrationDatabases) dropDatabase(ctx context.Context, name string) error {
	// Each database gets its own cleanup window, even after an interrupt.
	// IF EXISTS makes a retry safe if the server completed a timed-out DROP.
	stmt := "DROP DATABASE IF EXISTS " + pgx.Identifier{name}.Sanitize() + " WITH (FORCE)" //nolint:gosec // PostgreSQL identifiers require quoting, not bind parameters.
	var err error
	for range 2 {
		dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		_, err = dbs.admin.ExecContext(dropCtx, stmt)
		cancel()
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("drop disposable database %s: %w", name, err)
}

func openDockerDatabases(ctx context.Context) (_ *migrationDatabases, err error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	// Pass the ephemeral password through the environment. The port stays
	// private to this host and Docker chooses a free port for each invocation.
	password := uuid.NewString()
	run := exec.CommandContext(ctx, "docker", "run", "--rm", "-d", "-e", "POSTGRES_PASSWORD", "-p", "127.0.0.1::5432", "postgres:15")
	run.Env = append(os.Environ(), "POSTGRES_PASSWORD="+password)
	out, err := run.Output()
	if err != nil {
		return nil, fmt.Errorf("start postgres:15: %w", dockerError(err))
	}
	container := strings.TrimSpace(string(out))
	defer func() {
		if err != nil {
			err = errors.Join(err, removePostgresContainer(ctx, container))
		}
	}()
	out, err = exec.CommandContext(ctx, "docker", "port", container, "5432/tcp").Output() //nolint:gosec // container ID returned by docker run
	if err != nil {
		return nil, fmt.Errorf("find database port: %w", dockerError(err))
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(string(out)))
	if err != nil {
		return nil, fmt.Errorf("read published database address: %w", err)
	}
	cfg, err := adminConfig(host, port, "postgres", password, "disable")
	if err != nil {
		return nil, err
	}
	if err := waitForPostgres(ctx, cfg); err != nil {
		return nil, err
	}
	dbs, err := createMigrationDatabases(ctx, cfg)
	if err != nil {
		return nil, err
	}
	dbs.container = container
	return dbs, nil
}

func waitForPostgres(ctx context.Context, cfg *pgx.ConnConfig) (err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	admin := stdlib.OpenDB(*cfg)
	defer func() { err = errors.Join(err, admin.Close()) }()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := admin.PingContext(ctx); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the PostgreSQL container: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func removePostgresContainer(ctx context.Context, container string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	if _, err := exec.CommandContext(ctx, "docker", "rm", "-f", container).Output(); err != nil { //nolint:gosec // container ID returned by docker run
		return fmt.Errorf("remove disposable container: %w", dockerError(err))
	}
	return nil
}

func dockerError(err error) error {
	var failure *exec.ExitError
	if errors.As(err, &failure) && len(failure.Stderr) != 0 {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(failure.Stderr)))
	}
	return err
}

func replayMigrations(ctx context.Context, db *sql.DB, files []migrate.File) error {
	driver, err := postgres.Open(db)
	if err != nil {
		return fmt.Errorf("open migration replay driver: %w", err)
	}
	for _, file := range files {
		stmts, err := migrate.FileStmts(driver, file)
		if err != nil {
			return fmt.Errorf("parse %s: %w", file.Name(), err)
		}
		if err := applyMigration(ctx, db, file, stmts); err != nil {
			return fmt.Errorf("replay %s: %w", file.Name(), err)
		}
	}
	return nil
}

func applyMigration(ctx context.Context, db *sql.DB, file migrate.File, stmts []string) (resultErr error) {
	local := migrate.NewLocalFile(file.Name(), file.Bytes())
	if mode := local.Directive("txmode"); len(mode) == 1 && mode[0] == "none" {
		// Match Atlas apply for deliberately nontransactional migrations, such
		// as CREATE INDEX CONCURRENTLY. Preserve one session across statements.
		conn, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, conn.Close()) }()
		for _, stmt := range stmts {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := executeStatements(ctx, tx, stmts); err != nil {
		return err
	}
	return tx.Commit()
}

func loadDesiredSchema(ctx context.Context, db *sql.DB, targetSQL []byte) error {
	_, err := db.ExecContext(ctx, string(targetSQL)) //nolint:gosec // execute the repository's generated DDL on its disposable target database
	if err != nil {
		return fmt.Errorf("load desired schema: %w", err)
	}
	return nil
}
