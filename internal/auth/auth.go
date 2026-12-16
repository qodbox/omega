package auth

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/golang-jwt/jwt/v5"

	"omega/internal/audit"
)

const (
	LocalsUser   = "auth_user"
	LocalsClaims = "auth_claims"
)

type Store interface {
	Save(id, subject string, expires time.Time) error
	Exists(id string) (bool, error)
	Revoke(id string) error
	RevokeSubject(subject string) error
	Purge(now time.Time) error
}

type Loader func(subject string) (any, error)

// Versioned is a loaded user that carries a token version. An access token
// signed with another version is refused, so bumping it signs the account out
// everywhere at once.
type Versioned interface {
	AuthVersion() uint64
}

// Roled is a loaded user that carries its current role. The guard reads the
// role from the user rather than trusting the one frozen in the token, so a
// demotion takes effect on the next request.
type Roled interface {
	AuthRole() string
}

type Config struct {
	Secret string

	// PreviousSecret is the signing secret being rotated out: tokens it signed
	// are still accepted, new ones are always signed with Secret. Empty
	// outside a rotation (AUTH_SECRET_PREVIOUS).
	PreviousSecret string

	// Issuer is signed into every token as iss and required on every token
	// read. Empty signs and checks no issuer.
	Issuer string

	AccessTTL  time.Duration
	RefreshTTL time.Duration

	// MaxSession caps how long one login lives, rotations included: past it
	// the refresh token is refused and the holder signs in again. Each
	// rotation otherwise restarts a RefreshTTL window, and a session kept warm
	// would never end. Zero means DefaultMaxSession; negative turns the cap
	// off.
	MaxSession time.Duration

	Loader Loader
	Store  Store

	// Cookies configures the cookie transport. Off by default here; the
	// application turns it on from config/auth.yaml.
	Cookies Cookies

	// ReuseGrace is how long after a rotation the same refresh token may be
	// replayed without being treated as stolen. Zero is strict. A replay inside
	// the grace is still refused; it just does not revoke the family.
	ReuseGrace time.Duration

	// OnReuse is told when a rotated refresh token comes back, after its family
	// has been revoked. Log it: it is a security event.
	OnReuse func(subject, family string)
}

type Guard struct {
	cfg    Config
	secret []byte

	// previous is the secret being rotated out (nil outside a rotation): what
	// it signed is still read, nothing is signed with it.
	previous []byte
}

type Tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
}

// Grant is what a token pair is signed for.
type Grant struct {
	Subject string
	Role    string

	// Version is the account's current token version.
	Version uint64

	// Family is the login chain the refresh token joins. Empty starts one.
	Family string

	// Since is when the family started (the sign-in). Zero means now.
	Since time.Time
}

// DefaultMaxSession is the absolute lifetime of a login when the
// configuration does not set one.
const DefaultMaxSession = 90 * 24 * time.Hour

func New(cfg Config) *Guard {
	if cfg.AccessTTL <= 0 {
		cfg.AccessTTL = 15 * time.Minute
	}
	if cfg.RefreshTTL <= 0 {
		cfg.RefreshTTL = 30 * 24 * time.Hour
	}
	if cfg.MaxSession == 0 {
		cfg.MaxSession = DefaultMaxSession
	}
	guard := &Guard{cfg: cfg, secret: []byte(cfg.Secret)}
	if previous := strings.TrimSpace(cfg.PreviousSecret); previous != "" && previous != cfg.Secret {
		guard.previous = []byte(previous)
	}
	return guard
}

// Issue signs a fresh pair, reading the token version through the Loader.
func (g *Guard) Issue(subject, role string) (Tokens, error) {
	return g.IssueGrant(Grant{Subject: subject, Role: role, Version: g.versionOf(subject)})
}

// IssueGrant signs a fresh pair for an explicit grant.
func (g *Guard) IssueGrant(grant Grant) (Tokens, error) {
	now := time.Now()

	id, err := randomID()
	if err != nil {
		return Tokens{}, err
	}
	family := grant.Family
	if family == "" {
		family = id
	}

	// The access token names its login family too: once the family is
	// revoked (sign-out, a replayed refresh token) the access token is
	// refused on its next request rather than at its expiry.
	access, err := Sign(g.secret, Claims{
		Kind:    KindAccess,
		Role:    grant.Role,
		Version: grant.Version,
		Family:  family,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    g.cfg.Issuer,
			Subject:   grant.Subject,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(g.cfg.AccessTTL)),
		},
	})
	if err != nil {
		return Tokens{}, err
	}

	expires := now.Add(g.cfg.RefreshTTL)

	since := grant.Since
	if since.IsZero() || since.After(now) {
		since = now
	}
	if g.cfg.MaxSession > 0 {
		end := since.Add(g.cfg.MaxSession)
		if !end.After(now) {
			return Tokens{}, ErrExpired
		}
		if end.Before(expires) {
			expires = end
		}
	}

	refresh, err := Sign(g.secret, Claims{
		Kind:    KindRefresh,
		Family:  family,
		Since:   since.Unix(),
		Version: grant.Version,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    g.cfg.Issuer,
			Subject:   grant.Subject,
			ID:        id,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expires),
		},
	})
	if err != nil {
		return Tokens{}, err
	}

	if err := g.save(id, grant.Subject, family, expires); err != nil {
		return Tokens{}, err
	}

	return Tokens{
		AccessToken:  access,
		RefreshToken: refresh,
		TokenType:    "Bearer",
		ExpiresIn:    int(g.cfg.AccessTTL.Seconds()),
	}, nil
}

func (g *Guard) save(id, subject, family string, expires time.Time) error {
	switch store := g.cfg.Store.(type) {
	case nil:
		return nil
	case FamilyStore:
		return store.SaveFamily(id, subject, family, expires)
	default:
		return store.Save(id, subject, expires)
	}
}

// AccessTTL is how long an access token lives.
func (g *Guard) AccessTTL() time.Duration { return g.cfg.AccessTTL }

// RefreshTTL is how long a refresh token lives.
func (g *Guard) RefreshTTL() time.Duration { return g.cfg.RefreshTTL }

// Rotate spends a refresh token and signs a new pair in the same family.
func (g *Guard) Rotate(raw, role string) (Tokens, error) {
	return g.rotate(raw, func(subject string) Grant {
		return Grant{Subject: subject, Role: role, Version: g.versionOf(subject)}
	})
}

// RotateGrant is Rotate for a caller that already loaded the account.
func (g *Guard) RotateGrant(raw, role string, version uint64) (Tokens, error) {
	return g.rotate(raw, func(subject string) Grant {
		return Grant{Subject: subject, Role: role, Version: version}
	})
}

// ErrRaced refuses a refresh token spent moments ago, inside the reuse grace:
// two tabs refreshed together and the other one won. The replay gets nothing,
// but the family survives, and the caller keeps the cookies the winner set.
// It wraps ErrSignature: to a caller that does not tell the two apart it is
// the same refusal.
var ErrRaced = fmt.Errorf("auth: this refresh token was rotated moments ago: %w", ErrSignature)

func (g *Guard) rotate(raw string, grant func(subject string) Grant) (Tokens, error) {
	claims, err := g.verify(raw, KindRefresh)
	if err != nil {
		return Tokens{}, err
	}

	since := loginStart(claims)
	if g.cfg.MaxSession > 0 && !since.IsZero() && !time.Now().Before(since.Add(g.cfg.MaxSession)) {
		return Tokens{}, ErrExpired
	}

	family := claims.Family
	switch store := g.cfg.Store.(type) {
	case nil:
	case FamilyStore:
		family, err = g.consume(store, claims)
	default:
		family, err = spend(store, claims.ID)
	}
	if err != nil {
		return Tokens{}, err
	}

	next := grant(claims.Subject)
	next.Family = family
	next.Since = since
	return g.IssueGrant(next)
}

// loginStart is when the login began. It travels in the signed token; a
// token signed before the claim existed counts from its own issue.
func loginStart(claims Claims) time.Time {
	switch {
	case claims.Since > 0:
		return time.Unix(claims.Since, 0)
	case claims.IssuedAt != nil:
		return claims.IssuedAt.Time
	}
	return time.Time{}
}

// consume spends a refresh token of a family-aware store and answers the
// family the next pair belongs to. A token spent twice outside the grace
// revokes its whole family.
func (g *Guard) consume(store FamilyStore, claims Claims) (string, error) {
	live, usedAt, err := store.Consume(claims.ID, time.Now())
	switch {
	case errors.Is(err, ErrReused):
		if g.cfg.ReuseGrace > 0 && time.Since(usedAt) <= g.cfg.ReuseGrace {
			return "", ErrRaced
		}
		if err := store.RevokeFamily(live); err != nil {
			return "", err
		}
		if g.cfg.OnReuse != nil {
			g.cfg.OnReuse(claims.Subject, live)
		}
		return "", ErrReused
	case errors.Is(err, ErrUnknownToken):
		return "", ErrSignature
	case err != nil:
		return "", err
	}
	return live, nil
}

// spend retires a token of a plain store, which knows no families.
func spend(store Store, id string) (string, error) {
	live, err := store.Exists(id)
	if err != nil {
		return "", err
	}
	if !live {
		return "", ErrSignature
	}
	return "", store.Revoke(id)
}

// Revoke signs out the login a refresh token belongs to: with a FamilyStore
// the whole chain goes, so an older token of the same login cannot revive it.
func (g *Guard) Revoke(raw string) error {
	claims, err := g.verify(raw, KindRefresh)
	if err != nil {
		return err
	}
	switch store := g.cfg.Store.(type) {
	case nil:
		return nil
	case FamilyStore:
		family := claims.Family
		if family == "" {
			family = claims.ID
		}
		return store.RevokeFamily(family)
	default:
		return store.Revoke(claims.ID)
	}
}

func (g *Guard) RevokeAll(subject string) error {
	if g.cfg.Store == nil {
		return nil
	}
	return g.cfg.Store.RevokeSubject(subject)
}

func (g *Guard) Subject(raw string) (string, error) {
	claims, err := g.verify(raw, KindRefresh)
	return claims.Subject, err
}

// Required refuses a request without a valid access token. With a Loader, the
// account is loaded once here (and cached for User): an access token whose
// version is stale, or whose account is gone, is refused immediately.
func (g *Guard) Required() fiber.Handler {
	return func(c fiber.Ctx) error {
		if err := g.Authenticate(c); err != nil {
			return err
		}
		return c.Next()
	}
}

// Authenticate is what Required checks, for a handler that decides itself
// what happens next. It answers the error Required would send: 401, or 403
// for a cookie-authenticated unsafe request without its CSRF token.
func (g *Guard) Authenticate(c fiber.Ctx) error {
	claims, err := g.authenticate(c)
	if err != nil {
		return refuse(err)
	}
	if err := g.admit(c, claims); err != nil {
		return refuse(err)
	}
	return nil
}

func (g *Guard) Optional() fiber.Handler {
	return func(c fiber.Ctx) error {
		if claims, err := g.authenticate(c); err == nil {
			if g.admit(c, claims) != nil {
				c.Locals(LocalsClaims, nil)
				c.Locals(LocalsUser, nil)
				c.Locals(LocalsTransport, nil)
			}
		}
		return c.Next()
	}
}

// admit records the claims, then checks them against the stored account.
// Once admitted, the account is the request's audit actor.
func (g *Guard) admit(c fiber.Ctx, claims Claims) error {
	if err := g.check(c, claims); err != nil {
		return err
	}
	actor := audit.Actor{ID: claims.Subject, IP: c.IP()}
	c.Locals(audit.ActorKey, actor)
	c.SetContext(audit.WithActor(c.Context(), actor))
	return nil
}

func (g *Guard) check(c fiber.Ctx, claims Claims) error {
	c.Locals(LocalsClaims, claims)
	if g.cfg.Loader == nil {
		return nil
	}

	user := g.User(c)
	if user == nil {
		return ErrRevoked
	}
	if versioned, ok := user.(Versioned); ok && versioned.AuthVersion() != claims.Version {
		return ErrRevoked
	}
	if roled, ok := user.(Roled); ok && roled.AuthRole() != claims.Role {
		claims.Role = roled.AuthRole()
		c.Locals(LocalsClaims, claims)
	}
	return g.familyLive(claims)
}

// FamilyChecker is a Store that can tell whether a login family still has a
// refresh token on record. With one, an access token whose family was
// revoked is refused at once: signing out ends the access token too.
type FamilyChecker interface {
	LiveFamily(family string, now time.Time) (bool, error)
}

func (g *Guard) familyLive(claims Claims) error {
	if claims.Family == "" {
		return nil
	}
	checker, ok := g.cfg.Store.(FamilyChecker)
	if !ok {
		return nil
	}
	live, err := checker.LiveFamily(claims.Family, time.Now())
	if err != nil {
		return err
	}
	if !live {
		return ErrRevoked
	}
	return nil
}

func (g *Guard) versionOf(subject string) uint64 {
	if g.cfg.Loader == nil {
		return 0
	}
	user, err := g.cfg.Loader(subject)
	if err != nil {
		return 0
	}
	if versioned, ok := user.(Versioned); ok {
		return versioned.AuthVersion()
	}
	return 0
}

func (g *Guard) Roles(roles ...string) fiber.Handler {
	allowed := make(map[string]bool, len(roles))
	for _, role := range roles {
		allowed[role] = true
	}

	return func(c fiber.Ctx) error {
		claims, ok := c.Locals(LocalsClaims).(Claims)
		if !ok {
			return fiber.NewError(fiber.StatusUnauthorized, "Authentication required.")
		}
		if !allowed[claims.Role] {
			return fiber.NewError(fiber.StatusForbidden, "This role may not access this resource.")
		}
		return c.Next()
	}
}

// authenticate reads the access token: from the Authorization header first
// (bearer mode, no CSRF check), then from the omega_access cookie (cookie
// mode, CSRF checked on unsafe methods).
func (g *Guard) authenticate(c fiber.Ctx) (Claims, error) {
	transport := TransportBearer
	raw := bearer(c)

	if raw == "" && g.cfg.Cookies.Enabled {
		raw = c.Cookies(CookieAccess)
		transport = TransportCookie
	}
	if raw == "" {
		return Claims{}, ErrMalformed
	}

	claims, err := g.verify(raw, KindAccess)
	if err != nil {
		return claims, err
	}

	if transport == TransportCookie && Unsafe(c.Method()) {
		if err := CheckCSRF(c); err != nil {
			return Claims{}, err
		}
	}

	c.Locals(LocalsTransport, transport)
	return claims, nil
}

func (g *Guard) User(c fiber.Ctx) any {
	if loaded := c.Locals(LocalsUser); loaded != nil {
		return loaded
	}

	claims, ok := ClaimsOf(c)
	if !ok || g.cfg.Loader == nil {
		return nil
	}

	user, err := g.cfg.Loader(claims.Subject)
	if err != nil || user == nil {
		return nil
	}

	c.Locals(LocalsUser, user)
	return user
}

func Fingerprint(c fiber.Ctx) string {
	raw := bearer(c)
	if raw == "" {
		return ""
	}

	signature := raw[strings.LastIndexByte(raw, '.')+1:]
	if len(signature) < 16 {
		return ""
	}
	return signature[:16]
}

func ClaimsOf(c fiber.Ctx) (Claims, bool) {
	claims, ok := c.Locals(LocalsClaims).(Claims)
	return claims, ok
}

func bearer(c fiber.Ctx) string {
	raw := strings.TrimSpace(c.Get(fiber.HeaderAuthorization))

	for range 2 {
		if len(raw) > 7 && strings.EqualFold(raw[:7], "bearer ") {
			raw = strings.TrimSpace(raw[7:])
		}
	}

	if strings.ContainsAny(raw, " \t") {
		return ""
	}
	return raw
}

func refuse(err error) error {
	switch {
	case errors.Is(err, ErrCSRF):
		return fiber.NewError(fiber.StatusForbidden, CSRFMessage)
	case errors.Is(err, ErrExpired), errors.Is(err, ErrRevoked):
		return fiber.NewError(fiber.StatusUnauthorized, "Token expired.")
	default:
		return fiber.NewError(fiber.StatusUnauthorized, "Authentication required.")
	}
}

func randomID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}
