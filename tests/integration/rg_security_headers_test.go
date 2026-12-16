package integration

import (
	"strings"
	"testing"
)

// The release probe found no Content-Security-Policy on the root of a
// running API. Every answer of the real application, matched or not, carries
// the closed policy; the consoles keep their own.
func TestEveryAnswerOfTheAppCarriesACSP(t *testing.T) {
	s := boot(t)

	const closed = "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	for _, path := range []string{"/", "/favicon.ico", "/api/health", "/api/no-such-route"} {
		answer := s.get(path)
		if got := answer.header.Get("Content-Security-Policy"); got != closed {
			t.Errorf("GET %s: Content-Security-Policy = %q, want %q", path, got, closed)
		}
		if got := answer.header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("GET %s: X-Content-Type-Options = %q", path, got)
		}
		if got := answer.header.Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("GET %s: X-Frame-Options = %q", path, got)
		}
		if got := answer.header.Get("Referrer-Policy"); got == "" {
			t.Errorf("GET %s: no Referrer-Policy", path)
		}
	}

	docs := s.get("/api/docs")
	if docs.status == 200 {
		policy := docs.header.Get("Content-Security-Policy")
		if !strings.Contains(policy, "script-src 'self'") || !strings.Contains(policy, "frame-ancestors 'none'") {
			t.Errorf("the Swagger UI policy = %q", policy)
		}
	}
}
