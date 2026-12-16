package integration

import (
	"net/http"
	"testing"
)

// The passphrases the tests change to and guess with. The registered one is
// the package's password constant.
const (
	nextPhrase = "un-nouveau-mot-de-passe"
	wrongGuess = "ce-n-est-pas-le-bon"
)

func TestChangePasswordRotatesTheSession(t *testing.T) {
	s := boot(t)
	s.signUp("motdepasse@integration.test")
	previous := s.token

	answer := s.post("/api/auth/password", map[string]any{
		"current_password": password,
		"new_password":     nextPhrase,
	})
	if answer.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 — %s", answer.status, truncate(answer.raw))
	}

	tokens, _ := answer.body["tokens"].(map[string]any)
	fresh, _ := tokens["access_token"].(string)
	if fresh == "" {
		t.Fatalf("aucun jeton emis apres le changement: %s", truncate(answer.raw))
	}

	s.token = fresh
	if me := s.get("/api/auth/me"); me.status != http.StatusOK {
		t.Fatalf("le jeton emis ne fonctionne pas: %d", me.status)
	}

	// The token signed before the change carries the old token version: it
	// must be refused on the next request, not at its expiry.
	s.token = previous
	if me := s.get("/api/auth/me"); me.status != http.StatusUnauthorized {
		t.Errorf("le jeton anterieur au changement est encore accepte: %d", me.status)
	}

	s.token = ""
	if login := s.post("/api/auth/login", map[string]any{
		"email": "motdepasse@integration.test", "password": nextPhrase,
	}); login.status != http.StatusOK {
		t.Errorf("le nouveau mot de passe ne fonctionne pas: %d", login.status)
	}
	if login := s.post("/api/auth/login", map[string]any{
		"email": "motdepasse@integration.test", "password": password,
	}); login.status == http.StatusOK {
		t.Error("l'ancien mot de passe fonctionne encore")
	}
}

func TestChangePasswordRefusesAWrongCurrentPassword(t *testing.T) {
	s := boot(t)
	s.signUp("mauvais@integration.test")

	answer := s.post("/api/auth/password", map[string]any{
		"current_password": wrongGuess,
		"new_password":     nextPhrase,
	})
	if answer.status != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 — %s", answer.status, truncate(answer.raw))
	}
}

func TestChangePasswordRevokesTheOldRefreshTokens(t *testing.T) {
	s := boot(t)
	registered := s.signUp("revocation@integration.test")

	tokens, _ := registered.body["tokens"].(map[string]any)
	oldRefresh, _ := tokens["refresh_token"].(string)

	if answer := s.post("/api/auth/password", map[string]any{
		"current_password": password,
		"new_password":     nextPhrase,
	}); answer.status != http.StatusOK {
		t.Fatalf("changement refuse: %d", answer.status)
	}

	replay := s.post("/api/auth/refresh", map[string]any{"refresh_token": oldRefresh})
	if replay.status == http.StatusOK {
		t.Fatal("un jeton de rafraichissement anterieur au changement fonctionne encore")
	}
}

func TestChangePasswordNeedsAToken(t *testing.T) {
	s := boot(t)

	answer := s.post("/api/auth/password", map[string]any{
		"current_password": "x", "new_password": nextPhrase,
	})
	if answer.status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", answer.status)
	}
}
