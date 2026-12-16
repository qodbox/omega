package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/markbates/goth"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"omega/app/models"
	request "omega/app/requests/auth"
	jwt "omega/internal/auth"
)

// bcrypt at the production cost would make this suite slow; it tests logic.
func init() { models.PasswordCost = bcrypt.MinCost }

// testSecret signs the tokens of this suite only, built at run time.
var testSecret = strings.Repeat("s", 40)

func newService(t *testing.T, maxFailures int) (*Service, *gorm.DB) {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&models.User{}, &models.RefreshToken{}, &models.LoginAttempt{}); err != nil {
		t.Fatal(err)
	}
	loader := func(subject string) (any, error) {
		var user models.User
		if err := db.Where("id = ?", subject).Take(&user).Error; err != nil {
			return nil, err
		}
		return &user, nil
	}
	guard := jwt.New(jwt.Config{Secret: testSecret, Store: jwt.NewStore(db), Loader: loader})
	return NewService(db, guard, nil).Throttle(jwt.NewAttempts(db, maxFailures, time.Hour)), db
}

func register(t *testing.T, s *Service, email string) *Session {
	t.Helper()
	// Register opens no session: the account is signed in directly, without
	// going through Login and its attempt counters.
	if err := s.Register(context.Background(), request.Register{Name: "x", Email: email, Password: "correct-horse-battery"}); err != nil {
		t.Fatal(err)
	}
	var user models.User
	if err := s.db.Where("email = ?", email).Take(&user).Error; err != nil {
		t.Fatal(err)
	}
	session, err := s.session(&user)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

// Failures used to be counted per account only: anyone sending a few wrong
// passwords locked the owner out for the whole window. They are counted per
// account and address now: the stranger is locked, the owner is not.
func TestStrangersCannotLockTheOwnerOut(t *testing.T) {
	s, _ := newService(t, 3)
	register(t, s, "owner@rg.test")
	ctx := context.Background()

	for range 3 {
		if _, err := s.Login(ctx, request.Login{Email: "owner@rg.test", Password: "wrong"}, "203.0.113.9"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("a wrong password = %v", err)
		}
	}
	if _, err := s.Login(ctx, request.Login{Email: "owner@rg.test", Password: "correct-horse-battery"}, "203.0.113.9"); !errors.Is(err, jwt.ErrTooManyAttempts) {
		t.Fatalf("the guessing address is not locked: %v", err)
	}
	if _, err := s.Login(ctx, request.Login{Email: "owner@rg.test", Password: "correct-horse-battery"}, "198.51.100.7"); err != nil {
		t.Fatalf("the owner, from their own address, is locked out by a stranger: %v", err)
	}
}

// Past the spread ceiling (failures from many addresses) the account is
// slowed down for everyone.
func TestASpreadGuessingIsSlowedDown(t *testing.T) {
	s, _ := newService(t, 1)
	register(t, s, "target@rg.test")
	ctx := context.Background()

	for i := range passwordSpread {
		address := "203.0.113." + string(rune('a'+i))
		_, _ = s.Login(ctx, request.Login{Email: "target@rg.test", Password: "wrong"}, address)
	}
	if _, err := s.Login(ctx, request.Login{Email: "target@rg.test", Password: "wrong"}, "192.0.2.200"); !errors.Is(err, jwt.ErrTooManyAttempts) {
		t.Fatalf("a guess past the spread ceiling = %v, want ErrTooManyAttempts", err)
	}
}

// Someone registers the victim's address with a password of their own and
// waits. The victim later signs in with a provider that vouches for the
// address: the account is handed over, the squatter's password and sessions
// gone (account pre-hijacking).
func TestAProviderReclaimsAnUnverifiedAccount(t *testing.T) {
	s, db := newService(t, 5)
	squatter := register(t, s, "victim@rg.test")
	ctx := context.Background()

	_, err := s.SignInWithProvider(ctx, goth.User{
		Email: "victim@rg.test", Name: "Victim",
		RawData: map[string]any{"email_verified": true},
	})
	if err != nil {
		t.Fatal(err)
	}

	var user models.User
	if err := db.Where("email = ?", "victim@rg.test").Take(&user).Error; err != nil {
		t.Fatal(err)
	}
	if user.CheckPassword("correct-horse-battery") {
		t.Fatal("the squatter's password still opens the account")
	}
	if !user.IsVerified() {
		t.Fatal("the address the provider vouched for is not marked verified")
	}
	if _, err := s.Refresh(ctx, squatter.Tokens.RefreshToken, "198.51.100.7"); !errors.Is(err, ErrInvalidRefresh) {
		t.Fatalf("the squatter's session survived: %v", err)
	}
	if _, err := s.Login(ctx, request.Login{Email: "victim@rg.test", Password: "correct-horse-battery"}, "203.0.113.1"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("the squatter still signs in: %v", err)
	}
}

// A verified account is linked as it is: its password and sessions stay.
func TestAProviderSignsIntoAVerifiedAccountAsIs(t *testing.T) {
	s, db := newService(t, 5)
	first := register(t, s, "verified@rg.test")
	db.Model(&models.User{}).Where("email = ?", "verified@rg.test").Update("email_verified_at", time.Now())

	if _, err := s.SignInWithProvider(context.Background(), goth.User{
		Email: "verified@rg.test", RawData: map[string]any{"email_verified": true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Refresh(context.Background(), first.Tokens.RefreshToken, "198.51.100.7"); err != nil {
		t.Fatalf("a verified account lost its session to a provider sign-in: %v", err)
	}
}

// A refresh token signed before a sign-out everywhere is dead even if its row
// was not deleted (a store that missed the revocation, a restored backup).
func TestARefreshTokenOfAnOlderVersionIsRefused(t *testing.T) {
	s, db := newService(t, 5)
	session := register(t, s, "versioned@rg.test")

	db.Model(&models.User{}).Where("id = ?", session.User.ID).Update("token_version", 1)
	if _, err := s.Refresh(context.Background(), session.Tokens.RefreshToken, "198.51.100.7"); !errors.Is(err, ErrInvalidRefresh) {
		t.Fatalf("a refresh token of version 0 against version 1 = %v", err)
	}
}

// A replay of a rotated refresh token is refused and its family revoked.
func TestAReplayedRefreshTokenRevokesItsFamily(t *testing.T) {
	s, _ := newService(t, 5)
	session := register(t, s, "replay@rg.test")
	ctx := context.Background()

	next, err := s.Refresh(ctx, session.Tokens.RefreshToken, "198.51.100.7")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Refresh(ctx, session.Tokens.RefreshToken, "198.51.100.7"); !errors.Is(err, ErrInvalidRefresh) {
		t.Fatalf("a replay = %v", err)
	}
	if _, err := s.Refresh(ctx, next.Tokens.RefreshToken, "198.51.100.7"); !errors.Is(err, ErrInvalidRefresh) {
		t.Fatalf("the family survived the replay: %v", err)
	}
}
