package generator

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeTestSchemaLoader creates a minimal database/main.go in dir, mirroring
// the schemaModules() shape RegisterModel relies on.
func writeTestSchemaLoader(t *testing.T, dir string) string {
	t.Helper()

	loaderPath := filepath.Join(dir, "main.go")
	initial := `// Package main prints the Atlas/GORM schema for migrations.
package main

import "github.com/PhantomX7/athleton/internal/models"

type schemaModule struct {
	name  string
	model any
}

func schemaModules() []schemaModule {
	return []schemaModule{
		{"admin_role", &models.AdminRole{}},
		{"user", &models.User{}},
	}
}

func main() {}
`
	require.NoError(t, os.WriteFile(loaderPath, []byte(initial), 0644))
	return loaderPath
}

func readLoader(t *testing.T, loaderPath string) string {
	t.Helper()

	raw, err := os.ReadFile(loaderPath)
	require.NoError(t, err)
	content := string(raw)

	// The rewritten loader must still be valid Go.
	_, err = parser.ParseFile(token.NewFileSet(), loaderPath, raw, parser.AllErrors)
	require.NoError(t, err)
	return content
}

func TestRegisterModelAppendsModuleAfterExistingOnes(t *testing.T) {
	t.Parallel()

	loaderPath := writeTestSchemaLoader(t, t.TempDir())

	// PascalCase input exercises the case conversion end to end.
	require.NoError(t, NewSchemaGenerator(loaderPath).RegisterModel("InventoryItem"))

	content := readLoader(t, loaderPath)
	entry := `{"inventory_item", &models.InventoryItem{}},`
	require.Equal(t, 1, strings.Count(content, entry))
	// Appended last, so the existing per-module scopes stay as they were.
	require.Greater(t, strings.Index(content, entry), strings.Index(content, `{"user", &models.User{}},`))
	// The surrounding code is untouched.
	require.Contains(t, content, "func main() {}")
}

func TestRegisterModelIsIdempotent(t *testing.T) {
	t.Parallel()

	loaderPath := writeTestSchemaLoader(t, t.TempDir())
	gen := NewSchemaGenerator(loaderPath)

	require.NoError(t, gen.RegisterModel("blog_post"))
	first := readLoader(t, loaderPath)
	require.NoError(t, gen.RegisterModel("blog_post"))
	require.NoError(t, gen.RegisterModel("BlogPost"))

	require.Equal(t, first, readLoader(t, loaderPath))
	require.Equal(t, 1, strings.Count(first, "&models.BlogPost{}"))
}

func TestRegisterModelDoesNotConfuseModelNamePrefixes(t *testing.T) {
	t.Parallel()

	loaderPath := writeTestSchemaLoader(t, t.TempDir())
	gen := NewSchemaGenerator(loaderPath)

	// "UserProfile" must not be mistaken for the registered "User", nor the
	// other way round once both exist.
	require.NoError(t, gen.RegisterModel("user_profile"))
	require.NoError(t, gen.RegisterModel("user"))

	content := readLoader(t, loaderPath)
	require.Equal(t, 1, strings.Count(content, `{"user_profile", &models.UserProfile{}},`))
	require.Equal(t, 1, strings.Count(content, `{"user", &models.User{}},`))
}

func TestRegisterModelHandlesCRLFCheckout(t *testing.T) {
	t.Parallel()

	loaderPath := writeTestSchemaLoader(t, t.TempDir())
	raw, err := os.ReadFile(loaderPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(loaderPath, []byte(strings.ReplaceAll(string(raw), "\n", "\r\n")), 0644))

	require.NoError(t, NewSchemaGenerator(loaderPath).RegisterModel("widget"))

	require.Contains(t, readLoader(t, loaderPath), `{"widget", &models.Widget{}},`)
}

func TestRegisterModelFailsOnMissingList(t *testing.T) {
	t.Parallel()

	loaderPath := filepath.Join(t.TempDir(), "main.go")
	original := "package main\n\nfunc main() {}\n"
	require.NoError(t, os.WriteFile(loaderPath, []byte(original), 0644))

	err := NewSchemaGenerator(loaderPath).RegisterModel("widget")

	require.ErrorContains(t, err, "schemaModules() list not found")
	// A failed registration must leave the file exactly as it was.
	raw, readErr := os.ReadFile(loaderPath)
	require.NoError(t, readErr)
	require.Equal(t, original, string(raw))
}

func TestRegisterModelFailsOnMissingLoaderFile(t *testing.T) {
	t.Parallel()

	err := NewSchemaGenerator(filepath.Join(t.TempDir(), "missing.go")).RegisterModel("widget")

	require.ErrorContains(t, err, "read schema loader")
}
