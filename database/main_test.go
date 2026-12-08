package main

import (
	"regexp"
	"strings"
	"sync"
	"testing"

	"ariga.io/atlas/sdk/recordriver"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm/schema"
)

func schemaForTest(through string) (string, error) {
	// The provider's recorder is process-global; each CLI invocation starts
	// fresh, and this mirrors that boundary for multiple calls in one test.
	if session, ok := recordriver.Session("gorm"); ok {
		session.Statements = nil
	}
	return schemaSQL(through)
}

// tableName resolves a registered model's table the way GORM does at runtime,
// so the test needs no hand-maintained list parallel to schemaModules().
func tableName(t *testing.T, model any) string {
	t.Helper()
	parsed, err := schema.Parse(model, &sync.Map{}, schema.NamingStrategy{})
	require.NoError(t, err)
	return parsed.Table
}

func TestSchemaModulesAreCumulativeWithoutAssociationDiscovery(t *testing.T) {
	t.Chdir("..")
	modules := schemaModules()
	require.NotEmpty(t, modules)

	tables := make([]string, len(modules))
	names := make(map[string]bool, len(modules))
	for i, module := range modules {
		require.False(t, names[module.name], "module %q is registered twice", module.name)
		names[module.name] = true
		tables[i] = tableName(t, module.model)
	}

	createTable := regexp.MustCompile(`CREATE TABLE "([^"]+)"`)
	foreignKey := regexp.MustCompile(`FOREIGN KEY \([^)]*\) REFERENCES "([^"]+)"`)
	staticIncluded := false
	for i, module := range modules {
		if module.name == staticSchemaModule {
			staticIncluded = true
		}
		t.Run(module.name, func(t *testing.T) {
			sql, err := schemaForTest(module.name)
			require.NoError(t, err)
			matches := createTable.FindAllStringSubmatch(sql, -1)
			actual := make([]string, 0, len(matches))
			for _, match := range matches {
				actual = append(actual, match[1])
			}
			// Exactly the modules selected so far: nothing pulled in through an
			// association, nothing from a later module.
			require.ElementsMatch(t, tables[:i+1], actual)
			// A scope never emits a foreign key to a table outside it: forward
			// references are deferred until their target is selected.
			for _, match := range foreignKey.FindAllStringSubmatch(sql, -1) {
				require.Contains(t, actual, match[1],
					"scope %q references a table outside it: %s", module.name, match[0])
			}
			require.Equal(t, staticIncluded, strings.Contains(sql, "CREATE TYPE user_role"))
		})
	}

	full, err := schemaForTest("")
	require.NoError(t, err)
	require.Len(t, createTable.FindAllStringSubmatch(full, -1), len(tables))
	require.Contains(t, full, "CREATE TYPE user_role")
	require.Contains(t, full, `CONSTRAINT "fk_users_admin_role" FOREIGN KEY ("admin_role_id") REFERENCES "admin_roles"("id")`)
	require.Contains(t, full, `CONSTRAINT "fk_refresh_tokens_user" FOREIGN KEY ("user_id") REFERENCES "users"("id")`)
	require.Contains(t, full, `CONSTRAINT "fk_logs_user" FOREIGN KEY ("user_id") REFERENCES "users"("id")`)
	// Casbin's policy table is created by its own adapter at startup, not by
	// these migrations.
	require.NotContains(t, full, "casbin_rule")
}

func TestSchemaRejectsUnknownModule(t *testing.T) {
	_, err := schemaSQL("unknown")
	require.ErrorContains(t, err, "unknown migration module")
}
