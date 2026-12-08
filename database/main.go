// Package main prints the Atlas/GORM schema for migrations.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/PhantomX7/athleton/internal/models"

	"ariga.io/atlas-provider-gorm/gormschema"
	"gorm.io/gorm"
)

// staticSchemaPath holds hand-written SQL for objects GORM cannot describe
// (enum types, functions, triggers). It is emitted ahead of the tables.
const staticSchemaPath = "database/schema/schema.sql"

// staticSchemaModule is the first module that needs the static SQL: users.role
// uses the user_role enum declared there.
const staticSchemaModule = "user"

type schemaModule struct {
	name  string
	model any
}

// migrationScope defers forward foreign keys until both tables are selected.
// It changes only this schema loader's cache, not the runtime model definitions.
type migrationScope struct{ models []any }

func (migrationScope) Name() string { return "migration_scope" }

func (scope migrationScope) Initialize(db *gorm.DB) error {
	statements := make([]*gorm.Statement, 0, len(scope.models))
	tables := make(map[string]bool, len(scope.models))
	for _, model := range scope.models {
		statement := &gorm.Statement{DB: db}
		if err := statement.Parse(model); err != nil {
			return err
		}
		statements = append(statements, statement)
		tables[statement.Schema.Table] = true
	}
	for _, statement := range statements {
		for _, relation := range statement.Schema.Relationships.Relations {
			constraint := relation.ParseConstraint()
			if constraint != nil && constraint.Schema == statement.Schema && !tables[constraint.ReferenceSchema.Table] {
				relation.Field.IgnoreMigration = true
			}
		}
	}
	return nil
}

// schemaModules lists every persisted model explicitly. The list is the single
// place a new table is registered for migrations; nothing is discovered
// through associations. `make module` appends new modules here.
//
// The order only shapes the cumulative module scopes (see -through), which let
// a diff add one module without treating the later ones as dropped tables.
// The full schema is the same in any order: a foreign key to a module outside
// the scope is deferred until that module is included. Listing a module after
// the ones it references keeps its foreign keys in its own scope.
func schemaModules() []schemaModule {
	return []schemaModule{
		{"admin_role", &models.AdminRole{}},
		{"user", &models.User{}},
		{"refresh_token", &models.RefreshToken{}},
		{"config", &models.Config{}},
		{"log", &models.Log{}},
	}
}

func selectedModules(through string) ([]schemaModule, error) {
	modules := schemaModules()
	if through == "" {
		return modules, nil
	}
	for i, module := range modules {
		if module.name == through {
			return modules[:i+1], nil
		}
	}
	return nil, fmt.Errorf("unknown migration module %q", through)
}

func schemaSQL(through string) (string, error) {
	modules, err := selectedModules(through)
	if err != nil {
		return "", err
	}
	selected := make([]any, 0, len(modules))
	var static string
	for _, module := range modules {
		selected = append(selected, module.model)
		if module.name == staticSchemaModule {
			content, err := os.ReadFile(staticSchemaPath)
			if err != nil {
				return "", fmt.Errorf("read static schema: %w", err)
			}
			static = string(content) + "\n"
		}
	}
	// Keep the selected table set explicit and defer forward references until
	// their target is included. The provider emits eligible foreign keys after
	// all selected tables, so the full schema can contain relationship cycles.
	loader := gormschema.New("postgres", gormschema.WithConfig(&gorm.Config{
		IgnoreRelationshipsWhenMigrating: true,
		Plugins: map[string]gorm.Plugin{
			"migration_scope": migrationScope{models: selected},
		},
	}))
	stmts, err := loader.Load(selected...)
	if err != nil {
		return "", fmt.Errorf("load GORM schema: %w", err)
	}
	return static + stmts, nil
}

func main() {
	through := flag.String("through", "", "include modules through this dependency-ordered module (default: all)")
	flag.Parse()
	stmts, err := schemaSQL(*through)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := io.WriteString(os.Stdout, stmts); err != nil {
		log.Fatalf("write schema to stdout: %v", err)
	}
}
