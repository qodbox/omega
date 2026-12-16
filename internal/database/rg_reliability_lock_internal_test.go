package database

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLockFileLocationOnlyAcceptsAnAbsoluteFile(t *testing.T) {
	dir := t.TempDir()
	gotDir, name, err := lockFileLocation(filepath.Join(dir, "sub", "..", "omega.db"))
	if err != nil {
		t.Fatal(err)
	}
	if gotDir != dir || name != "omega.db.migrate.lock" {
		t.Errorf("location = %q, %q; want %q, omega.db.migrate.lock", gotDir, name, dir)
	}

	for _, bad := range []string{"", "omega.db", "../omega.db", "/", dir + string(filepath.Separator), "/tmp/x\x00y"} {
		if _, _, err := lockFileLocation(bad); !errors.Is(err, errLockPath) {
			t.Errorf("lockFileLocation(%q) = %v, want errLockPath", bad, err)
		}
	}
}

// A relative DSN (the default database/omega.db) is reported by SQLite as an
// absolute path, so the lock still lands next to the database file.
func TestARelativeSqliteDSNStillLocksNextToTheDatabase(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Mkdir("data", 0o750); err != nil {
		t.Fatal(err)
	}
	db := sqliteAt(t, filepath.Join("data", "app.db"))

	reported, err := sqliteFile(db)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(reported) {
		t.Fatalf("PRAGMA database_list reported %q, want an absolute path", reported)
	}

	sawLock := false
	if err := WithMigrationLock(db, func() error {
		_, statErr := os.Stat(filepath.Join(dir, "data", "app.db.migrate.lock"))
		sawLock = statErr == nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !sawLock {
		t.Error("no lock file next to the database while the lock was held")
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "app.db.migrate.lock")); !os.IsNotExist(err) {
		t.Errorf("the lock file outlived the lock: %v", err)
	}
}
