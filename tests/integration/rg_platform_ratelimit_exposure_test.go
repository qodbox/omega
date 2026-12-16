package integration

import (
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"
)

// The shared rate limit counters (internal/ratelimit, migration
// 20261216000002_create_rate_limits_table) hold client addresses and hit
// counts, and audit_logs holds who did what: discovery must never publish
// either, on REST, GraphQL or OpenAPI, even with rows in them.
func TestRateLimitAndAuditTablesAreNotExposed(t *testing.T) {
	s := rgBoot(t, nil, func(db *gorm.DB) {
		for _, statement := range []string{
			`INSERT INTO rate_limits (bucket, hits, expires_at) VALUES ('ip:203.0.113.7', 3, 9999999999999)`,
			`CREATE TABLE IF NOT EXISTS audit_logs (id INTEGER PRIMARY KEY, user_id INTEGER, action TEXT, created_at DATETIME)`,
			`INSERT INTO audit_logs (user_id, action, created_at) VALUES (1, 'probe', CURRENT_TIMESTAMP)`,
			`CREATE TABLE gadgets (id INTEGER PRIMARY KEY, name TEXT)`,
		} {
			if err := db.Exec(statement).Error; err != nil {
				t.Fatalf("preparing %q: %v", statement, err)
			}
		}
	})
	s.signUpAdmin("rates@integration.test")

	spec := s.get("/api/openapi.json")
	if spec.status != http.StatusOK {
		t.Fatalf("openapi: %d", spec.status)
	}
	for _, table := range []string{"rate_limits", "audit_logs"} {
		if answer := s.get("/api/" + table); answer.status != http.StatusNotFound {
			t.Errorf("/api/%s is exposed: status = %d, want 404 — %s", table, answer.status, truncate(answer.raw))
		}
		if answer := s.post("/api/"+table, map[string]any{"bucket": "ip:1", "hits": 0}); answer.status != http.StatusNotFound {
			t.Errorf("POST /api/%s: status = %d, want 404", table, answer.status)
		}
		if answer := gql(t, s, "{ "+table+" { id } }"); !strings.Contains(answer.raw, "Cannot query field") {
			t.Errorf("GraphQL publishes %s: %s", table, flat(answer.raw))
		}
		if strings.Contains(spec.raw, `"/`+table+`"`) {
			t.Errorf("OpenAPI documents /%s", table)
		}
	}

	// A table that is not internal is published, so the checks above mean
	// something.
	if answer := s.get("/api/gadgets"); answer.status != http.StatusOK {
		t.Fatalf("gadgets was not discovered: %d %s", answer.status, flat(answer.raw))
	}
}
