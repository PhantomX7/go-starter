package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrationSQLChecksAndTriggerFunctions(t *testing.T) {
	ctx := t.Context()
	dbs := scratchDatabasesForTest(t)

	// Historical Atlas files contain pg_get_constraintdef output; GORM emits IN.
	_, err := dbs.current.ExecContext(ctx, `CREATE TABLE linen (id integer, kind varchar(15),
		CONSTRAINT allowed_kind CHECK (kind::text = ANY ((ARRAY['SHEET'::varchar, 'TOWEL'::varchar])::text[])))`)
	require.NoError(t, err)
	_, err = dbs.desired.ExecContext(ctx, `CREATE TABLE linen (kind varchar(15), id integer,
		CONSTRAINT allowed_kind CHECK (kind IN ('SHEET', 'TOWEL')))`)
	require.NoError(t, err)
	up, down, err := migrationSQL(ctx, dbs.current, dbs.desired)
	require.NoError(t, err)
	require.Empty(t, up)
	require.Empty(t, down)

	_, err = dbs.desired.ExecContext(ctx, `
		ALTER TABLE linen DROP CONSTRAINT allowed_kind,
			ADD CONSTRAINT allowed_kind CHECK (kind IN ('SHEET', 'TOWEL', 'BLANKET'));
		CREATE FUNCTION canonical_kind() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			NEW.kind := upper(NEW.kind);
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER uppercase_kind BEFORE INSERT ON linen FOR EACH ROW EXECUTE FUNCTION canonical_kind();`)
	require.NoError(t, err)
	up, down, err = migrationSQL(ctx, dbs.current, dbs.desired)
	require.NoError(t, err)
	require.NotEmpty(t, up)
	require.NotEmpty(t, down)
	_, err = dbs.current.ExecContext(ctx, up)
	require.NoError(t, err)
	var kind string
	err = dbs.current.QueryRowContext(ctx, "INSERT INTO linen(kind) VALUES ('blanket') RETURNING kind").Scan(&kind)
	require.NoError(t, err)
	require.Equal(t, "BLANKET", kind)
	_, err = dbs.current.ExecContext(ctx, "DELETE FROM linen")
	require.NoError(t, err)
	_, err = dbs.current.ExecContext(ctx, down)
	require.NoError(t, err)
	_, err = dbs.current.ExecContext(ctx, "INSERT INTO linen(kind) VALUES ('BLANKET')")
	require.ErrorContains(t, err, "allowed_kind")
	var removed bool
	err = dbs.current.QueryRowContext(ctx, "SELECT to_regprocedure('canonical_kind()') IS NULL").Scan(&removed)
	require.NoError(t, err)
	require.True(t, removed)
}
