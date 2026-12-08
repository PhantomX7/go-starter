package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/sqltool"
	"github.com/stretchr/testify/require"
)

func TestMigrationHistoryWritesVersionedPairAndCompatibleChecksum(t *testing.T) {
	path := t.TempDir()
	dir, err := sqltool.NewGolangMigrateDir(path)
	require.NoError(t, err)
	const initial = "21000101000000_existing"
	require.NoError(t, dir.WriteFile(initial+".up.sql", []byte("SELECT 1;")))
	require.NoError(t, dir.WriteFile(initial+".down.sql", []byte("SELECT 2;")))
	checksum, err := dir.Checksum()
	require.NoError(t, err)
	require.NoError(t, migrate.WriteSumFile(dir, checksum))

	history, err := openMigrationHistory(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, history.Close()) })
	stem, err := history.Write("new_migration", "", "")
	require.NoError(t, err)
	require.Empty(t, stem)
	require.Len(t, history.Files, 1)
	stem, err = history.Write("../escape", "SELECT 3;", "SELECT 4;")
	require.Error(t, err)
	require.Empty(t, stem)
	stem, err = history.Write("add_widget", "SELECT 3;", "SELECT 4;")
	require.NoError(t, err)
	require.Equal(t, "21000101000001_add_widget", stem)
	require.NoError(t, migrate.Validate(dir))
	down, err := os.ReadFile(filepath.Join(path, stem+".down.sql"))
	require.NoError(t, err)
	require.Equal(t, "SELECT 4;", string(down))
}

func TestMigrationHistoryRecoversAnInterruptedPublication(t *testing.T) {
	path := t.TempDir()
	history, err := openMigrationHistory(path)
	require.NoError(t, err)
	before, err := migrate.NewHashFile(nil)
	require.NoError(t, err)
	pending := pendingMigration{
		Stem: "20261204193500_add_demo", Up: "CREATE TABLE demo (id int);",
		Down: "DROP TABLE demo;", PreviousSum: before.Sum(),
	}
	journal, err := json.Marshal(pending)
	require.NoError(t, err)
	journalPath := filepath.Join(history.work, "pending.json")
	require.NoError(t, os.WriteFile(journalPath, journal, 0644))
	// Simulate a process exiting between the SQL file renames and atlas.sum.
	require.NoError(t, os.WriteFile(filepath.Join(path, pending.Stem+".down.sql"), []byte(pending.Down), 0644))
	require.NoError(t, history.Close())

	// An unrelated checksum edit while the generator is stopped must survive
	// recovery. Restoring the original checksum allows publication to continue.
	sumPath := filepath.Join(path, migrate.HashFileName)
	require.NoError(t, os.WriteFile(sumPath, []byte("damaged checksum"), 0644))
	_, err = openMigrationHistory(path)
	require.ErrorContains(t, err, "atlas.sum")
	recorded, err := os.ReadFile(sumPath)
	require.NoError(t, err)
	require.Equal(t, "damaged checksum", string(recorded))
	require.NoFileExists(t, filepath.Join(path, pending.Stem+".up.sql"))
	require.NoError(t, os.Remove(sumPath))

	reopened, err := openMigrationHistory(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.Len(t, reopened.Files, 1)
	require.Equal(t, pending.Up, string(reopened.Files[0].Bytes()))
	require.NoFileExists(t, journalPath)
	require.NoError(t, migrate.Validate(reopened.dir))
}

func TestMigrationHistoryRejectsModifiedOrUnpairedHistoricalFiles(t *testing.T) {
	path := t.TempDir()
	history, err := openMigrationHistory(path)
	require.NoError(t, err)
	stem, err := history.Write("create_demo", "CREATE TABLE demo (id int);", "DROP TABLE demo;")
	require.NoError(t, err)
	require.NoError(t, history.Close())

	down := filepath.Join(path, stem+".down.sql")
	require.NoError(t, os.Remove(down))
	_, err = openMigrationHistory(path)
	require.ErrorContains(t, err, "unpaired")
	require.NoError(t, os.WriteFile(down, []byte("DROP TABLE demo;"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(path, stem+".up.sql"), []byte("SELECT 1;"), 0644))
	_, err = openMigrationHistory(path)
	require.ErrorContains(t, err, "validate atlas.sum")
}

func TestInvalidMigrationNameLeavesHistoryUsable(t *testing.T) {
	path := t.TempDir()
	history, err := openMigrationHistory(path)
	require.NoError(t, err)
	defer func() { _ = history.Close() }()
	for _, name := range []string{strings.Repeat("a", 300), "invalid\tname"} {
		_, err := history.Write(name, "SELECT 1;", "SELECT 2;")
		require.Error(t, err)
		require.NoFileExists(t, filepath.Join(history.work, "pending.json"))
	}
	require.NoError(t, history.Close())
	reopened, err := openMigrationHistory(path)
	require.NoError(t, err)
	defer func() { _ = reopened.Close() }()
	_, err = reopened.Write("valid_name", "SELECT 1;", "SELECT 2;")
	require.NoError(t, err)
}

func TestMigrationHistoryRechecksDownFilesBeforePublishing(t *testing.T) {
	path := t.TempDir()
	history, err := openMigrationHistory(path)
	require.NoError(t, err)
	defer func() { _ = history.Close() }()
	first, err := history.Write("first", "SELECT 1;", "SELECT 2;")
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(path, first+".down.sql")))
	require.ErrorContains(t, history.verifyUnchanged(), "unpaired")
	_, err = history.Write("second", "SELECT 3;", "SELECT 4;")
	require.ErrorContains(t, err, "unpaired")
	require.NoFileExists(t, filepath.Join(history.work, "pending.json"))
}

func TestConcurrentMigrationGeneratorReadsPublishedHistory(t *testing.T) {
	path := t.TempDir()
	first, err := openMigrationHistory(path)
	require.NoError(t, err)
	defer func() { _ = first.Close() }()
	type result struct {
		history *migrationHistory
		err     error
	}
	started, opened := make(chan struct{}), make(chan result, 1)
	go func() {
		close(started)
		h, err := openMigrationHistory(path)
		opened <- result{h, err}
	}()
	<-started
	select {
	case second := <-opened:
		if second.history != nil {
			_ = second.history.Close()
		}
		t.Fatalf("second generator returned while first held its lock: %v", second.err)
	case <-time.After(30 * time.Millisecond):
	}
	stem, err := first.Write("concurrent", "SELECT 1;", "SELECT 2;")
	require.NoError(t, err)
	require.NoError(t, first.Close())
	second := <-opened
	require.NoError(t, second.err)
	defer func() { _ = second.history.Close() }()
	require.Len(t, second.history.Files, 1)
	require.Equal(t, stem+".up.sql", second.history.Files[0].Name())
}
