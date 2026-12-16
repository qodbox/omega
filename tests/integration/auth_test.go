package integration

import (
	"net/http"
	"testing"
	"time"
)

// Register answers 202 with a message and opens no session: no token in the
// body, no cookie. The account is usable right away through /auth/login.
func TestRegisterAcceptsAndOpensNoSession(t *testing.T) {
	s := boot(t)

	answer := s.post("/api/auth/register", map[string]any{
		"name": "Ada", "email": "ada@integration.test", "password": password,
	})

	if answer.status != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 — %s", answer.status, answer.raw)
	}
	if answer.body["message"] == "" || answer.body["message"] == nil {
		t.Errorf("no message in the answer: %s", answer.raw)
	}
	for _, key := range []string{"tokens", "data", "token_type", "expires_at"} {
		if _, present := answer.body[key]; present {
			t.Errorf("register answered %q: %s", key, answer.raw)
		}
	}
	if cookies := answer.header.Values("Set-Cookie"); len(cookies) != 0 {
		t.Errorf("register set cookies: %v", cookies)
	}

	login := s.signIn("ada@integration.test")
	if login.status != http.StatusOK {
		t.Fatalf("login after register: status = %d — %s", login.status, login.raw)
	}
	if email := login.data()["email"]; email != "ada@integration.test" {
		t.Errorf("email = %v", email)
	}
	if login.tokens()["access_token"] == "" {
		t.Error("no access token in the login answer")
	}
	if _, leaked := login.data()["password"]; leaked {
		t.Error("the password hash reached the client")
	}
}

func TestRegisterRejectsAnInvalidBody(t *testing.T) {
	s := boot(t)

	answer := s.post("/api/auth/register", map[string]any{
		"name": "", "email": "not-an-email", "password": "short",
	})

	if answer.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", answer.status)
	}
	for _, field := range []string{"name", "email", "password"} {
		if _, reported := answer.errors()[field]; !reported {
			t.Errorf("%s was not reported: %v", field, answer.errors())
		}
	}
}

// A taken address gets the very answer a new one gets, and the existing
// account is neither duplicated nor changed: its password still works, the
// one typed by the second registrant does not.
func TestRegisterOfATakenEmailIsAcceptedAndChangesNothing(t *testing.T) {
	s := boot(t)
	s.signUp("twice@integration.test")
	s.token = ""

	var before struct {
		Password string
		Name     string
	}
	s.app.DB.Table("users").Select("password, name").Where("email = ?", "twice@integration.test").Scan(&before)

	answer := s.post("/api/auth/register", map[string]any{
		"name": "Other", "email": "Twice@Integration.test", "password": "another-long-passphrase",
	})
	if answer.status != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 — %s", answer.status, answer.raw)
	}
	if len(answer.errors()) != 0 {
		t.Errorf("the duplicate was reported: %s", answer.raw)
	}

	var count int64
	s.app.DB.Table("users").Where("email = ?", "twice@integration.test").Count(&count)
	if count != 1 {
		t.Fatalf("accounts for the address = %d, want 1", count)
	}
	var after struct {
		Password string
		Name     string
	}
	s.app.DB.Table("users").Select("password, name").Where("email = ?", "twice@integration.test").Scan(&after)
	if after != before {
		t.Error("registering a taken address changed the existing account")
	}
	if login := s.post("/api/auth/login", map[string]any{
		"email": "twice@integration.test", "password": "another-long-passphrase",
	}); login.status != http.StatusUnauthorized {
		t.Errorf("the second registrant's password signs in: %d", login.status)
	}
	if login := s.signIn("twice@integration.test"); login.status != http.StatusOK {
		t.Errorf("the owner can no longer sign in: %d", login.status)
	}
}

// RG-06.C3: the answers for a new and a taken address are byte-identical
// (status, body, no Set-Cookie), in bearer and in cookie mode, so register
// cannot be used to test whether an address has an account.
func TestRegisterAnswersANewAndATakenEmailIdentically(t *testing.T) {
	for _, cookies := range []bool{false, true} {
		s := boot(t)
		s.signUp("taken@integration.test")
		s.token = ""
		s.cookies = cookies
		s.jar = nil

		register := func(email string) response {
			return s.post("/api/auth/register", map[string]any{
				"name": "Probe", "email": email, "password": "probe-long-passphrase",
			})
		}
		fresh := register("fresh@integration.test")
		taken := register("taken@integration.test")

		if fresh.status != http.StatusAccepted || taken.status != fresh.status {
			t.Fatalf("cookies=%v: status new = %d, taken = %d, want 202 for both", cookies, fresh.status, taken.status)
		}
		if fresh.raw != taken.raw {
			t.Errorf("cookies=%v: bodies differ:\n new:   %s\n taken: %s", cookies, fresh.raw, taken.raw)
		}
		for name, answer := range map[string]response{"new": fresh, "taken": taken} {
			if set := answer.header.Values("Set-Cookie"); len(set) != 0 {
				t.Errorf("cookies=%v: %s address set cookies: %v", cookies, name, set)
			}
			if _, present := answer.body["tokens"]; present {
				t.Errorf("cookies=%v: %s address answered tokens", cookies, name)
			}
		}
		if len(s.jar) != 0 {
			t.Errorf("cookies=%v: register left cookies in the jar: %v", cookies, s.jar)
		}
	}
}

func TestLoginRejectsAWrongPassword(t *testing.T) {
	s := boot(t)
	s.signUp("login@integration.test")
	s.token = ""

	answer := s.post("/api/auth/login", map[string]any{
		"email": "login@integration.test", "password": "wrong",
	})

	if answer.status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", answer.status)
	}
}

func TestProtectedRoutesNeedAToken(t *testing.T) {
	s := boot(t)

	if answer := s.get("/api/users"); answer.status != http.StatusUnauthorized {
		t.Errorf("no token: status = %d, want 401", answer.status)
	}

	s.token = "forged.token.value"
	if answer := s.get("/api/users"); answer.status != http.StatusUnauthorized {
		t.Errorf("forged token: status = %d, want 401", answer.status)
	}

	s.token = ""
	s.signUp("guarded@integration.test")
	if answer := s.get("/api/users"); answer.status != http.StatusOK {
		t.Errorf("valid token: status = %d, want 200", answer.status)
	}
}

func TestMeReturnsTheBearer(t *testing.T) {
	s := boot(t)
	s.signUp("me@integration.test")

	answer := s.get("/api/auth/me")

	if answer.status != http.StatusOK {
		t.Fatalf("status = %d, want 200", answer.status)
	}
	if email := answer.data()["email"]; email != "me@integration.test" {
		t.Errorf("email = %v", email)
	}
}

func TestRefreshRotatesAndRefusesAReplay(t *testing.T) {
	s := boot(t)
	first := s.signUp("rotate@integration.test")
	refresh := first.tokens()["refresh_token"]

	rotated := s.post("/api/auth/refresh", map[string]any{"refresh_token": refresh})
	if rotated.status != http.StatusOK {
		t.Fatalf("first rotation: status = %d, want 200", rotated.status)
	}

	replayed := s.post("/api/auth/refresh", map[string]any{"refresh_token": refresh})
	if replayed.status != http.StatusUnauthorized {
		t.Fatalf("replay: status = %d, want 401", replayed.status)
	}
}

func TestLogoutRetiresTheRefreshToken(t *testing.T) {
	s := boot(t)
	session := s.signUp("bye@integration.test")
	refresh := session.tokens()["refresh_token"]

	if answer := s.post("/api/auth/logout", map[string]any{"refresh_token": refresh}); answer.status != http.StatusNoContent {
		t.Fatalf("logout: status = %d, want 204", answer.status)
	}

	answer := s.post("/api/auth/refresh", map[string]any{"refresh_token": refresh})
	if answer.status != http.StatusUnauthorized {
		t.Errorf("the retired token still works: status = %d", answer.status)
	}
}

func TestTheBearerPrefixIsForgiving(t *testing.T) {
	s := boot(t)
	s.signUp("prefix@integration.test")
	token := s.token

	for name, header := range map[string]string{
		"bare":   token,
		"double": "Bearer " + token,
	} {
		s.token = header
		if answer := s.get("/api/auth/me"); answer.status != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", name, answer.status)
		}
	}
}

// Both paths of registration wait for the floor, so creating an account and
// quietly refusing a taken address take the same time.
func TestRegisterTakesAtLeastTheFloorOnBothPaths(t *testing.T) {
	const floor = 400 * time.Millisecond
	s := bootWith(t, map[string]string{"AUTH_REGISTER_FLOOR": floor.String()})
	s.signUp("deja-pris@integration.test")
	s.token = ""

	for _, email := range []string{"tout-neuf@integration.test", "deja-pris@integration.test"} {
		start := time.Now()
		answer := s.post("/api/auth/register", map[string]any{
			"name": "Chrono", "email": email, "password": "chrono-long-passphrase",
		})
		took := time.Since(start)
		if answer.status != http.StatusAccepted {
			t.Fatalf("%s: status %d, want 202", email, answer.status)
		}
		if took < floor {
			t.Errorf("%s: answered in %s, below the %s floor", email, took, floor)
		}
	}
}
