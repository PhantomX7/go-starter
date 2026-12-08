package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ariga.io/atlas/sql/migrate"
	"ariga.io/atlas/sql/sqltool"
	"github.com/rogpeppe/go-internal/lockedfile"
)

const migrationTimestamp = "20060102150405"

// Keep user-provided names within one portable filename and one atlas.sum line.
func validMigrationName(name string) bool {
	// Leave room for the timestamp and the longer rollback suffix in a
	// 255-byte filename, including when this history is checked out on Linux.
	const maxNameBytes = 255 - len(migrationTimestamp+"_.down.sql")
	return len(name) <= maxNameBytes && strings.TrimSpace(name) != "" &&
		!strings.ContainsAny(name, "\\/<>:\"|?*") && strings.IndexFunc(name, func(r rune) bool { return r < ' ' }) < 0
}

type migrationHistory struct {
	Files []migrate.File
	dir   *sqltool.GolangMigrateDir
	work  string
	lock  *lockedfile.File
}

// pendingMigration is recorded before publishing either SQL file. A later run
// can complete the same pair after a process interruption.
type pendingMigration struct {
	Stem, Up, Down, PreviousSum string
}

func openMigrationHistory(path string) (*migrationHistory, error) {
	dir, err := sqltool.NewGolangMigrateDir(path)
	if err != nil {
		return nil, err
	}
	work := filepath.Join(path, "tmp", "migrate-create")
	if err := os.MkdirAll(work, 0750); err != nil {
		return nil, err
	}
	lock, err := lockedfile.Edit(filepath.Join(work, "lock"))
	if err != nil {
		return nil, fmt.Errorf("lock migration history: %w", err)
	}
	h := &migrationHistory{dir: dir, work: work, lock: lock}
	if err := h.load(); err != nil {
		return nil, errors.Join(err, h.Close())
	}
	return h, nil
}

func (h *migrationHistory) Close() error { return h.lock.Close() }

func (h *migrationHistory) load() error {
	journal, err := os.ReadFile(filepath.Join(h.work, "pending.json"))
	switch {
	case err == nil:
		var pending pendingMigration
		if err := json.Unmarshal(journal, &pending); err != nil {
			return fmt.Errorf("read pending migration: %w", err)
		}
		if err := h.publish(pending); err != nil {
			return fmt.Errorf("finish pending migration: %w", err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	files, err := h.readFiles()
	if err != nil {
		return err
	}
	h.Files = files
	return nil
}

func (h *migrationHistory) readFiles() ([]migrate.File, error) {
	if err := migrate.Validate(h.dir); err != nil {
		return nil, fmt.Errorf("validate atlas.sum: %w", err)
	}
	files, err := h.dir.Files()
	if err != nil {
		return nil, err
	}
	downFiles, err := fs.Glob(h.dir, "*.down.sql")
	if err != nil {
		return nil, err
	}
	if len(files) != len(downFiles) {
		return nil, errors.New("migration history has an unpaired up or down file")
	}
	// Both lists use filename order. Each version must identify one full pair.
	for i, file := range files {
		if downFiles[i] != strings.TrimSuffix(file.Name(), ".up.sql")+".down.sql" {
			return nil, fmt.Errorf("missing down migration for %s", file.Name())
		}
		if i > 0 && file.Version() == files[i-1].Version() {
			return nil, fmt.Errorf("duplicate migration version %s", file.Version())
		}
	}
	return files, nil
}

// External tools can change history while this generator is planning.
func (h *migrationHistory) verifyUnchanged() error {
	files, err := h.readFiles()
	if err != nil {
		return err
	}
	if !slices.EqualFunc(h.Files, files, func(a, b migrate.File) bool {
		return a.Name() == b.Name() && bytes.Equal(a.Bytes(), b.Bytes())
	}) {
		return errors.New("migration history changed during planning; rerun make migrate-create")
	}
	return nil
}

func (h *migrationHistory) Write(name, upSQL, downSQL string) (string, error) {
	if !validMigrationName(name) {
		return "", fmt.Errorf("invalid migration filename %q", name)
	}
	if strings.TrimSpace(upSQL) == "" && strings.TrimSpace(downSQL) == "" {
		return "", h.verifyUnchanged()
	}
	if strings.TrimSpace(upSQL) == "" || strings.TrimSpace(downSQL) == "" {
		return "", errors.New("migration requires both forward and reverse SQL")
	}
	version := time.Now().UTC().Truncate(time.Second)
	if len(h.Files) > 0 {
		last := h.Files[len(h.Files)-1].Version()
		if version.Format(migrationTimestamp) <= last {
			t, err := time.Parse(migrationTimestamp, last)
			if err != nil {
				return "", fmt.Errorf("cannot append after migration version %q: %w", last, err)
			}
			version = t.Add(time.Second)
		}
	}
	before, err := migrate.NewHashFile(h.Files)
	if err != nil {
		return "", err
	}
	p := pendingMigration{
		Stem:        version.Format(migrationTimestamp) + "_" + name,
		Up:          upSQL,
		Down:        downSQL,
		PreviousSum: before.Sum(),
	}
	if err := h.verifyUnchanged(); err != nil {
		return "", err
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	if err := h.writeFile(filepath.Join(h.work, "pending.json"), b, false); err != nil {
		return "", err
	}
	return p.Stem, h.publish(p)
}

func (h *migrationHistory) publish(p pendingMigration) error {
	version, name, ok := strings.Cut(p.Stem, "_")
	if _, err := time.Parse(migrationTimestamp, version); !ok || err != nil || !validMigrationName(name) {
		return fmt.Errorf("invalid pending migration filename %q", p.Stem)
	}
	files, err := h.dir.Files()
	if err != nil {
		return err
	}
	up := migrate.NewLocalFile(p.Stem+".up.sql", []byte(p.Up))
	if len(files) > 0 && files[len(files)-1].Name() == up.Name() {
		files = files[:len(files)-1]
	}
	before, err := migrate.NewHashFile(files)
	if err != nil {
		return err
	}
	if before.Sum() != p.PreviousSum {
		return errors.New("historical migrations changed; reconcile the pending migration with the history")
	}
	files = append(files, up)
	sum, err := migrate.NewHashFile(files)
	if err != nil {
		return err
	}
	// A process can stop before or after replacing atlas.sum. Only those two
	// checksum states belong to this publication.
	stored, err := fs.ReadFile(h.dir, migrate.HashFileName)
	if err == nil {
		var recorded migrate.HashFile
		if err := recorded.UnmarshalText(stored); err != nil {
			return fmt.Errorf("read atlas.sum before publishing: %w", err)
		}
		if recorded.Sum() != p.PreviousSum && recorded.Sum() != sum.Sum() {
			return errors.New("atlas.sum changed since the migration was prepared")
		}
	} else if !errors.Is(err, fs.ErrNotExist) || len(files) > 1 {
		return fmt.Errorf("read atlas.sum before publishing: %w", err)
	}
	if err := h.writeFile(filepath.Join(h.dir.Path(), p.Stem+".down.sql"), []byte(p.Down), false); err != nil {
		return err
	}
	if err := h.writeFile(filepath.Join(h.dir.Path(), up.Name()), up.Bytes(), false); err != nil {
		return err
	}
	content, err := sum.MarshalText()
	if err != nil {
		return err
	}
	if err := h.writeFile(filepath.Join(h.dir.Path(), migrate.HashFileName), content, true); err != nil {
		return err
	}
	h.Files = files
	return os.Remove(filepath.Join(h.work, "pending.json"))
}

func (h *migrationHistory) writeFile(dst string, data []byte, replace bool) error {
	if !replace {
		existing, err := os.ReadFile(dst) // #nosec G304 -- destinations are fixed paths or validated migration filenames.
		if err == nil {
			if bytes.Equal(existing, data) {
				return nil // Already published before an interruption.
			}
			return fmt.Errorf("migration file already exists with different content: %s", dst)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	// The OS lock protects this same-filesystem temporary file across processes.
	tmp := filepath.Join(h.work, "write.tmp")
	if err := os.WriteFile(tmp, data, 0644); err != nil { // #nosec G306 -- these SQL files and their checksum become repository sources.
		return err
	}
	return os.Rename(tmp, dst)
}
