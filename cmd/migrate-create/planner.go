package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/stripe/pg-schema-diff/pkg/diff"
	"github.com/stripe/pg-schema-diff/pkg/sqldb"
)

// normalizeChecks reparses PostgreSQL's own DDL on a scratch database. For
// example, an IN list over varchar is deparsed differently on its first pass
// through PostgreSQL than after restoring that SQL in a historical migration.
// Comparing the round-tripped definitions keeps explicit changes to the list visible.
func normalizeChecks(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
DO $normalize$
DECLARE
  c record;
BEGIN
  FOR c IN
    SELECT conrelid::regclass AS relation, conname, pg_get_constraintdef(oid) AS definition
    FROM pg_constraint
    WHERE contype = 'c' AND conislocal AND conrelid <> 0
      AND connamespace = 'public'::regnamespace
  LOOP
    EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I, ADD CONSTRAINT %I %s',
                   c.relation, c.conname, c.conname, c.definition);
  END LOOP;
END
$normalize$;`)
	return err
}

// Start with open-source Atlas. A trigger or function can depend on an object
// Atlas needs to alter. If that prevents applying Atlas's DDL first, let the
// PostgreSQL planner order the whole change and verify the result with both.
func verifiedPlan(ctx context.Context, from, target *sql.DB) ([]string, error) {
	core, atlasErr := planAtlas(ctx, from, target)
	if atlasErr == nil {
		var plan []string
		plan, atlasErr = completePlan(ctx, from, target, core)
		if atlasErr == nil || len(core) == 0 {
			return plan, atlasErr
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	reordered, retryErr := completePlan(ctx, from, target, nil)
	if retryErr != nil {
		return nil, errors.Join(atlasErr, fmt.Errorf("reorder dependent objects: %w", retryErr))
	}
	return reordered, nil
}

func completePlan(ctx context.Context, from, target *sql.DB, core []string) ([]string, error) {
	tx, err := from.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := executeStatements(ctx, tx, core); err != nil {
		return nil, fmt.Errorf("apply Atlas plan: %w", err)
	}
	extra, err := planPostgres(ctx, tx, target)
	if err != nil {
		return nil, err
	}
	if len(extra) > 0 {
		if err := executeStatements(ctx, tx, extra); err != nil {
			return nil, fmt.Errorf("apply PostgreSQL plan: %w", err)
		}
		if err := expectNoChanges(planPostgres(ctx, tx, target)); err != nil {
			return nil, err
		}
	}
	if err := expectNoChanges(planAtlas(ctx, tx, target)); err != nil {
		return nil, err
	}
	modes, err := planTriggerModes(ctx, tx, target)
	if err != nil {
		return nil, err
	}
	if err := executeStatements(ctx, tx, modes); err != nil {
		return nil, fmt.Errorf("apply trigger firing modes: %w", err)
	}
	return append(append(core, extra...), modes...), nil
}

func executeStatements(ctx context.Context, tx *sql.Tx, statements []string) error {
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func expectNoChanges(remaining []string, err error) error {
	if err != nil {
		return err
	}
	if len(remaining) > 0 {
		return fmt.Errorf("schema still differs after applying plan: %s", remaining[0])
	}
	return nil
}

// Plan the PostgreSQL objects still missing after the Atlas DDL, including
// complete function bodies and triggers.
func planPostgres(ctx context.Context, from, to sqldb.Queryable) ([]string, error) {
	plan, err := diff.Generate(ctx, diff.DBSchemaSource(from), diff.DBSchemaSource(to),
		diff.WithIncludeSchemas("public"), diff.WithNoConcurrentIndexOps(), diff.WithDoNotValidatePlan(),
	)
	if err != nil {
		return nil, err
	}
	statements := make([]string, len(plan.Statements))
	for i, stmt := range plan.Statements {
		statements[i] = stmt.ToSQL()
	}
	return statements, nil
}

type triggerName struct{ table, name string }

// pg_get_triggerdef omits firing mode. Compare it after creating or replacing
// triggers, since PostgreSQL can assign a default mode when creating one.
func planTriggerModes(ctx context.Context, from, target sqldb.Queryable) ([]string, error) {
	current, err := triggerModes(ctx, from)
	if err != nil {
		return nil, err
	}
	desired, err := triggerModes(ctx, target)
	if err != nil {
		return nil, err
	}
	var changes []string
	for trigger, mode := range desired {
		if current[trigger] != mode {
			changes = append(changes, fmt.Sprintf("ALTER TABLE ONLY %s %s TRIGGER %s;", trigger.table, mode, trigger.name))
		}
	}
	slices.Sort(changes)
	return changes, nil
}

func triggerModes(ctx context.Context, db sqldb.Queryable) (map[triggerName]string, error) {
	rows, err := db.QueryContext(ctx, `
SELECT format('%I.%I', n.nspname, c.relname), quote_ident(t.tgname),
       CASE t.tgenabled WHEN 'D' THEN 'DISABLE' WHEN 'A' THEN 'ENABLE ALWAYS'
                        WHEN 'R' THEN 'ENABLE REPLICA' WHEN 'O' THEN 'ENABLE' END
FROM pg_catalog.pg_trigger t
JOIN pg_catalog.pg_class c ON c.oid = t.tgrelid
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public' AND NOT t.tgisinternal`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	modes := make(map[triggerName]string)
	for rows.Next() {
		var trigger triggerName
		var mode string
		if err := rows.Scan(&trigger.table, &trigger.name, &mode); err != nil {
			return nil, err
		}
		modes[trigger] = mode
	}
	return modes, rows.Err()
}
