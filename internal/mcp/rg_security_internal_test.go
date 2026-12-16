package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Search used to read every matching file with os.ReadFile, which follows a
// symbolic link anywhere on the machine.
func TestSearchDoesNotFollowALinkOutOfTheProject(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "project")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{root, outside} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "notes.md"), []byte("needle-outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "inside.md"), []byte("needle-inside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "notes.md"), filepath.Join(root, "leak.md")); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}

	got, err := Search(root, "needle-outside", 10)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "leak.md") {
		t.Fatalf("Search read a file outside the project:\n%s", got)
	}

	got, err = Search(root, "needle-inside", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "inside.md:1:") {
		t.Fatalf("Search missed a file inside the project:\n%s", got)
	}
}

func TestReadRefusesALinkOutOfTheProject(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "project")
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "secret.txt"), filepath.Join(root, "leak.txt")); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	if got, err := Read(root, "leak.txt"); err == nil {
		t.Fatalf("Read followed a link out of the project: %q", got)
	}
}

// A failed write to the client used to be printed to io.Discard.
func TestAWriteFailureIsReported(t *testing.T) {
	var diagnostics strings.Builder
	server := New("1.0.0", covTools())
	server.diagnostics = &diagnostics

	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")
	if err := server.Serve(in, covBrokenWriter{}); err != nil {
		t.Fatalf("Serve = %v", err)
	}
	if !strings.Contains(diagnostics.String(), "cannot write the answer") {
		t.Fatalf("the write failure was lost: %q", diagnostics.String())
	}
}
