package kernel

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"

	"omega/internal/auth"
)

func TestRedactURLHidesCredentialsInTheQuery(t *testing.T) {
	cases := []struct{ query, want string }{
		{"token=abc&page=2", "token=REDACTED&page=2"},
		{"access_token=abc", "access_token=REDACTED"},
		{"code=oauth-code&state=xyz", "code=REDACTED&state=REDACTED"},
		{"password=hunter2&email=a%40b.c", "password=REDACTED&email=a%40b.c"},
		{"reset_token=r&api_key=k&webhook_secret=s&url_signature=g", "reset_token=REDACTED&api_key=REDACTED&webhook_secret=REDACTED&url_signature=REDACTED"},
		{"TOKEN=abc", "TOKEN=REDACTED"},
		{"%74oken=abc", "%74oken=REDACTED"},
		{"X-Amz-Signature=deadbeef&X-Amz-Credential=id", "X-Amz-Signature=REDACTED&X-Amz-Credential=REDACTED"},
		{"token", "token"},
		{"sort=-created_at&page=1", "sort=-created_at&page=1"},
		{"redirect=%2Fcallback%3Ftoken%3Dabc%26tab%3D1", "redirect=%2Fcallback%3Ftoken%3DREDACTED%26tab%3D1"},
		{"next=%2Faccount", "next=%2Faccount"},
		{"next=%zz", "next=REDACTED"},
	}
	for _, tc := range cases {
		if got := RedactURL("/api/stream", tc.query); got != "/api/stream?"+tc.want {
			t.Errorf("RedactURL(%q) = %q, want %q", tc.query, got, "/api/stream?"+tc.want)
		}
	}
	if got := RedactURL("/api/x", ""); got != "/api/x" {
		t.Errorf("no query: %q", got)
	}
}

func TestRequestLoggerRedactsTheQueryAndNamesTheUser(t *testing.T) {
	var out bytes.Buffer
	log := zerolog.New(&out)

	app := fiber.New()
	app.Use(RequestLogger(log, false))
	app.Use(func(c fiber.Ctx) error {
		if c.Get("X-Test-User") != "" {
			claims := auth.Claims{Kind: "access"}
			claims.Subject = c.Get("X-Test-User")
			c.Locals(auth.LocalsClaims, claims)
		}
		return c.Next()
	})
	app.Get("/api/stream", func(c fiber.Ctx) error { return c.SendString("ok") })

	request := httptest.NewRequest("GET", "/api/stream?token=leaked-jwt&channels=a", nil)
	request.Header.Set("X-Test-User", "42")
	send(t, app, request)
	line := out.String()
	if strings.Contains(line, "leaked-jwt") {
		t.Fatalf("the token reached the log: %s", line)
	}
	for _, want := range []string{`"path":"/api/stream?token=REDACTED&channels=a"`, `"user_id":"42"`} {
		if !strings.Contains(line, want) {
			t.Errorf("log line misses %s: %s", want, line)
		}
	}

	out.Reset()
	send(t, app, httptest.NewRequest("GET", "/api/stream?code=c0de", nil))
	if line := out.String(); strings.Contains(line, "c0de") || !strings.Contains(line, `"user_id":""`) {
		t.Errorf("visitor line: %s", line)
	}
}

func TestPrettyRequestLineRedactsTheQuery(t *testing.T) {
	var out bytes.Buffer
	app := fiber.New()
	app.Use(RequestLogger(zerolog.New(&out), true))
	app.Get("/x", func(c fiber.Ctx) error { return c.SendString("ok") })
	send(t, app, httptest.NewRequest("GET", "/x?password=hunter2", nil))
	if strings.Contains(out.String(), "hunter2") {
		t.Fatalf("the password reached the pretty log: %s", out.String())
	}
}

func send(t *testing.T, app *fiber.App, request *http.Request) {
	t.Helper()
	answer, err := app.Test(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = answer.Body.Close()
}
