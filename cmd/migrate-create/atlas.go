package main

import (
	"context"
	"fmt"
	"strings"

	"ariga.io/atlas/sql/postgres"
	"ariga.io/atlas/sql/schema"
)

// planAtlas uses the open-source PostgreSQL driver for tables, their constraints
// and indexes, and enum types in the application's schema.
func planAtlas(ctx context.Context, from, to schema.ExecQuerier) ([]string, error) {
	source, err := postgres.Open(from)
	if err != nil {
		return nil, fmt.Errorf("open source Atlas driver: %w", err)
	}
	target, err := postgres.Open(to)
	if err != nil {
		return nil, fmt.Errorf("open target Atlas driver: %w", err)
	}
	opts := &schema.InspectOptions{Mode: schema.InspectTables | schema.InspectTypes}
	current, err := source.InspectSchema(ctx, "public", opts)
	if err != nil {
		return nil, fmt.Errorf("inspect source schema with Atlas: %w", err)
	}
	desired, err := target.InspectSchema(ctx, "public", opts)
	if err != nil {
		return nil, fmt.Errorf("inspect target schema with Atlas: %w", err)
	}
	changes, err := source.SchemaDiff(current, desired)
	if err != nil {
		return nil, fmt.Errorf("diff schemas with Atlas: %w", err)
	}
	plan, err := source.PlanChanges(ctx, "schema", changes)
	if err != nil {
		return nil, fmt.Errorf("plan SQL with Atlas: %w", err)
	}
	statements := make([]string, len(plan.Changes))
	for i, change := range plan.Changes {
		statements[i] = strings.TrimSuffix(change.Cmd, ";") + ";"
	}
	return statements, nil
}
