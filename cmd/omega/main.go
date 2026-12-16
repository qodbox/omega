package main

import (
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"time"

	"github.com/spf13/cobra"

	"omega"
	_ "omega/app/rules"
	_ "omega/database/migrations"
	_ "omega/database/seeds"
)

var configDir = "config"

func init() {
	if os.Getenv("OMEGA_PPROF") != "" {
		go func() { _ = pprofServer(pprofAddr).ListenAndServe() }()
	}
}

// pprofAddr is loopback only: the profiler shows memory and command lines.
const pprofAddr = "127.0.0.1:6060"

// pprofServer exposes the profiler on a mux of its own, so the handlers never
// reach a server that serves http.DefaultServeMux, with timeouts so an idle
// client cannot hold a connection forever. The write timeout leaves room for
// a 30 s CPU profile or trace (the default ?seconds=).
func pprofServer(addr string) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
}

func main() {
	root := &cobra.Command{
		Use:     "omega",
		Short:   "Omega — Go JSON API framework (Fiber · GORM · OpenAPI · GraphQL)",
		Version: omega.Version,
		CompletionOptions: cobra.CompletionOptions{
			HiddenDefaultCmd: true,
		},
		SilenceUsage: true,
	}

	root.PersistentFlags().StringVar(&configDir, "config", "config", "configuration directory")

	root.AddCommand(
		serveCmd(),
		devCmd(),
		buildCmd(),
		testCmd(),
		routesCmd(),
		mcpCmd(),
		healthCmd(),
	)
	root.AddCommand(newCommand())
	root.AddCommand(migrationCommands()...)
	root.AddCommand(makeCommands()...)
	root.AddCommand(webCommands()...)
	root.AddCommand(queueCommands()...)
	root.AddCommand(scheduleCommands()...)

	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
