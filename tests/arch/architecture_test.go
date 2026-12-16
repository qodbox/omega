// Package arch checks the import graph of the module against the layering
// described in docs/ARCHITECTURE.md. It reads the imports with go/parser, so
// it needs nothing beyond the standard library, and it skips _test.go files:
// a test may reach across layers, production code may not.
package arch

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const module = "omega"

// skipped holds directories that are not Go packages of the module: vendored
// console assets, the generators' templates, the web starter kits, and tool
// or editor folders.
var skipped = map[string]bool{
	".git":                true,
	".claude":             true,
	".release-guard":      true,
	"node_modules":        true,
	"web":                 true,
	"internal/api/assets": true,
	"cmd/omega/stubs":     true,
	"cmd/omega/webkit":    true,
	"tests":               true,
	"docs":                true,
	"testdata":            true,
	"storage":             true,
	"bin":                 true,
	"tmp":                 true,
	".github":             true,
}

// frameworkToApp lists tolerated edges from the framework to the
// application. It is empty: the rows the framework owns (login attempts, jobs,
// schedule locks) are declared in the framework with aliases in app/models.
// Any new edge fails; an entry may only be added with a removal plan, and is
// dropped as soon as its edge is gone.
var frameworkToApp = map[string]bool{}

// controllersWithDatabase lists the controllers that still reach the database
// themselves instead of through a service. Same contract as frameworkToApp:
// tolerated by name, no new entry, dropped once fixed.
var controllersWithDatabase = map[string]bool{}

// graph maps each production package of the module to the module packages it
// imports.
func graph(t *testing.T) map[string][]string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found from tests/arch: %v", err)
	}

	imports := map[string]map[string]bool{}
	fset := token.NewFileSet()
	walk := func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			if skipped[rel] || skipped[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		pkg := module
		if dir := filepath.ToSlash(filepath.Dir(rel)); dir != "." {
			pkg = module + "/" + dir
		}
		if imports[pkg] == nil {
			imports[pkg] = map[string]bool{}
		}
		for _, spec := range file.Imports {
			target, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			imports[pkg][target] = true
		}
		return nil
	}
	if err := filepath.WalkDir(root, walk); err != nil {
		t.Fatal(err)
	}

	out := map[string][]string{}
	for pkg, targets := range imports {
		for target := range targets {
			out[pkg] = append(out[pkg], target)
		}
		sort.Strings(out[pkg])
	}
	return out
}

// under reports whether pkg is prefix or a package below it.
func under(pkg, prefix string) bool {
	return pkg == prefix || strings.HasPrefix(pkg, prefix+"/")
}

// rule forbids packages under from to import packages under any of the
// forbidden prefixes.
type rule struct {
	name      string
	from      string
	forbidden []string
	except    func(edge string) bool
}

var rules = []rule{
	{
		name:      "the framework does not depend on the application",
		from:      "omega/internal",
		forbidden: []string{"omega/app", "omega/routes", "omega/database", "omega/cmd"},
		except:    func(edge string) bool { return frameworkToApp[edge] },
	},
	{
		name:      "the framework does not import its own facade",
		from:      "omega/internal",
		forbidden: []string{"omega"},
	},
	{
		name:      "the facade only wraps the framework",
		from:      "omega",
		forbidden: []string{"omega/app", "omega/routes", "omega/database", "omega/cmd"},
	},
	{
		name:      "models are rows: they import no other application layer",
		from:      "omega/app/models",
		forbidden: []string{"omega/app/requests", "omega/app/services", "omega/app/presenters", "omega/app/controllers", "omega/app/policies", "omega/app/jobs", "omega/app/listeners", "omega/routes"},
	},
	{
		name:      "requests describe input only",
		from:      "omega/app/requests",
		forbidden: []string{"omega/app/services", "omega/app/presenters", "omega/app/controllers", "omega/app/policies", "omega/app/jobs", "omega/app/listeners", "omega/routes"},
	},
	{
		name:      "services never know about HTTP answers",
		from:      "omega/app/services",
		forbidden: []string{"omega/app/controllers", "omega/app/presenters", "omega/routes"},
	},
	{
		name:      "presenters shape output and call nothing",
		from:      "omega/app/presenters",
		forbidden: []string{"omega/app/controllers", "omega/app/services", "omega/app/requests", "omega/app/policies", "omega/routes"},
	},
	{
		name:      "policies decide, they do not act",
		from:      "omega/app/policies",
		forbidden: []string{"omega/app/controllers", "omega/app/services", "omega/app/presenters", "omega/app/requests", "omega/routes"},
	},
	{
		name:      "controllers are wired by routes, not the other way round",
		from:      "omega/app/controllers",
		forbidden: []string{"omega/routes", "omega/database"},
	},
	{
		name:      "the application is booted by the kernel, never boots it",
		from:      "omega/app",
		forbidden: []string{"omega/internal/kernel", "omega/internal/router", "omega/cmd", "omega/routes"},
	},
	{
		name:      "migrations, seeds and factories stay below the services",
		from:      "omega/database",
		forbidden: []string{"omega/app/services", "omega/app/controllers", "omega/app/presenters", "omega/routes", "omega/cmd"},
	},
	{
		name:      "only the CLI imports the CLI",
		from:      "omega/routes",
		forbidden: []string{"omega/cmd"},
	},
}

func TestLayering(t *testing.T) {
	deps := graph(t)
	if len(deps) < 20 {
		t.Fatalf("only %d packages found: the walk is not reading the module", len(deps))
	}

	for _, r := range rules {
		t.Run(r.name, func(t *testing.T) {
			for pkg, targets := range deps {
				if !under(pkg, r.from) || (r.from == module && pkg != module) {
					continue
				}
				for _, target := range targets {
					for _, forbidden := range r.forbidden {
						if !matches(target, forbidden) {
							continue
						}
						edge := pkg + " -> " + target
						if r.except != nil && r.except(edge) {
							continue
						}
						t.Errorf("%s", edge)
					}
				}
			}
		})
	}
}

// matches treats the bare module path as that one package, and any other
// prefix as the package and everything below it.
func matches(target, forbidden string) bool {
	if forbidden == module {
		return target == module
	}
	return under(target, forbidden)
}

// Inside app/, only controllers speak HTTP. A service takes a
// context.Context; a fiber.Ctx in a service would tie the business logic to
// one transport and keep it out of jobs, the CLI and the MCP server.
func TestOnlyControllersImportFiber(t *testing.T) {
	for pkg, targets := range graph(t) {
		if !under(pkg, "omega/app") || under(pkg, "omega/app/controllers") {
			continue
		}
		for _, target := range targets {
			if strings.HasPrefix(target, "github.com/gofiber/") {
				t.Errorf("%s imports %s", pkg, target)
			}
		}
	}
}

// A controller parses, calls a service and answers: the database belongs to
// the services. A controller importing GORM is writing queries itself.
func TestControllersDoNotTouchTheDatabase(t *testing.T) {
	deps := graph(t)
	for pkg, targets := range deps {
		if !under(pkg, "omega/app/controllers") {
			continue
		}
		for _, target := range targets {
			if under(target, "gorm.io/gorm") && !controllersWithDatabase[pkg] {
				t.Errorf("%s imports %s: move the query into its service", pkg, target)
			}
		}
	}
	for pkg := range controllersWithDatabase {
		found := false
		for _, target := range deps[pkg] {
			if under(target, "gorm.io/gorm") {
				found = true
			}
		}
		if !found {
			t.Errorf("%s no longer imports GORM: remove it from controllersWithDatabase", pkg)
		}
	}
}

// The tolerated framework-to-application edges must still exist: once one is
// removed, its entry has to go too, so the list never hides a new edge of the
// same shape.
func TestToleratedEdgesStillExist(t *testing.T) {
	deps := graph(t)
	for edge := range frameworkToApp {
		from, to, _ := strings.Cut(edge, " -> ")
		found := false
		for _, target := range deps[from] {
			if target == to {
				found = true
			}
		}
		if !found {
			t.Errorf("%s is gone: remove it from frameworkToApp", edge)
		}
	}
}

// The checker must be able to fail: a forbidden edge given to the same
// matching code is reported.
func TestRulesCatchAForbiddenEdge(t *testing.T) {
	if !matches("omega/app/controllers/auth", "omega/app/controllers") {
		t.Error("a sub-package of a forbidden prefix is not matched")
	}
	if matches("omega/app/controllersx", "omega/app/controllers") {
		t.Error("a sibling with the same prefix is matched")
	}
	if !matches("omega", "omega") || matches("omega/internal/auth", "omega") {
		t.Error("the bare module path must match the facade alone")
	}
}
