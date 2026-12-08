package generator

import (
	"fmt"
	"go/format"
	"os"
	"regexp"
	"strings"
)

// SchemaGenerator registers a module's model with the migration schema loader
// (database/main.go) so `make migrate-create` sees the new table. Models are
// listed there explicitly; one that is missing is invisible to migrations.
type SchemaGenerator struct {
	loaderPath string
}

// NewSchemaGenerator creates a SchemaGenerator that updates the schema loader
// at loaderPath. Registration is idempotent: a module or model that is already
// listed is left untouched.
func NewSchemaGenerator(loaderPath string) *SchemaGenerator {
	return &SchemaGenerator{loaderPath: loaderPath}
}

// schemaModulesOpening is the start of the list RegisterModel appends to.
const schemaModulesOpening = "func schemaModules() []schemaModule {\n\treturn []schemaModule{\n"

// RegisterModel appends the module to the end of schemaModules(). Any position
// yields the same full schema, so the end is always valid; it also keeps every
// existing per-module scope unchanged.
func (g *SchemaGenerator) RegisterModel(moduleName string) error {
	converter := NewCaseConverter()
	data := converter.ConvertModuleData(moduleName)

	content, err := os.ReadFile(g.loaderPath)
	if err != nil {
		return fmt.Errorf("read schema loader: %w", err)
	}

	// Normalize line endings so the \n-based markers match a CRLF checkout.
	updated := strings.ReplaceAll(string(content), "\r\n", "\n")

	// The trailing {} guards against prefix collisions (Widget vs WidgetItem).
	modelRegistered := regexp.MustCompile(`&models\.` + data.PascalCase + `\{\}`).MatchString(updated)
	nameRegistered := strings.Contains(updated, fmt.Sprintf("{%q,", data.SnakeCase))
	if modelRegistered || nameRegistered {
		return nil
	}

	start := strings.Index(updated, schemaModulesOpening)
	if start == -1 {
		return fmt.Errorf("schema loader: schemaModules() list not found")
	}
	listStart := start + len(schemaModulesOpening)
	// The list closes with a tab-indented brace followed by the function's own.
	end := strings.Index(updated[listStart:], "\t}\n}")
	if end == -1 {
		return fmt.Errorf("schema loader: end of schemaModules() list not found")
	}
	insertAt := listStart + end
	entry := fmt.Sprintf("\t\t{%q, &models.%s{}},\n", data.SnakeCase, data.PascalCase)
	updated = updated[:insertAt] + entry + updated[insertAt:]

	formatted, err := format.Source([]byte(updated))
	if err != nil {
		return fmt.Errorf("format schema loader: %w", err)
	}

	// #nosec G306,G703 -- loaderPath points at a source file inside the workspace.
	if err := os.WriteFile(g.loaderPath, formatted, 0600); err != nil {
		return fmt.Errorf("write schema loader: %w", err)
	}

	return nil
}
