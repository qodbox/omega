package kernel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
)

// The probe found no Content-Security-Policy on the root of the API process:
// the closed policy was only set under /api and /graphql.
func TestEveryAnswerCarriesTheBrowserHardeningHeaders(t *testing.T) {
	server := fiber.New()
	server.Use(securityHeaders(covConfig(t, "env: production\n")))
	server.Get("/api/items", func(c fiber.Ctx) error { return c.JSON(fiber.Map{"ok": true}) })
	server.Get("/console", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderContentSecurityPolicy, "default-src 'self'")
		c.Type("html", "utf-8")
		return c.SendString("<p>console</p>")
	})
	server.Get("/page", func(c fiber.Ctx) error {
		c.Type("html", "utf-8")
		return c.SendString(`<script src="/app.js"></script><script>boot()</script>`)
	})
	server.Get("/app.js", func(c fiber.Ctx) error {
		c.Type("js")
		return c.SendString("boot()")
	})
	server.Get("/api/raw.js", func(c fiber.Ctx) error {
		c.Type("js")
		return c.SendString("x()")
	})

	get := func(path string) http.Header {
		_, header := fiberAnswer(t, server, httptest.NewRequest(http.MethodGet, path, nil))
		return header
	}

	for _, path := range []string{"/", "/api/items", "/no-such-route", "/api/no-such-route"} {
		header := get(path)
		want := map[string]string{
			"Content-Security-Policy": APICSP,
			"X-Content-Type-Options":  "nosniff",
			"X-Frame-Options":         "DENY",
			"Referrer-Policy":         "strict-origin-when-cross-origin",
		}
		for name, value := range want {
			if got := header.Get(name); got != value {
				t.Errorf("%s %s = %q, want %q", path, name, got, value)
			}
		}
	}

	if got := get("/console").Get("Content-Security-Policy"); got != "default-src 'self'" {
		t.Errorf("a page's own policy was replaced: %q", got)
	}

	page := get("/page").Get("Content-Security-Policy")
	if !strings.Contains(page, "script-src 'self' 'sha256-") || !strings.Contains(page, "frame-ancestors 'none'") {
		t.Errorf("an HTML page got %q, want PageCSP with its inline script pinned", page)
	}
	if strings.Count(page, "'sha256-") != 1 {
		t.Errorf("the external script was pinned too: %q", page)
	}

	if got := get("/app.js").Get("Content-Security-Policy"); got != "" {
		t.Errorf("a script outside the API carries a policy: %q", got)
	}
	if got := get("/api/raw.js").Get("Content-Security-Policy"); got != APICSP {
		t.Errorf("an API answer lost the closed policy: %q", got)
	}
}

// fiberAnswer runs one request through app and returns its status and
// headers, with the body closed.
func fiberAnswer(t *testing.T, app *fiber.App, request *http.Request) (int, http.Header) {
	t.Helper()
	result, err := app.Test(request, fiber.TestConfig{Timeout: 0, FailOnTimeout: false})
	if err != nil {
		t.Fatal(err)
	}
	_ = result.Body.Close()
	return result.StatusCode, result.Header
}
