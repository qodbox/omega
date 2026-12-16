// Package generators checks the make:* commands end to end: it copies the
// module, runs every generator the README lists, and requires the result to
// compile and vet. The README promises that each generated file compiles on
// its own and that the full scaffold fits the layers; only building the
// output proves it.
package generators

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// skippedEntries are left out of the copy: version control, local secrets and
// databases, and anything a frontend install may have put there.
var skippedEntries = map[string]bool{
	".git":         true,
	".claude":      true,
	".env":         true,
	"node_modules": true,
	"web":          true,
	"omega.db":     true,
	"coverage.out": true,
}

// moduleFS is the module tree minus skippedEntries.
type moduleFS struct{ root fs.FS }

func (m moduleFS) Open(name string) (fs.File, error) {
	if skippedEntries[filepath.Base(name)] {
		return nil, fs.ErrNotExist
	}
	return m.root.Open(name)
}

func (m moduleFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(m.root, name)
	if err != nil {
		return nil, err
	}
	kept := entries[:0]
	for _, entry := range entries {
		if !skippedEntries[entry.Name()] {
			kept = append(kept, entry)
		}
	}
	return kept, nil
}

func copyModule(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found: %v", err)
	}
	work := filepath.Join(t.TempDir(), "omega")
	if err := os.CopyFS(work, moduleFS{root: os.DirFS(root)}); err != nil {
		t.Fatalf("copying the module: %v", err)
	}
	return work
}

func run(t *testing.T, dir string, cmd *exec.Cmd) string {
	t.Helper()
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(cmd.Args, " "), err, out)
	}
	return string(out)
}

func TestEveryGeneratorProducesCodeThatCompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("copies and builds the whole module")
	}
	work := copyModule(t)
	run(t, work, exec.Command("go", "build", "-o", "omega-gen", "./cmd/omega"))

	// The full scaffold, then every standalone generator on other names, so
	// both the slice and the "compiles on its own" promise are exercised.
	run(t, work, exec.Command("./omega-gen", "make:model", "Post", "-a"))
	run(t, work, exec.Command("./omega-gen", "make:model", "Tag", "-sf"))
	run(t, work, exec.Command("./omega-gen", "make:service", "Invoice"))
	run(t, work, exec.Command("./omega-gen", "make:request", "Invoice"))
	run(t, work, exec.Command("./omega-gen", "make:controller", "Invoice"))
	run(t, work, exec.Command("./omega-gen", "make:resource", "Invoice"))
	run(t, work, exec.Command("./omega-gen", "make:controller", "Order", "-r"))
	run(t, work, exec.Command("./omega-gen", "make:policy", "Post"))
	run(t, work, exec.Command("./omega-gen", "make:rule", "Siret"))
	run(t, work, exec.Command("./omega-gen", "make:event", "OrderPaid"))
	run(t, work, exec.Command("./omega-gen", "make:listener", "NotifyAdmin"))
	run(t, work, exec.Command("./omega-gen", "make:job", "SendInvoice"))
	run(t, work, exec.Command("./omega-gen", "make:mail", "Invoice"))
	run(t, work, exec.Command("./omega-gen", "make:notification", "Welcome"))
	run(t, work, exec.Command("./omega-gen", "make:observer", "Post"))
	run(t, work, exec.Command("./omega-gen", "make:middleware", "EnsureAdmin"))
	run(t, work, exec.Command("./omega-gen", "make:test", "Pricing"))
	run(t, work, exec.Command("./omega-gen", "make:migration", "add_slug_to_posts"))
	run(t, work, exec.Command("./omega-gen", "make:seed", "Demo"))
	run(t, work, exec.Command("./omega-gen", "make:factory", "Demo"))

	for _, path := range []string{
		"app/models/post.go",
		"app/requests/post/requests.go",
		"app/services/post/service.go",
		"app/presenters/post/presenter.go",
		"app/controllers/post/controller.go",
		"app/controllers/order/controller.go",
		"app/policies/post.go",
		"app/rules/siret.go",
		"app/events/order_paid.go",
		"app/listeners/notify_admin.go",
		"app/jobs/send_invoice.go",
		"app/mails/invoice.go",
		"app/notifications/welcome.go",
		"app/observers/post.go",
		"app/middleware/ensure_admin.go",
		"tests/unit/pricing_test.go",
		"database/seeds/demo_seed.go",
		"database/factories/demo_factory.go",
	} {
		if _, err := os.Stat(filepath.Join(work, path)); err != nil {
			t.Errorf("%s was not generated: %v", path, err)
		}
	}

	// A second run without --force must refuse to overwrite.
	overwrite := exec.Command("./omega-gen", "make:policy", "Post")
	overwrite.Dir = work
	if out, err := overwrite.CombinedOutput(); err == nil {
		t.Errorf("make:policy over an existing file succeeded without --force: %s", out)
	}
	run(t, work, exec.Command("./omega-gen", "make:policy", "Post", "--force"))

	// vet compiles every package and every test file, generated ones included.
	run(t, work, exec.Command("go", "vet", "./..."))
}
