package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"ariga.io/atlas/sql/migrate"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestDropDisposableDatabaseWithActiveConnectionAfterCancellation(t *testing.T) {
	dbs := scratchDatabasesForTest(t)
	ctx := t.Context()
	active, err := dbs.current.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = active.Close() })
	require.NoError(t, active.PingContext(ctx))

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	name := dbs.created[0]
	require.NoError(t, dbs.dropDatabase(cancelled, name))
	require.NoError(t, dbs.dropDatabase(cancelled, name))
	var exists bool
	require.NoError(t, dbs.admin.QueryRowContext(ctx, "SELECT EXISTS (SELECT FROM pg_database WHERE datname = $1)", name).Scan(&exists))
	require.False(t, exists)
	require.NoError(t, dbs.desired.PingContext(ctx))
}

func TestReplayTransactionalAtlasDelimiter(t *testing.T) {
	dbs := scratchDatabasesForTest(t)
	ctx := t.Context()
	base := "-- atlas:delimiter \\nGO\n\nCREATE TABLE labels (label text)\nGO\n"
	broken := migrate.NewLocalFile("1_broken.up.sql", []byte(base+"INSERT INTO missing VALUES (1)\nGO\n"))
	require.ErrorContains(t, replayMigrations(ctx, dbs.current, []migrate.File{broken}), "missing")
	var rolledBack bool
	require.NoError(t, dbs.current.QueryRowContext(ctx, "SELECT to_regclass('labels') IS NULL").Scan(&rolledBack))
	require.True(t, rolledBack)

	valid := migrate.NewLocalFile("1_labels.up.sql", []byte(base+"INSERT INTO labels VALUES ('linen;ready')\nGO\n"))
	require.NoError(t, replayMigrations(ctx, dbs.current, []migrate.File{valid}))
	var label string
	require.NoError(t, dbs.current.QueryRowContext(ctx, "SELECT label FROM labels").Scan(&label))
	require.Equal(t, "linen;ready", label)
}

func scratchDatabasesForTest(t *testing.T) *migrationDatabases {
	t.Helper()
	// Make exports the root .env. Mirror that when running go test directly.
	settings := viper.New()
	settings.SetConfigFile(filepath.Join("..", "..", ".env"))
	settings.SetConfigType("env")
	if err := settings.ReadInConfig(); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, key := range []string{"DATABASE_HOST", "DATABASE_PORT", "DATABASE_USERNAME", "DATABASE_PASSWORD", "DATABASE_SSLMODE"} {
		if _, exists := os.LookupEnv(key); !exists && settings.IsSet(key) {
			t.Setenv(key, settings.GetString(key))
		}
	}
	ctx := t.Context()
	// Only a local PostgreSQL is used here, never the Docker fallback: the rest
	// of the suite runs without any infrastructure, so these tests skip when no
	// server is reachable. CI sets MIGRATION_TEST_DATABASE=required next to its
	// postgres service so a misconfigured job fails instead of skipping.
	dbs, err := openLocalDatabases(ctx)
	if err != nil {
		if os.Getenv("MIGRATION_TEST_DATABASE") == "required" {
			t.Fatalf("local PostgreSQL is required for this test: %v", err)
		}
		t.Skipf("needs a local PostgreSQL whose role can create databases: %v", err)
	}
	// t.Context is already cancelled when cleanups run; dropDatabase detaches
	// from cancellation itself, but closing must not inherit a dead context.
	t.Cleanup(func() { require.NoError(t, dbs.close(context.WithoutCancel(ctx))) })
	return dbs
}

func TestLocalDatabaseSettingsAreIsolated(t *testing.T) {
	t.Setenv("DATABASE_DATABASE", "application_database")
	cfg, err := adminConfig("127.0.0.1", "5432", "operator", "a@b:c%2F", "disable")
	require.NoError(t, err)
	require.Equal(t, "postgres", cfg.Database)
	require.Equal(t, "a@b:c%2F", cfg.Password)
	_, err = adminConfig("localhost", "invalid", "operator", "private-credential", "disable")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private-credential")

	t.Setenv("DATABASE_HOST", "database.example")
	_, err = openLocalDatabases(t.Context())
	require.ErrorContains(t, err, "outside loopback")
}

func TestReplayUsesOnlyDisposableDatabases(t *testing.T) {
	t.Setenv("DATABASE_DATABASE", "application_database_that_does_not_exist")
	dbs := scratchDatabasesForTest(t)
	var currentName, desiredName string
	require.NoError(t, dbs.current.QueryRowContext(t.Context(), "SELECT current_database()").Scan(&currentName))
	require.NoError(t, dbs.desired.QueryRowContext(t.Context(), "SELECT current_database()").Scan(&desiredName))
	require.NotEqual(t, currentName, desiredName)
	require.Contains(t, currentName, scratchDatabasePrefix)
	require.Contains(t, desiredName, scratchDatabasePrefix)

	files := []migrate.File{
		migrate.NewLocalFile("1_init.up.sql", []byte("CREATE TABLE items (id integer);")),
		migrate.NewLocalFile("2_index.up.sql", []byte(`-- atlas:txmode none

CREATE FUNCTION marker() RETURNS text LANGUAGE sql AS $$ SELECT 'ready;offline' $$;
CREATE INDEX CONCURRENTLY items_id ON items(id);`)),
	}
	require.NoError(t, replayMigrations(t.Context(), dbs.current, files))
	require.NoError(t, loadDesiredSchema(t.Context(), dbs.desired, []byte("CREATE TABLE target (id integer)")))
	var marker string
	require.NoError(t, dbs.current.QueryRowContext(t.Context(), "SELECT marker()").Scan(&marker))
	require.Equal(t, "ready;offline", marker)
	var isolated bool
	require.NoError(t, dbs.desired.QueryRowContext(t.Context(), "SELECT to_regclass('items') IS NULL").Scan(&isolated))
	require.True(t, isolated)
}
