package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/markbates/goth"
	"github.com/rs/zerolog/log"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"omega/app/models"
	request "omega/app/requests/auth"
	"omega/internal/audit"
	jwt "omega/internal/auth"
	"omega/internal/events"
	"omega/internal/validation"
)

var (
	ErrInvalidCredentials = errors.New("services: invalid credentials")
	ErrInvalidRefresh     = errors.New("services: invalid refresh token")
	ErrNoProviderEmail    = errors.New("services: the provider returned no email address")
	ErrUnverifiedProvider = errors.New("services: the provider did not verify this email address")

	// ErrRefreshRaced is a refresh token another tab rotated a moment ago,
	// inside the reuse grace: nothing is revoked, the caller retries.
	ErrRefreshRaced = errors.New("services: the session was refreshed by another request")
)

// passwordSpread is how many addresses' worth of failures (max each) an
// account takes before every further attempt is slowed down.
const passwordSpread = 10

type Service struct {
	db       *gorm.DB
	guard    *jwt.Guard
	events   *events.Bus
	attempts *jwt.Attempts
	// registerFloor is the least time Register takes, on every path.
	registerFloor time.Duration
}

func NewService(db *gorm.DB, guard *jwt.Guard, bus *events.Bus) *Service {
	// Hashed ahead of the first unknown-email sign-in, which would otherwise
	// take twice as long as the ones after it.
	go burnHash()
	return &Service{db: db, guard: guard, events: bus}
}

func (a *Service) Throttle(attempts *jwt.Attempts) *Service {
	a.attempts = attempts
	return a
}

type Session struct {
	User   *models.User
	Tokens jwt.Tokens
}

// Register opens an account for a new address and answers nothing about it:
// a taken address gets the same nil, after the same bcrypt work, with nothing
// created, changed or sent, so registration cannot tell whether an address
// has an account. No session is opened: the client signs in afterwards.
// PadRegistration makes every Register call last at least floor. Creating an
// account also writes the row, its audit entry and the registration event,
// which a taken address skips: a floor above that work leaves nothing to time.
func (a *Service) PadRegistration(floor time.Duration) *Service {
	a.registerFloor = floor
	return a
}

// waitUntil sleeps until floor has passed since start, or ctx ends.
func waitUntil(ctx context.Context, start time.Time, floor time.Duration) {
	rest := floor - time.Since(start)
	if rest <= 0 {
		return
	}
	timer := time.NewTimer(rest)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (a *Service) Register(ctx context.Context, body request.Register) error {
	defer waitUntil(ctx, time.Now(), a.registerFloor)

	user := models.User{
		Name:  strings.TrimSpace(body.Name),
		Email: normaliseEmail(body.Email),
		Role:  models.RoleUser,
	}
	// Hashed before the lookup, on both paths: the response time does not
	// depend on whether the address is taken.
	if err := user.SetPassword(body.Password); err != nil {
		return err
	}

	taken, err := a.emailTaken(ctx, user.Email)
	if err != nil || taken {
		return err
	}
	if err := a.db.WithContext(ctx).Create(&user).Error; err != nil {
		// Another request registered the address in between: the unique
		// index refused this one, which is answered like any taken address.
		if taken, lookup := a.emailTaken(ctx, user.Email); lookup == nil && taken {
			return nil
		}
		return err
	}

	if a.events != nil {
		_ = a.events.Emit(ctx, "user.registered", map[string]any{
			"id": user.ID, "name": user.Name, "email": user.Email,
		})
	}
	return nil
}

func (a *Service) emailTaken(ctx context.Context, email string) (bool, error) {
	var taken int64
	err := a.db.WithContext(ctx).Model(&models.User{}).Where("email = ?", email).Count(&taken).Error
	return taken > 0, err
}

func (a *Service) Login(ctx context.Context, body request.Login, address string) (*Session, error) {
	email := normaliseEmail(body.Email)

	// Failures are counted per account and address: a stranger's wrong
	// guesses lock the stranger, not the owner, and all of them together meet
	// a ceiling (passwordSpread) past which the account is slowed down.
	if err := a.attempts.AllowSpread(ctx, email, address, passwordSpread); err != nil {
		a.audit(ctx, audit.Entry{Action: audit.LoginThrottled, IP: address})
		return nil, err
	}

	var user models.User
	err := a.db.WithContext(ctx).Where("email = ?", email).Take(&user).Error

	if errors.Is(err, gorm.ErrRecordNotFound) {
		burnPasswordCheck(body.Password)
		_ = a.attempts.Record(ctx, email, address)
		// The address typed is never stored: it may be a password typed in
		// the wrong field, or a stranger's address.
		a.audit(ctx, audit.Entry{Action: audit.LoginFailed, IP: address})
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	if !user.CheckPassword(body.Password) {
		_ = a.attempts.Record(ctx, email, address)
		a.audit(ctx, audit.Entry{
			Action: audit.LoginFailed, SubjectType: user.TableName(), SubjectID: user.Key(), IP: address,
		})
		return nil, ErrInvalidCredentials
	}

	_ = a.attempts.Clear(ctx, email)
	a.upgradeHash(ctx, &user, body.Password)
	a.audit(ctx, audit.Entry{
		Action: audit.LoginSucceeded, Actor: user.Key(),
		SubjectType: user.TableName(), SubjectID: user.Key(), IP: address,
	})
	return a.session(&user)
}

// providerSignIn records a sign-in through an OAuth provider.
func (a *Service) providerSignIn(ctx context.Context, user *models.User, provider string) {
	a.audit(ctx, audit.Entry{
		Action: audit.LoginSucceeded, Actor: user.Key(),
		SubjectType: user.TableName(), SubjectID: user.Key(),
		Changes: map[string]any{"provider": provider},
	})
}

// audit records a sign-in or session event. A failure to record is logged, not answered:
// the trail must not decide whether someone may sign in.
func (a *Service) audit(ctx context.Context, entry audit.Entry) {
	if err := audit.Record(ctx, a.db, entry); err != nil {
		log.Ctx(ctx).Error().Err(err).Str("action", entry.Action).Msg("auth: could not record the audit entry")
	}
}

// upgradeHash re-hashes a password stored at a lower bcrypt cost, now that
// the plain text is at hand. A failure is not the caller's problem: the old
// hash still verifies.
func (a *Service) upgradeHash(ctx context.Context, user *models.User, plain string) {
	if !user.NeedsRehash() || user.SetPassword(plain) != nil {
		return
	}
	_ = a.db.WithContext(ctx).Model(user).Update("password", user.Password).Error
}

// Refresh spends a refresh token for a new pair. A token replayed after its
// rotation is the mark of a stolen token: the guard revokes its whole family
// (logged and recorded in the audit trail with the replaying address), and
// the event user.refresh_reused lets an application go further.
func (a *Service) Refresh(ctx context.Context, refreshToken, address string) (*Session, error) {
	claims, err := a.guard.RefreshClaims(refreshToken)
	if err != nil {
		return nil, ErrInvalidRefresh
	}

	var user models.User
	if err := a.db.WithContext(ctx).Where("id = ?", claims.Subject).Take(&user).Error; err != nil {
		return nil, ErrInvalidRefresh
	}
	// A refresh token signed before the last version bump (sign out
	// everywhere, password change) is dead even if its row survived.
	if claims.Version != user.TokenVersion {
		return nil, ErrInvalidRefresh
	}

	tokens, err := a.guard.RotateGrant(refreshToken, user.Role, user.TokenVersion)
	if errors.Is(err, jwt.ErrRaced) {
		return nil, ErrRefreshRaced
	}
	if errors.Is(err, jwt.ErrReused) {
		// No actor: whoever replayed it may be the thief or the owner.
		a.audit(ctx, audit.Entry{
			Action: audit.RefreshReused, SubjectType: user.TableName(), SubjectID: user.Key(), IP: address,
		})
		if a.events != nil {
			_ = a.events.Emit(ctx, "user.refresh_reused", map[string]any{"id": user.ID})
		}
		return nil, ErrInvalidRefresh
	}
	if err != nil {
		return nil, ErrInvalidRefresh
	}
	return &Session{User: &user, Tokens: tokens}, nil
}

// Logout signs out the login a refresh token belongs to. Only a token the
// guard accepts (signed by us, unexpired) is revoked and recorded, under the
// account it was issued to; a forged or expired token changes nothing.
func (a *Service) Logout(ctx context.Context, refreshToken, address string) {
	subject, err := a.guard.Subject(refreshToken)
	if err != nil || subject == "" {
		return
	}
	if err := a.guard.Revoke(refreshToken); err != nil {
		return
	}
	a.audit(ctx, audit.Entry{
		Action: audit.Logout, Actor: subject, SubjectType: models.User{}.TableName(), SubjectID: subject, IP: address,
	})
}

// LogoutAll signs the account out everywhere: every refresh token is revoked
// and the token version bumped, so the access tokens in flight stop working
// on their next request.
func (a *Service) LogoutAll(ctx context.Context, user *models.User) error {
	if err := a.revokeSessions(ctx, user); err != nil {
		return err
	}
	a.audit(ctx, audit.Entry{
		Action: audit.LogoutAll, Actor: user.Key(), SubjectType: user.TableName(), SubjectID: user.Key(),
	})
	return nil
}

// revokeSessions bumps the token version and revokes every refresh token.
func (a *Service) revokeSessions(ctx context.Context, user *models.User) error {
	if err := a.bumpVersion(ctx, user); err != nil {
		return err
	}
	return a.guard.RevokeAll(user.Key())
}

func (a *Service) bumpVersion(ctx context.Context, user *models.User) error {
	if err := a.db.WithContext(ctx).Model(&models.User{}).Where("id = ?", user.ID).
		Update("token_version", gorm.Expr("token_version + 1")).Error; err != nil {
		return err
	}
	return a.db.WithContext(ctx).Model(&models.User{}).Where("id = ?", user.ID).
		Select("token_version").Scan(&user.TokenVersion).Error
}

func (a *Service) ChangePassword(ctx context.Context, user *models.User, body request.ChangePassword) (jwt.Tokens, error) {
	if !user.CheckPassword(body.CurrentPassword) {
		return jwt.Tokens{}, validation.Failed("current_password", "This is not the current password.")
	}

	if err := user.SetPassword(body.NewPassword); err != nil {
		return jwt.Tokens{}, err
	}
	if err := a.db.WithContext(ctx).Model(user).Update("password", user.Password).Error; err != nil {
		return jwt.Tokens{}, err
	}
	if err := a.revokeSessions(ctx, user); err != nil {
		return jwt.Tokens{}, err
	}
	a.audit(ctx, audit.Entry{
		Action: audit.PasswordChanged, Actor: user.Key(), SubjectType: user.TableName(), SubjectID: user.Key(),
		Changes: map[string]any{"sessions_revoked": true},
	})

	return a.guard.IssueGrant(jwt.Grant{Subject: user.Key(), Role: user.Role, Version: user.TokenVersion})
}

func (a *Service) SignInWithProvider(ctx context.Context, external goth.User) (*Session, error) {
	email := normaliseEmail(external.Email)
	if email == "" {
		return nil, ErrNoProviderEmail
	}

	// An address the provider did not verify is refused before any lookup,
	// whether an account holds it or not: answering differently would tell
	// whoever controls such a provider account which addresses are registered
	// here, and creating an account from it would let anyone claim an address
	// they cannot read.
	if !providerVerifiedEmail(external) {
		return nil, ErrUnverifiedProvider
	}

	var user models.User
	err := a.db.WithContext(ctx).Where("email = ?", email).Take(&user).Error
	if err == nil {
		if !user.IsVerified() {
			// Nobody ever proved they read this mailbox, so the account may
			// have been opened by someone else with the address, waiting for
			// its owner to sign in with a provider (account pre-hijacking).
			// The provider proved ownership: the account is taken back before
			// anything opens, the unknown password replaced and every session
			// it had cut.
			if err := a.reclaim(ctx, &user); err != nil {
				return nil, err
			}
		}
		a.providerSignIn(ctx, &user, external.Provider)
		return a.session(&user)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	user = models.User{
		Name:  displayName(external, email),
		Email: email,
		Role:  models.RoleUser,
	}
	verified := time.Now()
	user.EmailVerifiedAt = &verified

	password, err := unguessable()
	if err != nil {
		return nil, err
	}
	if err := user.SetPassword(password); err != nil {
		return nil, err
	}
	if err := a.db.WithContext(ctx).Create(&user).Error; err != nil {
		return nil, err
	}
	a.providerSignIn(ctx, &user, external.Provider)
	return a.session(&user)
}

// reclaim hands an unverified account to the person a provider vouches for:
// a fresh unguessable password, the address marked verified, and every
// session the account had revoked.
func (a *Service) reclaim(ctx context.Context, user *models.User) error {
	password, err := unguessable()
	if err != nil {
		return err
	}
	if err := user.SetPassword(password); err != nil {
		return err
	}
	verified := time.Now()
	user.EmailVerifiedAt = &verified
	if err := a.db.WithContext(ctx).Model(user).Updates(map[string]any{
		"password":          user.Password,
		"email_verified_at": user.EmailVerifiedAt,
	}).Error; err != nil {
		return err
	}
	if err := a.revokeSessions(ctx, user); err != nil {
		return err
	}
	a.audit(ctx, audit.Entry{
		Action: audit.SessionsRevoked, SubjectType: user.TableName(), SubjectID: user.Key(),
		Changes: map[string]any{"reason": "provider_reclaim"},
	})
	return nil
}

func (a *Service) session(user *models.User) (*Session, error) {
	tokens, err := a.guard.IssueGrant(jwt.Grant{Subject: user.Key(), Role: user.Role, Version: user.TokenVersion})
	if err != nil {
		return nil, err
	}
	return &Session{User: user, Tokens: tokens}, nil
}

// providerVerifiedEmail reports whether the provider vouches for the address.
// GitHub sends no flag, but goth only ever returns a verified one there: the
// public profile email can only be chosen among verified addresses, and the
// fallback picks the primary address only when it is verified. Every other
// provider must say so in its profile (email_verified, verified_email or
// verified).
func providerVerifiedEmail(external goth.User) bool {
	if external.Provider == "github" {
		return true
	}
	for _, key := range []string{"email_verified", "verified_email", "verified"} {
		switch flag := external.RawData[key].(type) {
		case bool:
			if flag {
				return true
			}
		case string:
			if flag == "true" {
				return true
			}
		}
	}
	return false
}

func displayName(external goth.User, email string) string {
	for _, candidate := range []string{external.Name, external.NickName, external.FirstName} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	local, _, _ := strings.Cut(email, "@")
	return local
}

// burnHashes holds, per bcrypt cost, a hash of a random secret. Comparing an
// unknown account's password against the one at models.PasswordCost spends
// the time a real check spends, so the response time does not tell whether
// the email is registered.
var burnHashes sync.Map

func burnHash() []byte {
	cost := models.PasswordCost
	if hash, ok := burnHashes.Load(cost); ok {
		return hash.([]byte)
	}

	secret, err := unguessable()
	if err != nil {
		secret = "omega-burn-hash"
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(secret), cost)
	if err != nil {
		return nil
	}
	actual, _ := burnHashes.LoadOrStore(cost, hash)
	return actual.([]byte)
}

func burnPasswordCheck(plain string) {
	_ = bcrypt.CompareHashAndPassword(burnHash(), []byte(plain))
}

func unguessable() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func normaliseEmail(raw string) string { return strings.ToLower(strings.TrimSpace(raw)) }
