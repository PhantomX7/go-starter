package main

import (
	"path/filepath"
	"strings"
	"testing"

	"ariga.io/atlas/sql/sqltool"
	"github.com/stretchr/testify/require"
)

// TestAtlasPlansRelationalSchemaFromProjectHistory is the drift check for the
// repository itself: replaying the committed migrations must produce exactly
// the schema the GORM models describe. It fails when a model changed without a
// migration (run `make migrate-create name=...`).
func TestAtlasPlansRelationalSchemaFromProjectHistory(t *testing.T) {
	ctx := t.Context()
	dbs := scratchDatabasesForTest(t)
	root := filepath.Join("..", "..")
	dir, err := sqltool.NewGolangMigrateDir(filepath.Join(root, "database", "migrations"))
	require.NoError(t, err)
	files, err := dir.Files()
	require.NoError(t, err)
	require.NoError(t, replayMigrations(ctx, dbs.current, files))
	ddl, err := targetSchema(ctx, root, "")
	require.NoError(t, err)
	require.NoError(t, loadDesiredSchema(ctx, dbs.desired, ddl))
	require.NoError(t, normalizeChecks(ctx, dbs.current))
	require.NoError(t, normalizeChecks(ctx, dbs.desired))

	baseline, err := planAtlas(ctx, dbs.current, dbs.desired)
	require.NoError(t, err)
	require.Empty(t, baseline, "models and committed migrations differ; run make migrate-create")

	_, err = dbs.desired.ExecContext(ctx, `
		CREATE TYPE config_scope AS ENUM ('SYSTEM', 'TENANT');
		ALTER TABLE configs ADD COLUMN scope config_scope;
		CREATE INDEX configs_scope_idx ON configs (scope);`)
	require.NoError(t, err)
	up, err := planAtlas(ctx, dbs.current, dbs.desired)
	require.NoError(t, err)
	down, err := planAtlas(ctx, dbs.desired, dbs.current)
	require.NoError(t, err)
	require.NotEmpty(t, up)
	require.NotEmpty(t, down)
	_, err = dbs.current.ExecContext(ctx, strings.Join(up, "\n"))
	require.NoError(t, err)
	remaining, err := planAtlas(ctx, dbs.current, dbs.desired)
	require.NoError(t, err)
	require.Empty(t, remaining)
	_, err = dbs.current.ExecContext(ctx, strings.Join(down, "\n"))
	require.NoError(t, err)
	forwardAgain, err := planAtlas(ctx, dbs.current, dbs.desired)
	require.NoError(t, err)
	require.Equal(t, up, forwardAgain)
}
