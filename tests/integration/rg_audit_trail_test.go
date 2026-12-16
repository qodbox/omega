package integration

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"omega/internal/audit"
)

func rgAuditRows(t *testing.T, s *server, action string) []audit.Log {
	t.Helper()
	var rows []audit.Log
	if err := s.app.DB.Where("action = ?", action).Order("id").Find(&rows).Error; err != nil {
		t.Fatalf("reading audit_logs: %v", err)
	}
	return rows
}

// rgAuditRowsAfter is rgAuditRows limited to the entries written after the
// entry marker (0: all of them).
func rgAuditRowsAfter(t *testing.T, s *server, action string, marker uint64) []audit.Log {
	t.Helper()
	var rows []audit.Log
	if err := s.app.DB.Where("action = ? AND id > ?", action, marker).Order("id").Find(&rows).Error; err != nil {
		t.Fatalf("reading audit_logs: %v", err)
	}
	return rows
}

// rgLastAuditID is the id of the newest audit entry, 0 when there is none.
func rgLastAuditID(t *testing.T, s *server) uint64 {
	t.Helper()
	var last uint64
	if err := s.app.DB.Model(&audit.Log{}).Select("COALESCE(MAX(id), 0)").Scan(&last).Error; err != nil {
		t.Fatalf("reading audit_logs: %v", err)
	}
	return last
}

func rgActor(row audit.Log) string {
	if row.UserID == nil {
		return ""
	}
	return *row.UserID
}

// rgAssertRegistrationAudited signs a member up and checks the creation was
// recorded without the password hash. It returns the member's id.
func rgAssertRegistrationAudited(t *testing.T, s *server) uint {
	t.Helper()
	member := rgUserID(t, s.signUp("audited@rg.test"))
	created := rgAuditRows(t, s, "users.created")
	if len(created) != 1 || created[0].SubjectID != strconv.FormatUint(uint64(member), 10) {
		t.Fatalf("registration not recorded: %+v", created)
	}
	if created[0].Changes == nil || strings.Contains(*created[0].Changes, "$2a$") {
		t.Fatalf("created entry missing or leaks the hash: %v", created[0].Changes)
	}
	return member
}

// rgAssertRESTUpdateAudited renames the member through REST, as themselves,
// and checks the entry's actor, subject and diff.
func rgAssertRESTUpdateAudited(t *testing.T, s *server, member uint, key string) {
	t.Helper()
	if answer := s.patch(fmt.Sprintf("/api/users/%d", member), map[string]any{"name": "Renamed"}); answer.status != http.StatusOK {
		t.Fatalf("patch: %d %s", answer.status, flat(answer.raw))
	}
	updated := rgAuditRows(t, s, "users.updated")
	if len(updated) != 1 {
		t.Fatalf("REST update entries = %+v", updated)
	}
	if rgActor(updated[0]) != key || updated[0].SubjectID != key {
		t.Errorf("REST update actor/subject = %q/%q, want %s", rgActor(updated[0]), updated[0].SubjectID, key)
	}
	if updated[0].Changes == nil || !strings.Contains(*updated[0].Changes, `"Renamed"`) {
		t.Errorf("REST update diff = %v", updated[0].Changes)
	}
}

// rgAssertGraphQLUpdateAudited renames the member through GraphQL, as the
// signed-in admin, and checks exactly one entry names the admin as actor.
func rgAssertGraphQLUpdateAudited(t *testing.T, s *server, member uint, key, adminKey string) {
	t.Helper()
	answer := gql(t, s, fmt.Sprintf(`mutation { update_user(id: "%d", name: "By GraphQL") { id } }`, member))
	if strings.Contains(answer.raw, `"errors"`) {
		t.Fatalf("graphql: %s", flat(answer.raw))
	}
	var graphql []audit.Log
	for _, row := range rgAuditRows(t, s, "users.updated") {
		if row.Changes != nil && strings.Contains(*row.Changes, "By GraphQL") {
			graphql = append(graphql, row)
		}
	}
	if len(graphql) != 1 || rgActor(graphql[0]) != adminKey || graphql[0].SubjectID != key {
		t.Fatalf("GraphQL update entries = %+v, want one by %s on %s", graphql, adminKey, key)
	}
}

// rgAssertDeleteAudited soft-deletes the member through REST, as the admin,
// and checks the entry.
func rgAssertDeleteAudited(t *testing.T, s *server, member uint, key, adminKey string) {
	t.Helper()
	if answer := s.delete(fmt.Sprintf("/api/users/%d", member)); answer.status >= 300 {
		t.Fatalf("delete: %d %s", answer.status, flat(answer.raw))
	}
	deleted := rgAuditRows(t, s, "users.deleted")
	if len(deleted) != 1 || rgActor(deleted[0]) != adminKey || deleted[0].SubjectID != key {
		t.Fatalf("delete entries = %+v", deleted)
	}
}

// rgAssertChangesHoldNoSecret checks no entry's diff carries a password hash
// or the harness password.
func rgAssertChangesHoldNoSecret(t *testing.T, s *server) {
	t.Helper()
	var all []audit.Log
	s.app.DB.Find(&all)
	for _, row := range all {
		if row.Changes != nil && (strings.Contains(*row.Changes, "$2a$") || strings.Contains(*row.Changes, password)) {
			t.Errorf("entry %d stores a secret: %s", row.ID, *row.Changes)
		}
	}
}

// Every write on users is recorded with the signed-in account as the actor,
// whether it comes through REST, GraphQL or a service, and no secret value
// reaches the trail.
func TestRgAuditUserWritesCarryTheActor(t *testing.T) {
	rgOnEveryAuditEngine(t, func(t *testing.T, s *server) {
		member := rgAssertRegistrationAudited(t, s)
		key := strconv.FormatUint(uint64(member), 10)

		// REST, as the member on their own row.
		rgAssertRESTUpdateAudited(t, s, member, key)

		// GraphQL, as an admin on the member's row.
		admin := rgUserID(t, s.signUpAdmin("auditor@rg.test"))
		adminKey := strconv.FormatUint(uint64(admin), 10)
		rgAssertGraphQLUpdateAudited(t, s, member, key, adminKey)

		// REST delete (soft) by the admin.
		rgAssertDeleteAudited(t, s, member, key, adminKey)

		// A password change is recorded as a change, never with its value.
		rgAssertChangesHoldNoSecret(t, s)
	})
}

// rgAttemptLogins tries a wrong password, an unknown address and then the
// right credentials for signin@rg.test.
func rgAttemptLogins(t *testing.T, s *server) {
	t.Helper()
	if answer := s.post("/api/auth/login", map[string]any{"email": "signin@rg.test", "password": "wrong-password-typed"}); answer.status == http.StatusOK {
		t.Fatal("a wrong password signed in")
	}
	if answer := s.post("/api/auth/login", map[string]any{"email": "nobody-here@rg.test", "password": password}); answer.status == http.StatusOK {
		t.Fatal("an unknown address signed in")
	}
	if answer := s.post("/api/auth/login", map[string]any{"email": "signin@rg.test", "password": password}); answer.status != http.StatusOK {
		t.Fatalf("login: %d %s", answer.status, flat(answer.raw))
	}
}

// rgAssertTrailNeverStores checks no entry, in any field or in its diff,
// holds one of leaks.
func rgAssertTrailNeverStores(t *testing.T, s *server, leaks ...string) {
	t.Helper()
	var all []audit.Log
	s.app.DB.Find(&all)
	for _, row := range all {
		blob := fmt.Sprintf("%+v", row)
		if row.Changes != nil {
			blob += *row.Changes
		}
		for _, leak := range leaks {
			if strings.Contains(blob, leak) {
				t.Errorf("entry %d stores %q", row.ID, leak)
			}
		}
	}
}

// Sign-ins are recorded: success with the account as actor, failure with the
// matched account (if any) and never the typed address or password.
func TestRgAuditLoginsAreRecorded(t *testing.T) {
	rgOnEveryAuditEngine(t, func(t *testing.T, s *server) {
		id := rgUserID(t, s.signUp("signin@rg.test"))
		key := strconv.FormatUint(uint64(id), 10)
		// signUp signs the account in once (register opens no session): only
		// the attempts below are under test.
		marker := rgLastAuditID(t, s)

		rgAttemptLogins(t, s)

		failed := rgAuditRowsAfter(t, s, audit.LoginFailed, marker)
		if len(failed) != 2 {
			t.Fatalf("failed logins = %+v", failed)
		}
		if failed[0].SubjectID != key || rgActor(failed[0]) != "" {
			t.Errorf("wrong password entry = %+v, want subject %s and no actor", failed[0], key)
		}
		if failed[1].SubjectID != "" || rgActor(failed[1]) != "" {
			t.Errorf("unknown address entry = %+v, want no subject", failed[1])
		}

		succeeded := rgAuditRowsAfter(t, s, audit.LoginSucceeded, marker)
		if len(succeeded) != 1 || rgActor(succeeded[0]) != key || succeeded[0].SubjectID != key || succeeded[0].IP == "" {
			t.Fatalf("successful logins = %+v", succeeded)
		}

		rgAssertTrailNeverStores(t, s, "nobody-here@rg.test", "wrong-password-typed", password)
	})
}

// The real audit_logs table (migrated, with rows) is published nowhere.
func TestRgAuditTableIsNeverPublished(t *testing.T) {
	rgOnEveryAuditEngine(t, func(t *testing.T, s *server) {
		s.signUpAdmin("audit-admin@rg.test")
		if rows := rgAuditRows(t, s, "users.created"); len(rows) == 0 {
			t.Fatal("no audit row to hide")
		}

		if answer := s.get("/api/audit_logs"); answer.status != http.StatusNotFound {
			t.Errorf("/api/audit_logs: %d", answer.status)
		}
		if answer := gql(t, s, "{ audit_logs { id } }"); !strings.Contains(answer.raw, "Cannot query field") {
			t.Errorf("GraphQL publishes audit_logs: %s", flat(answer.raw))
		}
		spec := s.get("/api/openapi.json")
		if spec.status != http.StatusOK || strings.Contains(spec.raw, "audit_log") {
			t.Errorf("OpenAPI documents audit_logs (status %d)", spec.status)
		}
	})
}

// rgNoTokenIn fails when an audit row stores any of the given tokens, or any
// part of a JWT (its payload names the token id and the login family).
func rgNoTokenIn(t *testing.T, s *server, tokens ...string) {
	t.Helper()
	var all []audit.Log
	if err := s.app.DB.Find(&all).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range all {
		blob := fmt.Sprintf("%+v", row)
		if row.Changes != nil {
			blob += *row.Changes
		}
		for _, token := range tokens {
			for _, part := range strings.Split(token, ".") {
				if len(part) >= 16 && strings.Contains(blob, part) {
					t.Errorf("entry %d (%s) stores part of a token", row.ID, row.Action)
				}
			}
		}
	}
}

func rgOneEntry(t *testing.T, s *server, action, actor, subject string) audit.Log {
	t.Helper()
	rows := rgAuditRows(t, s, action)
	if len(rows) != 1 {
		t.Fatalf("%s entries = %+v, want one", action, rows)
	}
	if rgActor(rows[0]) != actor || rows[0].SubjectID != subject || rows[0].SubjectType != "users" {
		t.Errorf("%s entry = actor %q subject %s/%s, want actor %q subject users/%s",
			action, rgActor(rows[0]), rows[0].SubjectType, rows[0].SubjectID, actor, subject)
	}
	if rows[0].IP == "" {
		t.Errorf("%s entry has no IP address", action)
	}
	return rows[0]
}

// Signing out one login, signing out everywhere and changing the password
// are recorded with the account and the address, never a token.
func TestRgAuditSessionEventsAreRecorded(t *testing.T) {
	rgOnEveryAuditEngine(t, func(t *testing.T, s *server) {
		first := s.signUp("sessions@rg.test")
		key := strconv.FormatUint(uint64(rgUserID(t, first)), 10)
		refresh, _ := first.tokens()["refresh_token"].(string)

		// A forged token signs nothing out and records nothing.
		if answer := s.post("/api/auth/logout", map[string]any{"refresh_token": "not.a.token"}); answer.status >= 500 {
			t.Fatalf("logout with a forged token: %d", answer.status)
		}
		if rows := rgAuditRows(t, s, audit.Logout); len(rows) != 0 {
			t.Fatalf("a forged token was recorded as a logout: %+v", rows)
		}

		if answer := s.post("/api/auth/logout", map[string]any{"refresh_token": refresh}); answer.status != http.StatusNoContent {
			t.Fatalf("logout: %d %s", answer.status, flat(answer.raw))
		}
		rgOneEntry(t, s, audit.Logout, key, key)

		second := s.post("/api/auth/login", map[string]any{"email": "sessions@rg.test", "password": password})
		if second.status != http.StatusOK {
			t.Fatalf("login: %d %s", second.status, flat(second.raw))
		}
		s.token, _ = second.tokens()["access_token"].(string)
		newPassword := "a-brand-new-passphrase-42"
		changed := s.post("/api/auth/password", map[string]any{"current_password": password, "new_password": newPassword})
		if changed.status != http.StatusOK {
			t.Fatalf("password: %d %s", changed.status, flat(changed.raw))
		}
		entry := rgOneEntry(t, s, audit.PasswordChanged, key, key)
		if entry.Changes == nil || !strings.Contains(*entry.Changes, "sessions_revoked") {
			t.Errorf("password change entry = %v", entry.Changes)
		}
		// The change of password signs the other sessions out, inside the
		// same entry: it is not also counted as a sign out everywhere.
		if rows := rgAuditRows(t, s, audit.LogoutAll); len(rows) != 0 {
			t.Errorf("password change recorded as logout_all too: %+v", rows)
		}

		s.token, _ = changed.tokens()["access_token"].(string)
		if answer := s.post("/api/auth/logout-all", nil); answer.status != http.StatusNoContent {
			t.Fatalf("logout-all: %d %s", answer.status, flat(answer.raw))
		}
		rgOneEntry(t, s, audit.LogoutAll, key, key)

		rgNoTokenIn(t, s, refresh, second.tokens()["refresh_token"].(string), changed.tokens()["refresh_token"].(string))
		var all []audit.Log
		s.app.DB.Find(&all)
		for _, row := range all {
			if row.Changes != nil && strings.Contains(*row.Changes, newPassword) {
				t.Errorf("entry %d stores the new password", row.ID)
			}
		}
	})
}

// A rotated refresh token played again revokes its login family; the trail
// names the account and the replaying address, with no actor (the thief or
// the owner, there is no telling) and no token.
func TestRgAuditRefreshReuseIsRecorded(t *testing.T) {
	rgOnEveryAuditEngine(t, func(t *testing.T, s *server) {
		signed := s.signUp("replay@rg.test")
		key := strconv.FormatUint(uint64(rgUserID(t, signed)), 10)
		stolen, _ := signed.tokens()["refresh_token"].(string)

		rotated := s.post("/api/auth/refresh", map[string]any{"refresh_token": stolen})
		if rotated.status != http.StatusOK {
			t.Fatalf("refresh: %d %s", rotated.status, flat(rotated.raw))
		}
		if rows := rgAuditRows(t, s, audit.RefreshReused); len(rows) != 0 {
			t.Fatalf("a normal rotation was recorded as a reuse: %+v", rows)
		}

		if replay := s.post("/api/auth/refresh", map[string]any{"refresh_token": stolen}); replay.status != http.StatusUnauthorized {
			t.Fatalf("replay: %d %s", replay.status, flat(replay.raw))
		}
		rgOneEntry(t, s, audit.RefreshReused, "", key)

		// The family is gone: the token handed out by the rotation is dead.
		next, _ := rotated.tokens()["refresh_token"].(string)
		if answer := s.post("/api/auth/refresh", map[string]any{"refresh_token": next}); answer.status != http.StatusUnauthorized {
			t.Errorf("the family survived the reuse: %d", answer.status)
		}
		rgNoTokenIn(t, s, stolen, next)
	})
}

// A role change by an administrator goes through the users callbacks, from
// REST and from GraphQL, with the administrator as the actor; a member cannot
// promote themself, and the refused attempt changes nothing.
func TestRgAuditRoleChangesAreRecorded(t *testing.T) {
	rgOnEveryAuditEngine(t, func(t *testing.T, s *server) {
		member := rgUserID(t, s.signUp("promoted@rg.test"))
		key := strconv.FormatUint(uint64(member), 10)

		s.patch(fmt.Sprintf("/api/users/%d", member), map[string]any{"role": "admin"})
		var role string
		s.app.DB.Table("users").Where("id = ?", member).Select("role").Scan(&role)
		if role != "user" {
			t.Fatalf("a member promoted themself: role = %q", role)
		}

		admin := rgUserID(t, s.signUpAdmin("promoter@rg.test"))
		adminKey := strconv.FormatUint(uint64(admin), 10)
		if answer := s.patch(fmt.Sprintf("/api/users/%d", member), map[string]any{"role": "admin"}); answer.status != http.StatusOK {
			t.Fatalf("REST promotion: %d %s", answer.status, flat(answer.raw))
		}
		answer := gql(t, s, fmt.Sprintf(`mutation { update_user(id: "%d", role: "user") { id } }`, member))
		if strings.Contains(answer.raw, `"errors"`) {
			t.Fatalf("GraphQL demotion: %s", flat(answer.raw))
		}

		var roles []audit.Log
		for _, row := range rgAuditRows(t, s, "users.updated") {
			if row.SubjectID == key && row.Changes != nil && strings.Contains(*row.Changes, `"role"`) {
				roles = append(roles, row)
			}
		}
		if len(roles) != 2 {
			t.Fatalf("role change entries = %+v, want the REST promotion and the GraphQL demotion", roles)
		}
		for i, want := range []string{`"to":"admin"`, `"to":"user"`} {
			if rgActor(roles[i]) != adminKey || !strings.Contains(*roles[i].Changes, want) || roles[i].IP == "" {
				t.Errorf("role entry %d = actor %q ip %q changes %s, want actor %s and %s",
					i, rgActor(roles[i]), roles[i].IP, *roles[i].Changes, adminKey, want)
			}
		}
	})
}
