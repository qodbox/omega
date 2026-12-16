package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// readTestFile reads a file a test wrote under its temporary directory,
// through an os.Root on that file's own directory.
func readTestFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.ReadFile(filepath.Base(path))
}

func TestStepCommandRefusesAnUnknownProgram(t *testing.T) {
	for _, step := range [][]string{
		nil,
		{},
		{"sh", "-c", "echo pwned"},
		{"/usr/bin/bun", "install"},
		{"bun ", "install"},
		{"git", "init"},
	} {
		if _, err := stepCommand(step); !errors.Is(err, errNotRunnable) {
			t.Errorf("stepCommand(%q) = %v, want errNotRunnable", step, err)
		}
	}

	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	err := runIn(dir, []string{"touch", marker})
	if !errors.Is(err, errNotRunnable) {
		t.Fatalf("runIn(touch) = %v, want errNotRunnable", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("runIn started a program outside the allow-list")
	}
}

func TestStepCommandAcceptsEveryPackageManagerStep(t *testing.T) {
	programs := []string{"npx"} // adjust's fallback for classic yarn
	for _, candidate := range managers {
		programs = append(programs, candidate.install[0], candidate.dlx[0], candidate.run[0])
	}
	for _, program := range programs {
		command, err := stepCommand([]string{program, "--version"})
		if err != nil {
			t.Errorf("stepCommand(%s) = %v", program, err)
			continue
		}
		if filepath.Base(command.Path) != program && command.Args[0] != program {
			t.Errorf("stepCommand(%s) built %q", program, command.Args)
		}
		if len(command.Args) != 2 || command.Args[1] != "--version" {
			t.Errorf("stepCommand(%s) args = %q", program, command.Args)
		}
	}
}

func TestPprofServerKeepsToItsOwnMuxAndTimeouts(t *testing.T) {
	server := pprofServer(pprofAddr)

	if host, _, found := strings.Cut(server.Addr, ":"); !found || host != "127.0.0.1" {
		t.Errorf("pprof listens on %q, want loopback", server.Addr)
	}
	if server.Handler == nil || server.Handler == http.DefaultServeMux {
		t.Fatal("pprof must not serve http.DefaultServeMux")
	}
	if server.ReadHeaderTimeout <= 0 || server.ReadTimeout <= 0 || server.WriteTimeout <= 0 || server.IdleTimeout <= 0 {
		t.Errorf("timeouts = %v %v %v %v, want all set",
			server.ReadHeaderTimeout, server.ReadTimeout, server.WriteTimeout, server.IdleTimeout)
	}
	// The default 30 s profile must fit in the write timeout.
	if server.WriteTimeout <= 30*time.Second {
		t.Errorf("WriteTimeout %v cuts a 30 s profile", server.WriteTimeout)
	}

	recorder := httptest.NewRecorder()
	server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil))
	if recorder.Code != http.StatusOK {
		t.Errorf("/debug/pprof/ = %d", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
	if recorder.Code != http.StatusNotFound {
		t.Errorf("/ = %d, want 404 (nothing else on the profiler mux)", recorder.Code)
	}
}

func TestBuildArgsRefusesAFlagForAnOutput(t *testing.T) {
	for _, output := range []string{"", "  ", "-toolexec=/tmp/evil", "-o"} {
		if _, err := buildArgs(output, nil); err == nil {
			t.Errorf("buildArgs(%q) accepted", output)
		}
	}
	if _, err := buildArgs("bin/app", []string{"sqlite", "oracle"}); err == nil {
		t.Error("an unknown driver was accepted")
	}

	got, err := buildArgs("bin/app", []string{"SQLite"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"build", "-trimpath", "-ldflags", "-s -w", "-tags", "nopostgres,nomysql", "-o", "bin/app", "./cmd/omega"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("buildArgs = %q, want %q", got, want)
	}
}

func TestCopyTreeRefusesALinkOutOfTheSource(t *testing.T) {
	base := t.TempDir()
	source := filepath.Join(base, "source")
	outside := filepath.Join(base, "outside")
	for _, dir := range []string{source, outside} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte("private key material"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "go.mod"), []byte("module omega\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(source, "leak.md")); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}

	target := filepath.Join(base, "target")
	if err := copyTree(source, target, false); err == nil {
		t.Fatal("copyTree followed a link out of the source")
	}
	if raw, err := readTestFile(filepath.Join(target, "leak.md")); err == nil {
		t.Fatalf("the file outside the source was copied: %q", raw)
	}
}

func TestCheckModuleRefusesWhatWouldBreakTheSources(t *testing.T) {
	for _, module := range []string{"", "my app", `evil"/x`, "../x", "a//b", "/abs", "-flag", "a\nb", "x/./y"} {
		if err := checkModule(module); err == nil {
			t.Errorf("checkModule(%q) accepted", module)
		}
	}
	for _, module := range []string{"shop", "github.com/acme/shop", "example.com/a-b_c.d~e/v2"} {
		if err := checkModule(module); err != nil {
			t.Errorf("checkModule(%q) = %v", module, err)
		}
	}
}

func TestCheckNameKeepsGeneratorInputsToIdentifiers(t *testing.T) {
	for _, name := range []string{"", "../evil", "a/b", `a"b`, "1post", "post{}", "_x", "a\\b", "Post\n"} {
		if err := checkName(name); err == nil {
			t.Errorf("checkName(%q) accepted", name)
		}
	}
	for _, name := range []string{"Post", "BlogPost", "post_comment", "user-profile", "add.index", "add users table", "v2Order"} {
		if err := checkName(name); err != nil {
			t.Errorf("checkName(%q) = %v", name, err)
		}
	}
}

func TestMakeRefusesANameThatWouldLeaveTheProject(t *testing.T) {
	dir := t.TempDir()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })

	for _, command := range makeCommands() {
		if !strings.HasPrefix(command.Use, "make:model ") && !strings.HasPrefix(command.Use, "make:migration ") {
			continue
		}
		command.SetArgs([]string{"../../escape"})
		command.SilenceErrors, command.SilenceUsage = true, true
		if err := command.Execute(); err == nil {
			t.Errorf("%s accepted ../../escape", command.Use)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("a refused name still wrote %d entries", len(entries))
	}
}

func TestMetricsHandlerAnswersInertPlainText(t *testing.T) {
	handler := metricsHandler(func() string { return `omega_jobs{queue="<script>alert(1)</script>"} 1` + "\n" }, "")

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	header := recorder.Header()
	if !strings.HasPrefix(header.Get("Content-Type"), "text/plain") {
		t.Errorf("Content-Type = %q", header.Get("Content-Type"))
	}
	if header.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("the metrics answer may be sniffed into HTML")
	}
	if !strings.Contains(header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("CSP = %q", header.Get("Content-Security-Policy"))
	}
	if !strings.Contains(recorder.Body.String(), "omega_jobs") {
		t.Errorf("body = %q", recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics = %d, want 405", recorder.Code)
	}
}

func healthServer(t *testing.T, handler http.HandlerFunc) int {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func TestHealthProbeExitsOnTheStatus(t *testing.T) {
	var asked string
	healthy := healthServer(t, func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path
		_, _ = io.WriteString(w, `{"database":"ok","status":"ok"}`)
	})
	degraded := healthServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	redirecting := healthServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
	})
	slow := healthServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})

	accepted := healthServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	probe := func(port int) error {
		return probeHealth(context.Background(), port, 300*time.Millisecond)
	}

	if err := probe(healthy); err != nil {
		t.Errorf("healthy = %v", err)
	}
	if asked != healthPath {
		t.Errorf("probed %q, want %s", asked, healthPath)
	}
	for name, port := range map[string]int{"503": degraded, "204": accepted, "302": redirecting} {
		if err := probe(port); !errors.Is(err, errUnhealthy) {
			t.Errorf("%s = %v, want errUnhealthy (only a 200 passes, redirects are not followed)", name, err)
		}
	}
	started := time.Now()
	if err := probe(slow); err == nil {
		t.Error("a server that does not answer was healthy")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Errorf("the probe waited %v", elapsed)
	}

	// The command end to end, as the HEALTHCHECK runs it: APP_PORT only.
	run := func(port string) error {
		t.Setenv("APP_PORT", port)
		command := healthCmd()
		command.SetArgs([]string{})
		command.SilenceErrors, command.SilenceUsage = true, true
		return command.Execute()
	}
	if err := run(strconv.Itoa(healthy)); err != nil {
		t.Errorf("omega health = %v", err)
	}
	if err := run(strconv.Itoa(degraded)); err == nil {
		t.Error("omega health passed on a 503")
	}
	if err := run("not-a-port"); err == nil {
		t.Error("omega health accepted an invalid APP_PORT")
	}
}

func TestHealthProbeFailsWhenNothingListens(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	parsed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	port, err := healthPort(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	if err := probeHealth(context.Background(), port, time.Second); err == nil {
		t.Fatal("an unreachable server was healthy")
	}
}

func TestHealthURLStaysOnTheLoopback(t *testing.T) {
	for raw, want := range map[string]string{
		"":       "http://127.0.0.1:3000/api/health",
		"3000":   "http://127.0.0.1:3000/api/health",
		" 8080 ": "http://127.0.0.1:8080/api/health",
		"65535":  "http://127.0.0.1:65535/api/health",
	} {
		if got, err := healthURL(raw); err != nil || got != want {
			t.Errorf("healthURL(%q) = %q, %v, want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"0", "-1", "65536", "3000@evil.example", "evil.example:80", "3000/x", "1e3", "0x50"} {
		if got, err := healthURL(raw); err == nil {
			t.Errorf("healthURL(%q) = %q, want an error", raw, got)
		}
	}
}
