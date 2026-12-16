package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiskWritesPrivateFilesAndDirectories(t *testing.T) {
	disk, err := New(filepath.Join(t.TempDir(), "files"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := disk.PutBytes("a/b.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := disk.Put("a/c.txt", strings.NewReader("y")); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{disk.Root(), filepath.Join(disk.Root(), "a")} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if extra := info.Mode().Perm() &^ dirMode; extra != 0 {
			t.Errorf("%s is %v, wider than %v", path, info.Mode().Perm(), dirMode)
		}
	}
	for _, name := range []string{"a/b.txt", "a/c.txt"} {
		info, err := os.Stat(filepath.Join(disk.Root(), name))
		if err != nil {
			t.Fatal(err)
		}
		if extra := info.Mode().Perm() &^ fileMode; extra != 0 {
			t.Errorf("%s is %v, wider than %v", name, info.Mode().Perm(), fileMode)
		}
	}
}

// A link swapped in after the name was checked (a race with another local
// process) must not let the write land outside: the file operation itself
// goes through an os.Root.
func TestDiskOperationsCannotFollowALinkSwappedAfterTheCheck(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	disk, err := New(filepath.Join(base, "files"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := disk.PutBytes("sub/keep.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}

	root, relative, err := disk.open("sub/secret.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer closeRoot(root)

	// The check passed on a real directory; now it becomes a link out.
	if err := os.RemoveAll(filepath.Join(disk.Root(), "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(disk.Root(), "sub")); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}

	if err := root.WriteFile(relative, []byte("overwritten"), fileMode); err == nil {
		t.Error("the write followed the swapped link")
	}
	if _, err := root.ReadFile(relative); err == nil {
		t.Error("the read followed the swapped link")
	}
	witness, err := os.OpenRoot(outside)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = witness.Close() }()
	raw, err := witness.ReadFile("secret.txt")
	if err != nil || string(raw) != "secret" {
		t.Errorf("the file outside changed: %q, %v", raw, err)
	}

	// Through the public API the link is refused up front.
	if _, err := disk.Get("sub/secret.txt"); !errors.Is(err, ErrOutsideRoot) {
		t.Errorf("Get = %v, want ErrOutsideRoot", err)
	}
}

func TestDiskFoldsTraversalInsideTheRoot(t *testing.T) {
	base := t.TempDir()
	disk, err := New(filepath.Join(base, "files"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../escape.txt", "../../escape.txt", "/escape.txt", "a/../../escape.txt"} {
		if err := disk.PutBytes(name, []byte(name)); err != nil {
			t.Fatalf("PutBytes(%q) = %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(base, "escape.txt")); err == nil {
		t.Fatal("a dotted name escaped the root")
	}
	if !disk.Exists("escape.txt") {
		t.Fatal("the folded name is not inside the root")
	}
}
