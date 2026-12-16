package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const (
	// healthPath is the route routes/api.go registers as api.health: 200 when
	// the process and its database answer, 503 when the database does not.
	healthPath = "/api/health"
	// defaultHealthPort is the API port when APP_PORT is unset.
	defaultHealthPort = 3000
	// healthTimeout bounds the whole probe.
	healthTimeout = 3 * time.Second
)

// healthCmd is the container HEALTHCHECK (CMD ["/omega", "health"]): the image
// is built FROM scratch and has no shell, curl or wget. It boots neither the
// configuration nor the database: it only asks the running API.
func healthCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "health",
		Short: "Probe the local API's health route (exit 0 on 200)",
		Long: "Sends GET http://127.0.0.1:$APP_PORT" + healthPath + " (APP_PORT defaults to 3000)\n" +
			"with a 3 s timeout, no proxy and no redirect, and exits 0 on a 200,\n" +
			"1 otherwise (refused, timed out, redirected, any other status).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			port, err := healthPort(os.Getenv("APP_PORT"))
			if err != nil {
				return err
			}
			return probeHealth(cmd.Context(), port, healthTimeout)
		},
	}
}

// healthPort reads APP_PORT as an integer between 1 and 65535, 3000 when
// unset. Nothing else is accepted.
func healthPort(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultHealthPort, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("health: APP_PORT %q is not a port between 1 and 65535", raw)
	}
	return port, nil
}

// loopbackHealthURL is the probe's only address: the loopback, the port, the
// fixed path. No other value enters the URL.
func loopbackHealthURL(port int) string {
	target := url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(port), Path: healthPath}
	return target.String()
}

// healthURL is the address probed for an APP_PORT value.
func healthURL(rawPort string) (string, error) {
	port, err := healthPort(rawPort)
	if err != nil {
		return "", err
	}
	return loopbackHealthURL(port), nil
}

// errUnhealthy is any answer other than 200.
var errUnhealthy = errors.New("health: the server is not healthy")

// probeHealth asks the API on the loopback at port and answers nil for a 200,
// an error for anything else. It takes a port, not an address, so the request
// can only ever reach 127.0.0.1.
func probeHealth(ctx context.Context, port int, timeout time.Duration) error {
	target := loopbackHealthURL(port)
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// gosec's taint analysis (G704) sees APP_PORT reach the URL; only its
	// integer value does, under the fixed loopback host and path.
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil) //nolint:gosec // G704: loopback URL built from an integer port.
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout: timeout,
		// The probe only ever talks to the local API: no proxy, no redirect.
		Transport:     &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request) //nolint:gosec // G704: the loopback request built above.
	if err != nil {
		return fmt.Errorf("health: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s answered %d", errUnhealthy, target, response.StatusCode)
	}
	return nil
}
