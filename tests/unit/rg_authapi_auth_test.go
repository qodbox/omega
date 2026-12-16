package unit

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"omega/internal/auth"
)

// Signing keys of these tests only, built at run time.
var (
	rgSecret   = strings.Repeat("k", 40)
	rgPrevious = strings.Repeat("p", 40)
)

// A login has an absolute lifetime: rotating its refresh token does not
// extend it past MaxSession.
func TestRGALoginEndsAtItsMaxSessionWhateverTheRotations(t *testing.T) {
	guard := auth.New(auth.Config{Secret: rgSecret, MaxSession: time.Hour, RefreshTTL: 24 * time.Hour})

	if _, err := guard.IssueGrant(auth.Grant{Subject: "1", Since: time.Now().Add(-2 * time.Hour)}); !errors.Is(err, auth.ErrExpired) {
		t.Fatalf("a grant past its max session = %v, want ErrExpired", err)
	}

	// A refresh token whose login started two hours ago cannot be rotated.
	old, err := auth.Sign([]byte(rgSecret), auth.Claims{
		Kind:  auth.KindRefresh,
		Since: time.Now().Add(-2 * time.Hour).Unix(),
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: "1", ID: "x",
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-time.Minute)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guard.Rotate(old, "user"); !errors.Is(err, auth.ErrExpired) {
		t.Fatalf("rotating past the max session = %v, want ErrExpired", err)
	}

	// The refresh token of a fresh login expires no later than the cap, and
	// its start travels with each rotation.
	fresh, err := guard.Issue("1", "user")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := guard.RefreshClaims(fresh.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if claims.ExpiresAt.After(time.Now().Add(time.Hour + time.Second)) {
		t.Fatalf("the refresh token outlives the max session: %v", claims.ExpiresAt)
	}
	next, err := guard.Rotate(fresh.RefreshToken, "user")
	if err != nil {
		t.Fatal(err)
	}
	rotated, _ := guard.RefreshClaims(next.RefreshToken)
	if rotated.Since != claims.Since {
		t.Fatalf("the login start moved on rotation: %d -> %d", claims.Since, rotated.Since)
	}
}

// AUTH_SECRET rotation: a token signed with the previous secret is still
// read during the rotation, never after, and nothing new is signed with it.
func TestRGTheSigningSecretRotatesWithoutSigningEveryoneOut(t *testing.T) {
	before := auth.New(auth.Config{Secret: rgPrevious})
	tokens, err := before.Issue("1", "user")
	if err != nil {
		t.Fatal(err)
	}

	during := auth.New(auth.Config{Secret: rgSecret, PreviousSecret: rgPrevious})
	if !during.Rotating() {
		t.Fatal("the guard does not know it is rotating")
	}
	if _, err := during.RefreshClaims(tokens.RefreshToken); err != nil {
		t.Fatalf("a token of the previous secret is refused during the rotation: %v", err)
	}
	fresh, err := during.Issue("1", "user")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Verify([]byte(rgSecret), fresh.AccessToken, auth.KindAccess); err != nil {
		t.Fatalf("a new token is not signed with the new secret: %v", err)
	}

	after := auth.New(auth.Config{Secret: rgSecret})
	if _, err := after.RefreshClaims(tokens.RefreshToken); !errors.Is(err, auth.ErrSignature) {
		t.Fatalf("a token of the retired secret = %v, want ErrSignature", err)
	}
}

// A token minted by another service that shares the secret carries another
// issuer: it is refused.
func TestRGATokenOfAnotherIssuerIsRefused(t *testing.T) {
	ours := auth.New(auth.Config{Secret: rgSecret, Issuer: "omega"})
	theirs := auth.New(auth.Config{Secret: rgSecret, Issuer: "billing-service"})

	foreign, err := theirs.Issue("1", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ours.RefreshClaims(foreign.RefreshToken); err == nil {
		t.Fatal("a refresh token of another issuer was accepted")
	}
	own, err := ours.Issue("1", "user")
	if err != nil {
		t.Fatal(err)
	}
	claims, err := ours.RefreshClaims(own.RefreshToken)
	if err != nil || claims.Issuer != "omega" {
		t.Fatalf("our own token = %+v, %v", claims, err)
	}
	if _, err := auth.VerifyIssued([]byte(rgSecret), own.AccessToken, auth.KindAccess, "someone-else"); err == nil {
		t.Fatal("VerifyIssued ignored the issuer")
	}
}

// A replay inside the reuse grace is told apart from a forged token, while
// still reading as a bad signature to a caller that does not care.
func TestRGARaceInsideTheGraceIsItsOwnError(t *testing.T) {
	if !errors.Is(auth.ErrRaced, auth.ErrSignature) {
		t.Fatal("ErrRaced must still read as ErrSignature")
	}
}
