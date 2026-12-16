package main

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

var skipped = map[string]bool{
	".git":         true,
	"tmp":          true,
	"bin":          true,
	"node_modules": true,
	"dist":         true,
	".claude":      true,
}

// newOptions are the flags of `omega new`.
type newOptions struct {
	module  string
	withWeb bool
	noGit   bool
}

// runNew creates the project name from the Omega project around the working
// directory: copy, module rename, a fresh .env, then git init.
func runNew(name string, opts newOptions) error {
	target, module, source, err := planNew(name, opts.module)
	if err != nil {
		return err
	}
	if err := scaffold(source, target, module, opts); err != nil {
		return err
	}
	printNextSteps(name, opts.withWeb)
	return nil
}

// planNew resolves where the project goes, its module path and the project it
// is copied from, and refuses an existing target or an invalid module path.
func planNew(name, module string) (target, resolved, source string, err error) {
	target, err = filepath.Abs(name)
	if err != nil {
		return "", "", "", err
	}
	if _, statErr := os.Stat(target); statErr == nil {
		return "", "", "", fmt.Errorf("%s already exists", name)
	}
	source, found := projectRoot()
	if !found {
		return "", "", "", fmt.Errorf("run this from an Omega project, or install the binary from one")
	}
	if module == "" {
		module = filepath.Base(target)
	}
	if err := checkModule(module); err != nil {
		return "", "", "", err
	}
	return target, module, source, nil
}

// scaffold copies source into target and makes it a project of its own.
func scaffold(source, target, module string, opts newOptions) error {
	if err := copyTree(source, target, opts.withWeb); err != nil {
		return err
	}
	if err := rename(target, module); err != nil {
		return err
	}
	if err := writeEnv(target); err != nil {
		return err
	}
	if !opts.noGit {
		initGit(target)
	}
	return nil
}

func printNextSteps(name string, withWeb bool) {
	fmt.Printf(`
  %s is ready.

    cd %s
    go run ./cmd/omega migrate:fresh --seed
    go run ./cmd/omega serve
`, name, name)
	if withWeb {
		fmt.Printf("    cd web && bun install && bun run dev\n")
	}
	fmt.Println()
}

func newCommand() *cobra.Command {
	var (
		module  string
		withWeb bool
		noGit   bool
	)

	cmd := &cobra.Command{
		Use:   "new <name>",
		Short: "Create a new project from this one",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runNew(args[0], newOptions{module: module, withWeb: withWeb, noGit: noGit})
		},
	}

	cmd.Flags().StringVar(&module, "module", "", "the Go module path, defaults to the project name")
	cmd.Flags().BoolVar(&withWeb, "web", false, "include the Nuxt interface")
	cmd.Flags().BoolVar(&noGit, "no-git", false, "skip git init")
	return cmd
}

// checkModule refuses a module path the go tool would reject, or one that
// would break out of the quoted import paths rename writes it into: segments
// of letters, digits and . _ ~ -, separated by single slashes.
func checkModule(module string) error {
	invalid := fmt.Errorf("new: module path %q: use letters, digits, '.', '_', '~', '-' and '/' between segments (or pass --module)", module)
	if module == "" || len(module) > 255 {
		return invalid
	}
	for _, segment := range strings.Split(module, "/") {
		if !validSegment(segment) {
			return invalid
		}
	}
	return nil
}

// validSegment accepts one segment of a module path: not empty, not . or ..,
// not starting with '-', and made of letters, digits and . _ ~ - only.
func validSegment(segment string) bool {
	if segment == "" || segment == "." || segment == ".." || strings.HasPrefix(segment, "-") {
		return false
	}
	for _, r := range segment {
		if !validModuleRune(r) {
			return false
		}
	}
	return true
}

func validModuleRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	default:
		return r == '.' || r == '_' || r == '~' || r == '-'
	}
}

func projectRoot() (string, bool) {
	working, err := os.Getwd()
	if err != nil {
		return "", false
	}
	current := working

	for {
		if _, err := os.Stat(filepath.Join(current, "config", "app.yaml")); err == nil {
			if _, err := os.Stat(filepath.Join(current, "go.mod")); err == nil {
				return current, true
			}
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", false
		}
		current = parent
	}
}

// copyTree copies the project at source into target. Both sides go through an
// os.Root: a read or a write can only reach a file inside its own tree, even
// through a symbolic link or a path swapped while the walk runs. A link in the
// source that points out of it is refused, not followed.
func copyTree(source, target string, withWeb bool) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(target, info.Mode().Perm()); err != nil {
		return err
	}
	from, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	to, err := os.OpenRoot(target)
	if err != nil {
		return err
	}
	defer func() { _ = to.Close() }()

	return fs.WalkDir(from.FS(), ".", func(relative string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if relative == "." {
			return nil
		}
		if skip, err := copySkipped(relative, entry, withWeb); skip || err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return to.MkdirAll(relative, info.Mode().Perm())
		}
		content, err := from.ReadFile(relative)
		if err != nil {
			return err
		}
		return to.WriteFile(relative, content, info.Mode().Perm())
	})
}

// copySkipped reports an entry copyTree leaves out: build output and local
// state (skipped), the web front when it is not wanted, databases, logs and
// the .env. A skipped directory returns fs.SkipDir so the walk stays out.
func copySkipped(relative string, entry fs.DirEntry, withWeb bool) (bool, error) {
	first, _, _ := strings.Cut(relative, "/")
	if skipped[first] || skipped[entry.Name()] || (!withWeb && first == "web") {
		if entry.IsDir() {
			return true, fs.SkipDir
		}
		return true, nil
	}
	name := entry.Name()
	if strings.HasSuffix(name, ".db") ||
		strings.HasSuffix(name, ".db-wal") ||
		strings.HasSuffix(name, ".db-shm") ||
		name == ".env" ||
		strings.HasSuffix(name, ".log") {
		return true, nil
	}
	return false, nil
}

// rename moves the copied project to its own module path, through a root
// scoped to target.
func rename(target, module string) error {
	if module == "omega" {
		return nil
	}
	root, err := os.OpenRoot(target)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	return fs.WalkDir(root.FS(), ".", func(relative string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !strings.HasSuffix(entry.Name(), ".go") &&
			entry.Name() != "go.mod" &&
			!strings.HasSuffix(entry.Name(), ".stub") {
			return nil
		}

		content, err := root.ReadFile(relative)
		if err != nil {
			return err
		}

		text := string(content)
		text = strings.ReplaceAll(text, `"omega/`, `"`+module+`/`)
		text = strings.ReplaceAll(text, `"omega"`, `"`+module+`"`)
		text = strings.ReplaceAll(text, "module omega", "module "+module)

		info, err := entry.Info()
		if err != nil {
			return err
		}
		return root.WriteFile(relative, []byte(text), info.Mode().Perm())
	})
}

// writeEnv writes the new project's .env from its .env.example, with a fresh
// AUTH_SECRET, inside target only.
func writeEnv(target string) error {
	root, err := os.OpenRoot(target)
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()
	example, err := root.ReadFile(".env.example")
	if err != nil {
		return nil
	}

	raw := make([]byte, 48)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	secret := base64.StdEncoding.EncodeToString(raw)

	content := strings.Replace(string(example), "AUTH_SECRET=", "AUTH_SECRET="+secret, 1)
	return root.WriteFile(".env", []byte(content), 0o600)
}

func initGit(target string) {
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	command := exec.Command("git", "init", "--quiet")
	command.Dir = target
	_ = command.Run()
}
