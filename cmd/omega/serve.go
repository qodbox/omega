package main

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"omega"
	"omega/routes"
)

func bootWeb() (*omega.App, error) {
	app, err := omega.Boot(omega.WithConfigDir(configDir))
	if err != nil {
		return nil, err
	}

	if err := routes.RegisterAPI(app); err != nil {
		return nil, err
	}
	return app, nil
}

func bootWorker() (*omega.App, error) {
	app, err := omega.Boot(omega.WithConfigDir(configDir), omega.WithoutHTTP())
	if err != nil {
		return nil, err
	}
	if err := routes.RegisterWorkers(app); err != nil {
		return nil, err
	}
	return app, nil
}

func bootCLI() (*omega.App, error) {
	return omega.Boot(omega.WithConfigDir(configDir), omega.WithoutHTTP())
}

func serveCmd() *cobra.Command {
	var port int

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the HTTP server",
		RunE: func(cmd *cobra.Command, args []string) error {
			if port > 0 {
				if err := os.Setenv("APP_PORT", fmt.Sprint(port)); err != nil {
					return fmt.Errorf("serve: --port: %w", err)
				}
			}

			app, err := bootWeb()
			if err != nil {
				return err
			}
			if err := ensureMigrated(app); err != nil {
				_ = app.Shutdown()
				return err
			}

			if behind, stale := staleBinary(); stale && app.Cfg.IsLocal() {
				app.Log.Warn().
					Str("behind", behind.Round(time.Second).String()).
					Msg("this binary is older than the sources — run go install ./cmd/omega, or use omega dev")
			}

			return app.Run()
		},
	}

	cmd.Flags().IntVarP(&port, "port", "p", 0, "override the configured port")
	return cmd
}

func devCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "dev",
		Short: "Run the server with hot reload (air)",
		Long:  "Recompiles and restarts on every Go change.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := exec.LookPath("air"); err != nil {
				return fmt.Errorf("air is not installed — run: go install github.com/air-verse/air@latest")
			}

			air := exec.Command("air")
			air.Stdout, air.Stderr, air.Stdin = os.Stdout, os.Stderr, os.Stdin
			return air.Run()
		},
	}
}

func buildCmd() *cobra.Command {
	var output string
	var drivers []string

	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build a production binary",
		Long: "Builds with CGO disabled. The SQLite driver is pure Go, so the result\n" +
			"is a static binary that cross-compiles and runs on a scratch image.\n\n" +
			"--drivers keeps only the database drivers you ship with: leaving out\n" +
			"postgres and mysql takes about 4 MB off the binary.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			goArgs, err := buildArgs(output, drivers)
			if err != nil {
				return err
			}

			// The program is the fixed "go" tool; buildArgs checked every
			// argument (the output cannot pass for a flag, the tags come from
			// the closed driver list), and each one is a separate argv entry
			// (no shell). It is the local CLI user's own build command.
			build := exec.Command("go", goArgs...) //nolint:gosec // G204: fixed program, arguments validated by buildArgs.
			build.Env = append(os.Environ(), "CGO_ENABLED=0")
			build.Stdout, build.Stderr = os.Stdout, os.Stderr

			if err := build.Run(); err != nil {
				return err
			}
			fmt.Println("built", output)
			return nil
		},
	}

	cmd.Flags().StringSliceVar(&drivers, "drivers", nil,
		"database drivers to keep: sqlite, postgres, mysql (all of them by default)")
	cmd.Flags().StringVarP(&output, "output", "o", "bin/app", "output path")
	return cmd
}

func testCmd() *cobra.Command {
	var coverage bool

	cmd := &cobra.Command{
		Use:   "test",
		Short: "Run the test suite",
		RunE: func(cmd *cobra.Command, args []string) error {
			testArgs := []string{"test", "./..."}
			if coverage {
				testArgs = append(testArgs,
					"-coverprofile=coverage.out",
					"-covermode=atomic",
					"-coverpkg=./...",
				)
			}
			testArgs = append(testArgs, args...)

			test := exec.Command("go", testArgs...)
			test.Stdout, test.Stderr = os.Stdout, os.Stderr
			if err := test.Run(); err != nil {
				return err
			}

			if coverage {
				fmt.Println("\ncoverage profile written to coverage.out")
				fmt.Println("inspect it with: go tool cover -html=coverage.out")
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&coverage, "coverage", false, "collect a coverage profile")
	return cmd
}

func routesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "routes",
		Short: "List the registered routes",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := bootWeb()
			if err != nil {
				return err
			}
			defer shutdown(app)

			type entry struct {
				path    string
				methods []string
			}
			var order []string
			byName := map[string]*entry{}

			for _, stack := range app.Fiber.Stack() {
				for _, route := range stack {
					if route.Name == "" {
						continue
					}
					found, ok := byName[route.Name]
					if !ok {
						found = &entry{path: route.Path}
						byName[route.Name] = found
						order = append(order, route.Name)
					}
					if !slices.Contains(found.methods, route.Method) {
						found.methods = append(found.methods, route.Method)
					}
				}
			}

			fmt.Printf("%-14s %-28s %s\n", "METHOD", "PATH", "NAME")
			fmt.Println(strings.Repeat("─", 72))
			for _, name := range order {
				route := byName[name]
				fmt.Printf("%-14s %-28s %s\n", strings.Join(route.methods, "|"), route.path, name)
			}
			return nil
		},
	}
}

// knownDrivers are the database drivers the binary can embed.
var knownDrivers = []string{"sqlite", "postgres", "mysql"}

// buildArgs is the argument list of `go build`. The output must be a file
// path, not something the go tool would read as a flag, and every driver must
// be a known one: a typo would otherwise silently drop all three drivers.
func buildArgs(output string, drivers []string) ([]string, error) {
	if strings.TrimSpace(output) == "" || strings.HasPrefix(output, "-") {
		return nil, fmt.Errorf("build: --output %q: give a file path", output)
	}
	for _, name := range drivers {
		if !slices.Contains(knownDrivers, strings.ToLower(strings.TrimSpace(name))) {
			return nil, fmt.Errorf("build: --drivers: unknown driver %q (want %s)", name, strings.Join(knownDrivers, ", "))
		}
	}

	goArgs := []string{"build", "-trimpath", "-ldflags", "-s -w"}
	if tags := excludedDriverTags(drivers); tags != "" {
		goArgs = append(goArgs, "-tags", tags)
	}
	return append(goArgs, "-o", output, "./cmd/omega"), nil
}

// The build embeds every driver; exclude the ones that were not asked for.
func excludedDriverTags(kept []string) string {
	if len(kept) == 0 {
		return ""
	}

	wanted := map[string]bool{}
	for _, name := range kept {
		wanted[strings.ToLower(strings.TrimSpace(name))] = true
	}

	tags := []string{}
	for _, driver := range knownDrivers {
		if !wanted[driver] {
			tags = append(tags, "no"+driver)
		}
	}
	return strings.Join(tags, ",")
}
