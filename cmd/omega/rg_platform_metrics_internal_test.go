package main

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoopbackAddrTellsLocalFromNetworkAddresses(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:9090": true,
		"127.1.2.3:9090": true,
		"[::1]:9090":     true,
		"localhost:9090": true,
		":9090":          false,
		"0.0.0.0:9090":   false,
		"[::]:9090":      false,
		"10.0.0.5:9090":  false,
		"worker:9090":    false,
		"not-an-address": false,
	} {
		if got := loopbackAddr(addr); got != want {
			t.Errorf("loopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestMetricsHandlerAsksForTheBearerToken(t *testing.T) {
	handler := metricsHandler(func() string { return "omega_up 1\n" }, "scrape-secret")

	for name, header := range map[string]string{
		"missing":   "",
		"wrong":     "Bearer not-the-secret",
		"prefix":    "Bearer scrape-secret-and-more",
		"no scheme": "scrape-secret",
		"basic":     "Basic scrape-secret",
	} {
		request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if header != "" {
			request.Header.Set("Authorization", header)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Errorf("%s token: status %d, want 401", name, recorder.Code)
		}
		if strings.Contains(recorder.Body.String(), "omega_up") {
			t.Errorf("%s token: the metrics leaked", name)
		}
	}

	for _, header := range []string{"Bearer scrape-secret", "bearer  scrape-secret "} {
		request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		request.Header.Set("Authorization", header)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "omega_up 1") {
			t.Errorf("%q: status %d, body %q", header, recorder.Code, recorder.Body.String())
		}
	}
}

func TestWorkerMetricsRefuseANetworkAddressWithoutToken(t *testing.T) {
	insideProject(t)
	t.Setenv("APP_ENV", "testing")
	t.Setenv("METRICS_TOKEN", "")

	app, err := bootWorker()
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(app)

	for _, addr := range []string{":0", "0.0.0.0:0"} {
		stop, err := serveMetrics(addr, app)
		if !errors.Is(err, errOpenMetrics) {
			if stop != nil {
				stop()
			}
			t.Errorf("serveMetrics(%q) without token: err = %v, want errOpenMetrics", addr, err)
		}
	}

	stop, err := serveMetrics("127.0.0.1:0", app)
	if err != nil {
		t.Fatalf("a loopback endpoint without token is allowed: %v", err)
	}
	stop()
}

func TestWorkerMetricsServeOnlyTheTokenHolder(t *testing.T) {
	insideProject(t)
	t.Setenv("APP_ENV", "testing")
	t.Setenv("METRICS_TOKEN", "worker-scrape-secret")

	app, err := bootWorker()
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(app)

	addr := freeLoopbackAddr(t)
	stop, err := serveMetrics(addr, app)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	client := &http.Client{Timeout: 2 * time.Second}
	get := func(token string) (int, string) {
		request, err := http.NewRequest(http.MethodGet, "http://"+addr+"/metrics", nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}

	if status, body := get(""); status != http.StatusUnauthorized || strings.Contains(body, "omega_") {
		t.Errorf("without token: %d %q", status, body)
	}
	if status, body := get("worker-scrape-secret"); status != http.StatusOK || !strings.Contains(body, "omega_uptime_seconds") {
		t.Errorf("with token: %d %q", status, body)
	}
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return addr
}
