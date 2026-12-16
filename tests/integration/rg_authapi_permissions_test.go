package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"gorm.io/gorm"

	"omega"
	"omega/internal/database"
	"omega/routes"
)

// The permission matrix of docs/security/permissions.md, checked on the
// denials that matter: anonymous writes, one member reaching another's row
// through REST and GraphQL, the tables discovery must never publish and the
// columns it must never serve.

// rgBoot boots like bootWith, with prepare run on the migrated database
// before the routes (and so the schema discovery) are built.
func rgBoot(t *testing.T, env map[string]string, prepare func(db *gorm.DB)) *server {
	t.Helper()

	root, found := projectRoot()
	if !found {
		t.Skip("no project root found")
	}
	if err := os.Chdir(root); err != nil {
		t.Fatalf("chdir: %v", err)
	}

	t.Setenv("DB_SQLITE_PATH", filepath.Join(t.TempDir(), "test.db"))
	t.Setenv("AUTH_SECRET", "an-integration-secret-long-enough-to-sign")
	t.Setenv("APP_ENV", "testing")
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("RATELIMIT_MAX", "0")
	for name, value := range env {
		t.Setenv(name, value)
	}

	app, err := omega.Boot()
	if err != nil {
		t.Fatalf("boot: %v", err)
	}
	if err := database.Up(app.DB); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if prepare != nil {
		prepare(app.DB)
	}
	if err := routes.RegisterAPI(app); err != nil {
		t.Fatalf("routes: %v", err)
	}
	t.Cleanup(func() { _ = app.Shutdown() })
	return &server{app: app, t: t}
}

// sensitiveTables adds the tables the matrix talks about: one with secrets in
// its columns, one owned by a user, and an application's own billing table.
func sensitiveTables(t *testing.T) func(db *gorm.DB) {
	return func(db *gorm.DB) {
		for _, statement := range []string{
			`CREATE TABLE widgets (id INTEGER PRIMARY KEY, name TEXT, password TEXT, secret TEXT,
				token TEXT, password_hash TEXT, api_key TEXT, refresh_token TEXT, owner_email TEXT)`,
			`INSERT INTO widgets (name, password, secret, token, password_hash, api_key, refresh_token, owner_email)
				VALUES ('gear', 'pw-leak', 'secret-leak', 'token-leak', 'hash-leak', 'key-leak', 'refresh-leak', 'mail-leak@x.test')`,
			`CREATE TABLE notes (id INTEGER PRIMARY KEY, user_id INTEGER, body TEXT)`,
			`CREATE TABLE billing_invoices (id INTEGER PRIMARY KEY, user_id INTEGER, amount INTEGER)`,
		} {
			if err := db.Exec(statement).Error; err != nil {
				t.Fatalf("preparing %q: %v", statement, err)
			}
		}
	}
}

func rgUserID(t *testing.T, r response) uint {
	t.Helper()
	data := r.data()
	id, ok := data["id"].(float64)
	if !ok || id == 0 {
		t.Fatalf("no user id in %s", r.raw)
	}
	return uint(id)
}

func TestRGAnonymousIsRefusedEverywhereButThePublicRoutes(t *testing.T) {
	s := boot(t)
	owner := s.signUp("owner@rg.test")
	id := rgUserID(t, owner)
	s.token = ""

	for _, call := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/users", nil},
		{http.MethodGet, fmt.Sprintf("/api/users/%d", id), nil},
		{http.MethodPost, "/api/users", map[string]any{"name": "x", "email": "x@rg.test"}},
		{http.MethodPatch, fmt.Sprintf("/api/users/%d", id), map[string]any{"name": "pwned"}},
		{http.MethodDelete, fmt.Sprintf("/api/users/%d", id), nil},
		{http.MethodGet, "/api/auth/me", nil},
		{http.MethodPost, "/api/auth/logout-all", nil},
		{http.MethodPost, "/api/auth/password", map[string]any{"current_password": "a", "new_password": "b"}},
		{http.MethodPut, "/api/settings/currency", map[string]any{"currency": "USD"}},
		{http.MethodGet, "/api/events", nil},
		{http.MethodGet, "/api/ws", nil},
	} {
		answer := s.do(call.method, call.path, call.body)
		if answer.status != http.StatusUnauthorized {
			t.Errorf("anonymous %s %s = %d, want 401 — %s", call.method, call.path, answer.status, flat(answer.raw))
		}
	}

	for _, query := range []string{
		"{ users { id } }",
		fmt.Sprintf(`mutation { update_user(id: "%d", name: "pwned") { id } }`, id),
		fmt.Sprintf(`mutation { delete_user(id: "%d") }`, id),
		`mutation { create_user(name: "x", email: "x@rg.test") { id } }`,
	} {
		answer := gql(t, s, query)
		if answer.status != http.StatusUnauthorized {
			t.Errorf("anonymous GraphQL %q = %d, want 401 — %s", query, answer.status, flat(answer.raw))
		}
	}

	var name string
	s.app.DB.Table("users").Where("id = ?", id).Select("name").Scan(&name)
	if name == "pwned" {
		t.Fatal("an anonymous write reached the database")
	}

	// What is public on purpose answers without a token.
	for _, path := range []string{"/api/health", "/api/currencies", "/api/auth/providers", "/api/auth/csrf"} {
		if answer := s.get(path); answer.status >= 400 {
			t.Errorf("public %s = %d", path, answer.status)
		}
	}
}

// rgAssertRESTKeepsAliceOut checks, signed in as Bob, that Alice's row is out
// of reach of every REST verb, of the list and of its filters and sort.
func rgAssertRESTKeepsAliceOut(t *testing.T, s *server, alice uint) {
	t.Helper()
	// REST: the row is out of scope, so it does not exist for Bob.
	if answer := s.get(fmt.Sprintf("/api/users/%d", alice)); answer.status != http.StatusNotFound {
		t.Errorf("Bob reads Alice: %d %s", answer.status, flat(answer.raw))
	}
	if answer := s.patch(fmt.Sprintf("/api/users/%d", alice), map[string]any{"name": "owned"}); answer.status != http.StatusNotFound {
		t.Errorf("Bob updates Alice: %d %s", answer.status, flat(answer.raw))
	}
	if answer := s.delete(fmt.Sprintf("/api/users/%d", alice)); answer.status != http.StatusNotFound && answer.status != http.StatusForbidden {
		t.Errorf("Bob deletes Alice: %d %s", answer.status, flat(answer.raw))
	}
	list := s.get("/api/users?per_page=200")
	if len(list.list()) != 1 || strings.Contains(list.raw, "alice@rg.test") {
		t.Errorf("Bob's list leaks other accounts: %s", flat(list.raw))
	}
	// Filters and sort stay inside the scope.
	for _, query := range []string{"?email=alice@rg.test", "?id=" + fmt.Sprint(alice), "?sort=-id", "?email__contains=alice"} {
		if answer := s.get("/api/users" + query); strings.Contains(answer.raw, "alice@rg.test") {
			t.Errorf("/api/users%s leaks Alice: %s", query, flat(answer.raw))
		}
	}
}

// rgAssertGraphQLKeepsAliceOut checks, signed in as Bob, that GraphQL applies
// the same scope to Alice's row as REST.
func rgAssertGraphQLKeepsAliceOut(t *testing.T, s *server, alice uint) {
	t.Helper()
	answer := gql(t, s, fmt.Sprintf(`{ user(id: "%d") { id email } users { id email } users_count }`, alice))
	if strings.Contains(answer.raw, "alice@rg.test") || !strings.Contains(flat(answer.raw), `"users_count": 1`) {
		t.Errorf("GraphQL leaks Alice: %s", flat(answer.raw))
	}
	answer = gql(t, s, fmt.Sprintf(`mutation { update_user(id: "%d", name: "owned") { id } }`, alice))
	if strings.Contains(answer.raw, "owned") {
		t.Errorf("GraphQL updated Alice: %s", flat(answer.raw))
	}
	answer = gql(t, s, fmt.Sprintf(`mutation { delete_user(id: "%d") }`, alice))
	if strings.Contains(flat(answer.raw), `"delete_user": true`) {
		t.Errorf("GraphQL deleted Alice: %s", flat(answer.raw))
	}
}

func TestRGAMemberCannotReachAnotherMembersAccount(t *testing.T) {
	s := boot(t)
	alice := rgUserID(t, s.signUp("alice@rg.test"))
	s.signUp("bob@rg.test")
	bob := rgUserID(t, s.get("/api/auth/me"))

	rgAssertRESTKeepsAliceOut(t, s, alice)

	// GraphQL: the same scope.
	rgAssertGraphQLKeepsAliceOut(t, s, alice)

	var row struct {
		Name      string
		DeletedAt *string
	}
	s.app.DB.Table("users").Where("id = ?", alice).Select("name", "deleted_at").Scan(&row)
	if row.Name == "owned" || row.DeletedAt != nil {
		t.Fatalf("Bob changed Alice's row: %+v", row)
	}

	// Bob's own row stays his to read and rename.
	if answer := s.patch(fmt.Sprintf("/api/users/%d", bob), map[string]any{"name": "Robert"}); answer.status != http.StatusOK {
		t.Errorf("Bob renames himself: %d %s", answer.status, flat(answer.raw))
	}
}

// A member writing their own row cannot set what only admins set: the role,
// the verification date, the email (a social sign-in links to it) or a
// currency outside the catalogue.
func TestRGAMemberCannotMassAssignPrivilegedColumns(t *testing.T) {
	s := boot(t)
	me := rgUserID(t, s.signUp("member@rg.test"))

	answer := s.patch(fmt.Sprintf("/api/users/%d", me), map[string]any{
		"role": "admin", "email_verified_at": "2026-01-01T00:00:00Z",
		"email": "victim@rg.test", "currency": "XXX", "token_version": 99, "password": "x",
		"name": "Still Me",
	})
	if answer.status != http.StatusOK {
		t.Fatalf("patch: %d %s", answer.status, flat(answer.raw))
	}

	var row struct {
		Role            string
		Email           string
		Currency        string
		TokenVersion    uint64
		EmailVerifiedAt *string
		Name            string
	}
	s.app.DB.Table("users").Where("id = ?", me).Scan(&row)
	if row.Role != "user" || row.Email != "member@rg.test" || row.Currency == "XXX" ||
		row.TokenVersion != 0 || row.EmailVerifiedAt != nil {
		t.Fatalf("a privileged column was written: %+v", row)
	}
	if row.Name != "Still Me" {
		t.Fatalf("the permitted column was not written: %+v", row)
	}

	gql(t, s, fmt.Sprintf(`mutation { update_user(id: "%d", role: "admin", email: "victim@rg.test") { id } }`, me))
	s.app.DB.Table("users").Where("id = ?", me).Scan(&row)
	if row.Role != "user" || row.Email != "member@rg.test" {
		t.Fatalf("GraphQL wrote a privileged column: %+v", row)
	}

	if answer := s.post("/api/users", map[string]any{"name": "x", "email": "x@rg.test"}); answer.status != http.StatusForbidden {
		t.Fatalf("a member created a user: %d", answer.status)
	}
}

func TestRGDiscoveryNeverPublishesInternalTables(t *testing.T) {
	s := rgBoot(t, nil, sensitiveTables(t))
	s.signUpAdmin("admin@rg.test")

	internal := []string{"billing_customers", "billing_subscriptions", "billing_events", "billing_invoices",
		"migrations", "refresh_tokens", "jobs", "login_attempts", "schedule_locks"}
	spec := s.get("/api/openapi.json")
	if spec.status != http.StatusOK {
		t.Fatalf("openapi: %d", spec.status)
	}
	for _, table := range internal {
		if answer := s.get("/api/" + table); answer.status != http.StatusNotFound {
			t.Errorf("an admin reads /api/%s: %d", table, answer.status)
		}
		if answer := gql(t, s, "{ "+table+" { id } }"); !strings.Contains(answer.raw, "Cannot query field") {
			t.Errorf("GraphQL publishes %s: %s", table, flat(answer.raw))
		}
		if strings.Contains(spec.raw, `"/`+table+`"`) {
			t.Errorf("OpenAPI documents /%s", table)
		}
	}

	// The tables that are not internal are there, so the check above means
	// something.
	if answer := s.get("/api/widgets"); answer.status != http.StatusOK {
		t.Fatalf("widgets was not discovered: %d %s", answer.status, flat(answer.raw))
	}
}

// rgAssertRESTAndGraphQLMask checks no leaked value is served by REST and no
// masked column can be filtered, sorted on or queried through GraphQL.
func rgAssertRESTAndGraphQLMask(t *testing.T, s *server, masked, leaks []string) {
	t.Helper()
	rest := s.get("/api/widgets")
	show := s.get("/api/widgets/1")
	for _, leak := range leaks {
		if strings.Contains(rest.raw, leak) || strings.Contains(show.raw, leak) {
			t.Errorf("REST serves %s: %s %s", leak, flat(rest.raw), flat(show.raw))
		}
	}
	for _, column := range masked {
		if answer := s.get("/api/widgets?" + column + "=x"); answer.status != http.StatusUnprocessableEntity {
			t.Errorf("REST filters on %s: %d", column, answer.status)
		}
		if answer := s.get("/api/widgets?sort=" + column); answer.status != http.StatusUnprocessableEntity {
			t.Errorf("REST sorts on %s: %d", column, answer.status)
		}
		if answer := gql(t, s, "{ widgets { id "+column+" } }"); !strings.Contains(answer.raw, "Cannot query field") {
			t.Errorf("GraphQL serves %s: %s", column, flat(answer.raw))
		}
	}
}

// rgWidgetSpec is the part of the OpenAPI document the masking check reads.
type rgWidgetSpec struct {
	Paths map[string]struct {
		Get struct {
			Parameters []struct {
				Name string `json:"name"`
			} `json:"parameters"`
		} `json:"get"`
	} `json:"paths"`
	Components struct {
		Schemas map[string]struct {
			Properties map[string]any `json:"properties"`
		} `json:"schemas"`
	} `json:"components"`
}

// rgAssertOpenAPIMasks checks the widget schemas and the /widgets filters
// document none of the masked columns.
func rgAssertOpenAPIMasks(t *testing.T, s *server, masked []string) {
	t.Helper()
	var spec rgWidgetSpec
	if err := json.Unmarshal([]byte(s.get("/api/openapi.json").raw), &spec); err != nil {
		t.Fatal(err)
	}
	schemas := []string{"widget", "widgetInput"}
	for _, name := range schemas {
		schema, found := spec.Components.Schemas[name]
		if !found || schema.Properties["name"] == nil && name == "widget" {
			t.Fatalf("OpenAPI has no %s schema: the check below would prove nothing", name)
		}
		for _, column := range masked {
			if _, documented := schema.Properties[column]; documented {
				t.Errorf("OpenAPI %s documents %s", name, column)
			}
		}
	}
	for _, parameter := range spec.Paths["/widgets"].Get.Parameters {
		for _, column := range masked {
			if parameter.Name == column {
				t.Errorf("OpenAPI documents a filter on %s", column)
			}
		}
	}
}

func TestRGDiscoveryMasksSecretColumnsEverywhere(t *testing.T) {
	s := rgBoot(t, nil, sensitiveTables(t))
	s.signUpAdmin("admin@rg.test")

	masked := []string{"password", "secret", "token", "password_hash", "api_key", "refresh_token", "owner_email"}
	leaks := []string{"pw-leak", "secret-leak", "token-leak", "hash-leak", "key-leak", "refresh-leak", "mail-leak"}

	rgAssertRESTAndGraphQLMask(t, s, masked, leaks)
	rgAssertOpenAPIMasks(t, s, masked)
}

// A discovered table with a user_id column is scoped by it: a role granted
// its list reads its own rows only, through REST and GraphQL alike.
func TestRGADiscoveredTableIsOwnedByItsUserColumn(t *testing.T) {
	s := rgBoot(t, nil, sensitiveTables(t))
	s.app.Policy.Grant("user", "notes.list", "notes.view")

	alice := rgUserID(t, s.signUp("alice@rg.test"))
	aliceToken := s.token
	bob := rgUserID(t, s.signUp("bob@rg.test"))
	bobToken := s.token
	s.app.DB.Exec("INSERT INTO notes (user_id, body) VALUES (?, 'alice-private'), (?, 'bob-private')", alice, bob)

	s.token = bobToken
	for _, path := range []string{"/api/notes", fmt.Sprintf("/api/notes?user_id=%d", alice), "/api/notes/1", "/api/notes?sort=-id"} {
		if answer := s.get(path); strings.Contains(answer.raw, "alice-private") {
			t.Errorf("Bob reads Alice's note through %s: %s", path, flat(answer.raw))
		}
	}
	answer := gql(t, s, `{ notes { id body } note(id: "1") { body } notes_count }`)
	if strings.Contains(answer.raw, "alice-private") || !strings.Contains(flat(answer.raw), `"notes_count": 1`) {
		t.Errorf("GraphQL leaks Alice's note: %s", flat(answer.raw))
	}
	if list := s.get("/api/notes"); !strings.Contains(list.raw, "bob-private") {
		t.Errorf("Bob cannot read his own note: %s", flat(list.raw))
	}

	s.token = aliceToken
	if list := s.get("/api/notes"); strings.Contains(list.raw, "bob-private") {
		t.Errorf("Alice reads Bob's note: %s", flat(list.raw))
	}
}

// Left unset, discovery publishes every table only on a developer's machine
// and in the tests: a staging server publishes nothing it was not told to.
func TestRGDiscoveryIsOffByDefaultOutsideDevelopment(t *testing.T) {
	for _, env := range []string{"staging", "preview", "production"} {
		s := rgBoot(t, map[string]string{"APP_ENV": env, "AUTH_COOKIE_SECURE": "false"}, sensitiveTables(t))
		s.signUpAdmin("admin-" + env + "@rg.test")
		if answer := s.get("/api/widgets"); answer.status != http.StatusNotFound {
			t.Errorf("APP_ENV=%s publishes a discovered table: %d", env, answer.status)
		}
		if answer := s.get("/api/users"); answer.status != http.StatusOK {
			t.Errorf("APP_ENV=%s lost the registered users resource: %d", env, answer.status)
		}
	}
}

func TestRGRealtimeHearsOnlyTheCallersChannels(t *testing.T) {
	s := boot(t)
	alice := rgUserID(t, s.signUp("alice@rg.test"))
	s.signUp("bob@rg.test")

	for _, channels := range []string{fmt.Sprintf("users.%d", alice), "orders", "users.1,users.2"} {
		if answer := s.get("/api/events?channels=" + channels); answer.status != http.StatusForbidden {
			t.Errorf("Bob opens a stream on %s: %d %s", channels, answer.status, flat(answer.raw))
		}
	}
}

// A form posted by another site to the login endpoint must not plant a
// session cookie: the visitor would be signed in as the attacker (login
// CSRF). A JSON request, which needs a CORS preflight, still gets cookies.
func TestRGALoginFormFromAnotherSitePlantsNoCookie(t *testing.T) {
	s := boot(t)
	s.signUp("victim-of-csrf@rg.test")

	form := httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader("email=victim-of-csrf%40rg.test&password=correct-horse-battery"))
	form.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationForm)
	result, err := s.app.Fiber.Test(form)
	if err != nil {
		t.Fatal(err)
	}
	_ = result.Body.Close()
	// The form is a valid sign-in (Fiber binds form bodies too): what matters
	// is that its answer carries no session cookie.
	if result.StatusCode != http.StatusOK {
		t.Fatalf("the form login was not even accepted (%d): the check below proves nothing", result.StatusCode)
	}
	for _, cookie := range result.Cookies() {
		if cookie.Name == "omega_access" || cookie.Name == "omega_refresh" {
			t.Fatalf("a form login planted %s (status %d)", cookie.Name, result.StatusCode)
		}
	}

	crossSite := httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"email":"victim-of-csrf@rg.test","password":"correct-horse-battery"}`))
	crossSite.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	result, err = s.app.Fiber.Test(crossSite)
	if err != nil {
		t.Fatal(err)
	}
	_ = result.Body.Close()
	for _, cookie := range result.Cookies() {
		if cookie.Name == "omega_access" {
			t.Fatalf("a cross-site login planted %s", cookie.Name)
		}
	}

	s.cookies, s.token = true, ""
	answer := s.post("/api/auth/login", map[string]any{"email": "victim-of-csrf@rg.test", "password": "correct-horse-battery"})
	if setCookie(answer, "omega_access") == nil {
		t.Fatalf("a JSON login from the application got no cookie: %d %s", answer.status, flat(answer.raw))
	}
}

// A refresh token read from the HttpOnly cookie goes back into the cookie,
// never into a body, even when the request asks for bearer tokens: a script
// on the page must not trade the cookie for a readable token.
func TestRGACookieRefreshNeverPutsTokensInTheBody(t *testing.T) {
	s := boot(t)
	browser(t, s, "cookie-refresh@rg.test")

	request := httptest.NewRequest(http.MethodPost, "/api/auth/refresh", nil)
	for name, value := range s.jar {
		// What a browser sends back: the attributes only matter on Set-Cookie.
		request.AddCookie(&http.Cookie{Name: name, Value: value, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	}
	request.Header.Set("X-CSRF-Token", s.jar["omega_csrf"])
	request.Header.Set("X-Omega-Auth", "bearer")
	result, err := s.app.Fiber.Test(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = result.Body.Close() }()
	raw := new(strings.Builder)
	buf := make([]byte, 4096)
	for {
		n, err := result.Body.Read(buf)
		raw.Write(buf[:n])
		if err != nil {
			break
		}
	}
	if result.StatusCode != http.StatusOK {
		t.Fatalf("refresh: %d %s", result.StatusCode, raw)
	}
	if strings.Contains(raw.String(), "refresh_token") || strings.Contains(raw.String(), "access_token") {
		t.Fatalf("a cookie refresh returned tokens in the body: %s", raw)
	}
}

// A write the database refuses used to send its raw message through GraphQL
// (constraint, table and column names); REST already answered a generic one.
func TestRGGraphQLDoesNotLeakDatabaseErrors(t *testing.T) {
	s := boot(t)
	s.signUpAdmin("dup-admin@rg.test")

	answer := gql(t, s, `mutation { create_user(name: "Dup", email: "dup-admin@rg.test") { id } }`)
	lower := strings.ToLower(answer.raw)
	for _, leak := range []string{"unique", "constraint", "users.email", "sqlstate", "duplicate"} {
		if strings.Contains(lower, leak) {
			t.Fatalf("GraphQL leaks the database error (%q): %s", leak, flat(answer.raw))
		}
	}
	if !strings.Contains(answer.raw, "the database refused this user") {
		t.Fatalf("GraphQL did not refuse the duplicate: %s", flat(answer.raw))
	}
}

// Signing out used to retire the refresh token only: the access token of the
// same sign-in kept working until it expired. It is refused at once now, and
// another sign-in of the same account is untouched.
func TestRGLogoutEndsTheAccessTokenOfThatSignIn(t *testing.T) {
	s := boot(t)
	first := s.signUp("logout@rg.test")
	access := s.token
	refresh, _ := first.tokens()["refresh_token"].(string)

	other := s.post("/api/auth/login", map[string]any{"email": "logout@rg.test", "password": "correct-horse-battery"})
	otherAccess, _ := other.tokens()["access_token"].(string)

	s.token = access
	if answer := s.post("/api/auth/logout", map[string]any{"refresh_token": refresh}); answer.status != http.StatusNoContent {
		t.Fatalf("logout: %d %s", answer.status, flat(answer.raw))
	}
	if answer := s.get("/api/auth/me"); answer.status != http.StatusUnauthorized {
		t.Fatalf("the access token survived the logout: %d", answer.status)
	}
	s.token = otherAccess
	if answer := s.get("/api/auth/me"); answer.status != http.StatusOK {
		t.Fatalf("another sign-in was ended too: %d", answer.status)
	}
}
