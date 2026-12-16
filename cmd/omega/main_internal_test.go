package main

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
	dir, err := os.MkdirTemp("", "omega-main-storage-")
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

// outsideTree fails when path lies inside the project tree root.
func outsideTree(t *testing.T, path, root string) {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	project, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	if rel, err := filepath.Rel(project, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		t.Fatalf("the storage root %s is inside the project %s: tests would write into the working tree", abs, project)
	}
}

func TestBootedCommandKeepsItsFilesOutOfTheProjectTree(t *testing.T) {
	insideProject(t)
	root, _ := projectRoot()

	app, err := bootWorker()
	if err != nil {
		t.Fatalf("bootWorker: %v", err)
	}
	defer func() { _ = app.Shutdown() }()

	outsideTree(t, app.Storage.Root(), root)
}
