package auth

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/markbates/goth"

	"omega/internal/audit"
)

func auditedService(t *testing.T) (*Service, func(action string) []audit.Log) {
	t.Helper()
	s, db := newService(t, 5)
	if err := db.AutoMigrate(&audit.Log{}); err != nil {
		t.Fatal(err)
	}
	return s, func(action string) []audit.Log {
		var rows []audit.Log
		if err := db.Where("action = ?", action).Order("id").Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}
}

// Reclaiming an unverified account through a provider revokes the
// squatter's sessions: recorded with the client address the OAuth callback
// put in the context, and no actor (the framework did it, not the account).
func TestRgAuditProviderReclaimRecordsTheRevokedSessions(t *testing.T) {
	s, rows := auditedService(t)
	squatter := register(t, s, "reclaimed@rg.test")
	ctx := audit.WithClientIP(context.Background(), "203.0.113.50")

	session, err := s.SignInWithProvider(ctx, goth.User{
		Email: "reclaimed@rg.test", Provider: "github",
		RawData: map[string]any{"email_verified": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	key := session.User.Key()

	revoked := rows(audit.SessionsRevoked)
	if len(revoked) != 1 {
		t.Fatalf("sessions_revoked entries = %+v", revoked)
	}
	entry := revoked[0]
	if entry.UserID != nil || entry.SubjectID != key || entry.IP != "203.0.113.50" {
		t.Errorf("entry = actor %v subject %s ip %q", entry.UserID, entry.SubjectID, entry.IP)
	}
	if entry.Changes == nil || !strings.Contains(*entry.Changes, "provider_reclaim") {
		t.Errorf("changes = %v", entry.Changes)
	}
	if len(rows(audit.LogoutAll)) != 0 {
		t.Error("a reclaim is recorded as the account's own logout_all")
	}

	signedIn := rows(audit.LoginSucceeded)
	if len(signedIn) != 1 || signedIn[0].IP != "203.0.113.50" {
		t.Errorf("provider sign-in entries = %+v, want one with the callback's address", signedIn)
	}
	if strings.Contains(*entry.Changes, squatter.Tokens.RefreshToken) {
		t.Error("the entry stores a token")
	}
}

// A refresh token the guard refuses (forged, expired) signs nothing out and
// records nothing; the trail failing to record does not stop a logout.
func TestRgAuditLogoutOnlyRecordsAcceptedTokens(t *testing.T) {
	s, rows := auditedService(t)
	session := register(t, s, "logout@rg.test")

	s.Logout(context.Background(), "forged.refresh.token", "192.0.2.10")
	if got := rows(audit.Logout); len(got) != 0 {
		t.Fatalf("a forged token was recorded: %+v", got)
	}

	s.Logout(context.Background(), session.Tokens.RefreshToken, "192.0.2.10")
	got := rows(audit.Logout)
	if len(got) != 1 || got[0].UserID == nil || *got[0].UserID != session.User.Key() || got[0].IP != "192.0.2.10" {
		t.Fatalf("logout entries = %+v", got)
	}

	// Without audit_logs the logout still revokes.
	plain, _ := newService(t, 5)
	other := register(t, plain, "plain@rg.test")
	plain.Logout(context.Background(), other.Tokens.RefreshToken, "192.0.2.11")
	if _, err := plain.Refresh(context.Background(), other.Tokens.RefreshToken, "192.0.2.11"); !errors.Is(err, ErrInvalidRefresh) {
		t.Fatalf("the session survived a logout whose audit entry failed: %v", err)
	}
}
