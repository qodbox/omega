package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain points the storage disk at a temporary directory for the whole
// package. Booting the kernel creates the disk root, and the default
// (storage/app, relative to the project root) put test files into the
// working tree: audit/ok.txt and an untracked storage/app directory after
// every run. A test that needs another root still sets STORAGE_ROOT itself.
func TestMain(m *testing.M) {
	os.Exit(runIsolated(m))
}

func runIsolated(m *testing.M) int {
	dir, err := os.MkdirTemp("", "omega-integration-storage-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "integration: temporary storage:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()

	if err := os.Setenv("STORAGE_ROOT", filepath.Join(dir, "app")); err != nil {
		fmt.Fprintln(os.Stderr, "integration: STORAGE_ROOT:", err)
		return 1
	}
	// Every app booted here runs on its own SQLite file, whatever
	// DB_CONNECTION the shell carries (the CI PostgreSQL job sets it for its
	// migrate steps): a shared server database would mix the tests' rows and
	// rate limit counters. Engine tests reach PostgreSQL and MySQL through
	// OMEGA_TEST_*_DSN and set their own connection with t.Setenv.
	for _, name := range []string{"DB_HOST", "DB_PORT", "DB_DATABASE", "DB_USERNAME", "DB_PASSWORD", "DB_SSLMODE"} {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintln(os.Stderr, "integration:", name+":", err)
			return 1
		}
	}
	if err := os.Setenv("DB_CONNECTION", "sqlite"); err != nil {
		fmt.Fprintln(os.Stderr, "integration: DB_CONNECTION:", err)
		return 1
	}
	return m.Run()
}

func TestBootedAppKeepsItsFilesOutOfTheProjectTree(t *testing.T) {
	s := boot(t)
	root, found := projectRoot()
	if !found {
		t.Skip("no project root found")
	}

	disk, err := filepath.Abs(s.app.Storage.Root())
	if err != nil {
		t.Fatal(err)
	}
	project, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	if disk == project || strings.HasPrefix(disk, project+string(os.PathSeparator)) {
		t.Fatalf("the storage root %s is inside the project %s: tests would write into the working tree", disk, project)
	}
}
