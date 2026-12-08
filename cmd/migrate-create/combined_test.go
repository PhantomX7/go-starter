package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrationSQLDropsColumnWithDependentTrigger(t *testing.T) {
	ctx := t.Context()
	dbs := scratchDatabasesForTest(t)
	_, err := dbs.current.ExecContext(ctx, `
		CREATE TABLE linen (id integer PRIMARY KEY, owner_name text, status text);
		CREATE FUNCTION normalize_status() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.status := upper(NEW.status);
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER normalize_status BEFORE UPDATE OF status ON linen
			FOR EACH ROW EXECUTE FUNCTION normalize_status();
		INSERT INTO linen VALUES (1, 'North Ward', 'READY');`)
	require.NoError(t, err)
	_, err = dbs.desired.ExecContext(ctx, "CREATE TABLE linen (id integer PRIMARY KEY, owner_name text)")
	require.NoError(t, err)

	up, down, err := migrationSQL(ctx, dbs.current, dbs.desired)
	require.NoError(t, err)
	_, err = dbs.current.ExecContext(ctx, up)
	require.NoError(t, err)

	var owner string
	var functionRemoved, columnRemoved bool
	err = dbs.current.QueryRowContext(ctx, `
		SELECT owner_name, to_regprocedure('normalize_status()') IS NULL,
		       NOT EXISTS (SELECT 1 FROM information_schema.columns
		                   WHERE table_schema = 'public' AND table_name = 'linen' AND column_name = 'status')
		FROM linen WHERE id = 1`).Scan(&owner, &functionRemoved, &columnRemoved)
	require.NoError(t, err)
	require.Equal(t, "North Ward", owner)
	require.True(t, functionRemoved)
	require.True(t, columnRemoved)

	_, err = dbs.current.ExecContext(ctx, down)
	require.NoError(t, err)
	var status string
	err = dbs.current.QueryRowContext(ctx,
		"UPDATE linen SET status = 'washed' WHERE id = 1 RETURNING owner_name, status").Scan(&owner, &status)
	require.NoError(t, err)
	require.Equal(t, "North Ward", owner)
	require.Equal(t, "WASHED", status)
}

func TestMigrationSQLDetectsFunctionBodyOnlyChange(t *testing.T) {
	ctx := t.Context()
	dbs := scratchDatabasesForTest(t)
	_, err := dbs.current.ExecContext(ctx, "CREATE FUNCTION catalog_version() RETURNS integer LANGUAGE sql AS $$ SELECT 1 $$")
	require.NoError(t, err)
	_, err = dbs.desired.ExecContext(ctx, "CREATE FUNCTION catalog_version() RETURNS integer LANGUAGE sql AS $$ SELECT 2 $$")
	require.NoError(t, err)

	up, down, err := migrationSQL(ctx, dbs.current, dbs.desired)
	require.NoError(t, err)
	for _, step := range []struct {
		sql     string
		version int
	}{{up, 2}, {down, 1}} {
		_, err := dbs.current.ExecContext(ctx, step.sql)
		require.NoError(t, err)
		var version int
		require.NoError(t, dbs.current.QueryRowContext(ctx, "SELECT catalog_version()").Scan(&version))
		require.Equal(t, step.version, version)
	}
}

func TestMigrationSQLPreservesTriggerFiringMode(t *testing.T) {
	ctx := t.Context()
	dbs := scratchDatabasesForTest(t)
	const schema = `CREATE TABLE linen (tag text);
CREATE FUNCTION uppercase_tag() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN NEW.tag := upper(NEW.tag); RETURN NEW; END;
$$;
CREATE TRIGGER normalize BEFORE INSERT ON linen FOR EACH ROW EXECUTE FUNCTION uppercase_tag();`
	_, err := dbs.current.ExecContext(ctx, schema)
	require.NoError(t, err)
	_, err = dbs.desired.ExecContext(ctx, schema+"ALTER TABLE linen DISABLE TRIGGER normalize;")
	require.NoError(t, err)

	up, down, err := migrationSQL(ctx, dbs.current, dbs.desired)
	require.NoError(t, err)
	for _, step := range []struct{ sql, tag string }{{up, "new"}, {down, "NEW"}} {
		require.NotEmpty(t, step.sql)
		_, err := dbs.current.ExecContext(ctx, step.sql)
		require.NoError(t, err)
		var tag string
		require.NoError(t, dbs.current.QueryRowContext(ctx, "INSERT INTO linen VALUES ('new') RETURNING tag").Scan(&tag))
		require.Equal(t, step.tag, tag)
	}
}
