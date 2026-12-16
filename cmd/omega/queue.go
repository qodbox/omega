package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"omega"
	"omega/internal/queue"
	"omega/internal/scheduler"
)

func queueCommands() []*cobra.Command {
	return []*cobra.Command{
		queueWorkCommand(),
		queueFailedCommand(),
		queueRetryCommand(),
		queueFlushCommand(),
	}
}

func queueWorkCommand() *cobra.Command {
	var (
		queues      string
		concurrency int
		poll        time.Duration
	)

	cmd := &cobra.Command{
		Use:   "queue:work",
		Short: "Process queued jobs until interrupted",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := bootWorker()
			if err != nil {
				return err
			}
			defer shutdown(app)

			names := strings.Split(queues, ",")
			for index := range names {
				names[index] = strings.TrimSpace(names[index])
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			app.Log.Info().
				Strs("queues", names).
				Int("concurrency", concurrency).
				Int("handlers", len(app.Queue.Names())).
				Msg("queue: worker started")

			if addr := app.Cfg.StringOr("queue.metrics_addr", ""); addr != "" {
				stopMetrics, err := serveMetrics(addr, app)
				if err != nil {
					return err
				}
				defer stopMetrics()
			}

			err = app.Queue.Work(ctx, queue.WorkerOptions{
				Queues:          names,
				Concurrency:     concurrency,
				Poll:            poll,
				StuckAfter:      app.Cfg.Duration("queue.stuck_after"),
				Heartbeat:       app.Cfg.Duration("queue.heartbeat"),
				Timeout:         app.Cfg.Duration("queue.timeout"),
				ShutdownTimeout: app.Cfg.Duration("queue.shutdown_timeout"),
				Log:             app.Log,
			})

			stats := app.Queue.Stats()
			app.Log.Info().
				Int64("processed", stats.Processed).
				Int64("failed", stats.Failed).
				Int64("retried", stats.Retried).
				Int64("interrupted", stats.Interrupted).
				Int64("store_errors", stats.StoreErrors).
				Msg("queue: worker stopped")
			return err
		},
	}

	cmd.Flags().StringVar(&queues, "queue", "default", "comma separated queues to consume")
	cmd.Flags().IntVar(&concurrency, "concurrency", 4, "jobs processed in parallel")
	cmd.Flags().DurationVar(&poll, "poll", time.Second, "how long to wait when the queue is empty")
	return cmd
}

func queueFailedCommand() *cobra.Command {
	var limit int

	cmd := &cobra.Command{
		Use:   "queue:failed",
		Short: "List the jobs that exhausted their attempts",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := bootWorker()
			if err != nil {
				return err
			}
			defer shutdown(app)

			entries, err := app.Queue.Store().Failed(cmd.Context(), limit)
			if err != nil {
				return err
			}
			if len(entries) == 0 {
				fmt.Println("no failed job")
				return nil
			}

			fmt.Printf("%-6s %-12s %-24s %-9s %s\n", "ID", "QUEUE", "JOB", "ATTEMPTS", "ERROR")
			fmt.Println(strings.Repeat("─", 96))
			for _, entry := range entries {
				failure := entry.LastError
				if len(failure) > 44 {
					failure = failure[:43] + "…"
				}
				fmt.Printf("%-6d %-12s %-24s %-9s %s\n",
					entry.ID, entry.Queue, entry.Name,
					fmt.Sprintf("%d/%d", entry.Attempts, entry.MaxTries), failure)
			}
			return nil
		},
	}

	cmd.Flags().IntVar(&limit, "limit", 50, "how many to show")
	return cmd
}

func queueRetryCommand() *cobra.Command {
	var id uint

	cmd := &cobra.Command{
		Use:   "queue:retry",
		Short: "Push failed jobs back onto the queue",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := bootWorker()
			if err != nil {
				return err
			}
			defer shutdown(app)

			count, err := app.Queue.Store().Retry(cmd.Context(), id)
			if err != nil {
				return err
			}
			fmt.Printf("queued %d job(s) again\n", count)
			return nil
		},
	}

	cmd.Flags().UintVar(&id, "id", 0, "a single job, or every failed one when omitted")
	return cmd
}

func queueFlushCommand() *cobra.Command {
	var status string

	cmd := &cobra.Command{
		Use:   "queue:flush",
		Short: "Delete jobs from the table",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := bootWorker()
			if err != nil {
				return err
			}
			defer shutdown(app)

			count, err := app.Queue.Store().Purge(cmd.Context(), status)
			if err != nil {
				return err
			}
			fmt.Printf("deleted %d job(s)\n", count)
			return nil
		},
	}

	cmd.Flags().StringVar(&status, "status", "failed", "pending, running, failed, or empty for all")
	return cmd
}

func scheduleCommands() []*cobra.Command {
	run := &cobra.Command{
		Use:   "schedule:run",
		Short: "Run the scheduled tasks until interrupted",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := bootWorker()
			if err != nil {
				return err
			}
			defer shutdown(app)

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			locker := scheduler.NewDBLocker(app.DB)
			app.Scheduler.
				UseLocker(locker).
				ShutdownTimeout(app.Cfg.Duration("scheduler.shutdown_timeout"))

			app.Log.Info().
				Int("tasks", len(app.Scheduler.Tasks())).
				Str("replica", locker.Owner()).
				Msg("scheduler: started")
			return app.Scheduler.Run(ctx)
		},
	}

	list := &cobra.Command{
		Use:   "schedule:list",
		Short: "Show the scheduled tasks and when they run next",
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := bootWorker()
			if err != nil {
				return err
			}
			defer shutdown(app)

			tasks := app.Scheduler.Tasks()
			if len(tasks) == 0 {
				fmt.Println("no scheduled task")
				return nil
			}
			for _, task := range tasks {
				fmt.Println(" ", task)
			}
			return nil
		},
	}

	return []*cobra.Command{run, list}
}

// errOpenMetrics refuses a worker metrics endpoint reachable from the network
// without a token.
var errOpenMetrics = errors.New("queue: QUEUE_METRICS_ADDR listens beyond the loopback interface " +
	"but METRICS_TOKEN is empty: set METRICS_TOKEN (Prometheus sends it as a bearer token), " +
	"or bind the endpoint to 127.0.0.1")

// serveMetrics exposes the worker's metrics: the API's /api/metrics only sees
// the counters of the API process. The endpoint asks for the API's bearer
// token (observability.metrics_token); without one it may only listen on the
// loopback interface.
func serveMetrics(addr string, app *omega.App) (func(), error) {
	token := strings.TrimSpace(app.Cfg.String("observability.metrics_token"))
	if token == "" && !loopbackAddr(addr) {
		return nil, errOpenMetrics
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("queue: metrics server: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", metricsHandler(app.Metrics.Render, token))
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
	}

	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			app.Log.Error().Err(err).Str("addr", addr).Msg("queue: metrics server stopped")
		}
	}()
	app.Log.Info().Str("addr", listener.Addr().String()).Bool("token", token != "").Msg("queue: serving metrics")

	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}, nil
}

// loopbackAddr reports an address only this machine can reach: localhost or
// a loopback IP. An empty host (":9090") listens on every interface.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// bearerMatches compares the request's bearer token with secret in constant
// time.
func bearerMatches(r *http.Request, secret string) bool {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) < 7 || !strings.EqualFold(header[:7], "bearer ") {
		return false
	}
	presented := strings.TrimSpace(header[7:])
	return subtle.ConstantTimeCompare([]byte(presented), []byte(secret)) == 1
}

// metricsHandler answers the Prometheus text exposition. Label values can
// carry outside text (a queue or job name), so the answer is declared plain
// text and a browser may neither sniff it into HTML nor run anything from it:
// the body is never rendered, there is nothing to escape.
//
// With a token, a request must present it as a bearer token (401 otherwise).
func metricsHandler(render func() string, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token != "" && !bearerMatches(r, token) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		header := w.Header()
		header.Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		header.Set("Cache-Control", "no-store")
		// Proven false positive of semgrep's XSS rule: the body is the
		// Prometheus text format, declared text/plain with nosniff and a
		// default-src 'none' policy above, so no browser renders it as HTML;
		// html/template (the rule's advice) would corrupt the format.
		_, _ = io.WriteString(w, render()) // nosemgrep: go.lang.security.audit.xss.no-io-writestring-to-responsewriter.no-io-writestring-to-responsewriter
	})
}
