package kernel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain points the storage disk at a temporary directory for the whole
// package. Booting the kernel creates the disk root, and the default
// (storage/app, relative to the project root) put an untracked directory into
// the working tree after every run. A test that needs another root still sets
// STORAGE_ROOT itself (t.Setenv wins over this default).
func TestMain(m *testing.M) {
	os.Exit(runWithTemporaryStorage(m))
}

func runWithTemporaryStorage(m *testing.M) int {
	dir, err := os.MkdirTemp("", "omega-kernel-storage-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "tests: temporary storage:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()

	if err := os.Setenv("STORAGE_ROOT", filepath.Join(dir, "app")); err != nil {
		fmt.Fprintln(os.Stderr, "tests: STORAGE_ROOT:", err)
		return 1
	}
	return m.Run()
}

func TestBootedKernelKeepsItsFilesOutOfTheProjectTree(t *testing.T) {
	app := bootForTest(t, WithoutHTTP())
	working, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, found := FindRoot(working)
	if !found {
		t.Skip("no project root found")
	}
	disk, err := filepath.Abs(app.Storage.Root())
	if err != nil {
		t.Fatal(err)
	}
	if rel, err := filepath.Rel(root, disk); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		t.Fatalf("the storage root %s is inside the project %s: tests would write into the working tree", disk, root)
	}
}
