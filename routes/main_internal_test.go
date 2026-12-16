package routes

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain points the storage disk at a temporary directory for the whole
// package. Booting the application creates the disk root, and the default
// (storage/app, relative to the project root) put an untracked directory into
// the working tree after every run. A test that needs another root still sets
// STORAGE_ROOT itself (t.Setenv wins over this default).
func TestMain(m *testing.M) {
	os.Exit(runWithTemporaryStorage(m))
}

func runWithTemporaryStorage(m *testing.M) int {
	dir, err := os.MkdirTemp("", "omega-routes-storage-")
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

// TestStorageRootIsTemporary checks what TestMain promises: the storage disk
// of this package's tests lives outside the working tree.
func TestStorageRootIsTemporary(t *testing.T) {
	root := os.Getenv("STORAGE_ROOT")
	if root == "" {
		t.Fatal("STORAGE_ROOT is not set")
	}
	if !strings.HasPrefix(root, os.TempDir()) {
		t.Fatalf("STORAGE_ROOT = %q, want a directory under %q", root, os.TempDir())
	}
}
