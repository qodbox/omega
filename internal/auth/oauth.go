package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/markbates/goth"
)

// The round trip through a provider. The state that ties the callback to the
// browser that started the sign-in is drawn here, never read from the request,
// and it rides with the provider's session in a short signed HttpOnly cookie
// scoped to that provider's two routes. Nothing is kept in server memory: a
// flood of redirects costs no storage, and any replica can finish the trip.
const (
	CookieOAuth = "omega_oauth"
	OAuthTTL    = 10 * time.Minute

	oauthPurpose = "oauth-trip"
)

var (
	// ErrOAuthState is a callback that does not finish a sign-in this browser
	// started: no cookie, a forged or expired one, another provider's, or a
	// state that does not match.
	ErrOAuthState = errors.New("auth: this provider callback does not match a sign-in started here")

	// ErrStateMismatch is kept for callers that matched on it: it is the
	// same refusal.
	ErrStateMismatch = ErrOAuthState
)

type oauthTrip struct {
	Provider string `json:"p"`
	State    string `json:"s"`
	Expires  int64  `json:"x"`
	Session  string `json:"m"`
}

// BeginOAuth returns the provider's authorization URL for a state drawn here,
// and stores the trip in the browser. Whatever ?state= the request carries is
// ignored: a state chosen by the client is what a login CSRF needs.
func (g *Guard) BeginOAuth(c fiber.Ctx, name string) (string, error) {
	provider, err := goth.GetProvider(name)
	if err != nil {
		return "", err
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	state := base64.RawURLEncoding.EncodeToString(raw)

	session, err := provider.BeginAuth(state)
	if err != nil {
		return "", err
	}
	location, err := session.GetAuthURL()
	if err != nil {
		return "", err
	}

	encoded, err := json.Marshal(oauthTrip{
		Provider: name,
		State:    state,
		Expires:  time.Now().Add(OAuthTTL).Unix(),
		Session:  session.Marshal(),
	})
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(encoded)

	g.oauthCookie(c, oauthPath(c), payload+"."+g.Digest(oauthPurpose, payload), int(OAuthTTL.Seconds()))
	return location, nil
}

// CompleteOAuth finishes the trip BeginOAuth started in this browser: the
// cookie must be genuine, unexpired and made for this provider, and the state
// the provider sends back must be the one drawn for it. The cookie is spent
// whatever the outcome.
func (g *Guard) CompleteOAuth(c fiber.Ctx, name string) (goth.User, error) {
	raw := c.Cookies(CookieOAuth)
	g.oauthCookie(c, oauthPath(c), "", -1)

	payload, signature, found := strings.Cut(raw, ".")
	if !found || payload == "" {
		return goth.User{}, ErrOAuthState
	}
	if !g.MatchDigest(oauthPurpose, payload, signature) {
		return goth.User{}, ErrOAuthState
	}
	decoded, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return goth.User{}, ErrOAuthState
	}
	var trip oauthTrip
	if err := json.Unmarshal(decoded, &trip); err != nil {
		return goth.User{}, ErrOAuthState
	}
	if trip.Provider != name || !time.Now().Before(time.Unix(trip.Expires, 0)) {
		return goth.User{}, ErrOAuthState
	}
	returned := c.Query("state")
	if returned == "" || subtle.ConstantTimeCompare([]byte(returned), []byte(trip.State)) != 1 {
		return goth.User{}, ErrOAuthState
	}

	provider, err := goth.GetProvider(name)
	if err != nil {
		return goth.User{}, err
	}
	session, err := provider.UnmarshalSession(trip.Session)
	if err != nil {
		return goth.User{}, ErrOAuthState
	}
	if _, err := session.Authorize(provider, queryParams{c}); err != nil {
		return goth.User{}, err
	}
	return provider.FetchUser(session)
}

// oauthPath scopes the cookie to /…/auth/<provider>, which covers its
// callback and nothing else.
func oauthPath(c fiber.Ctx) string {
	return strings.TrimSuffix(c.Path(), "/callback")
}

// oauthCookie is Lax, not Strict: the provider brings the browser back with a
// cross-site top-level navigation, which a Strict cookie would not ride.
func (g *Guard) oauthCookie(c fiber.Ctx, path, value string, maxAge int) {
	k := g.cfg.Cookies
	cookie := &fiber.Cookie{
		Name:     CookieOAuth,
		Value:    value,
		Path:     path,
		Domain:   k.Domain,
		MaxAge:   maxAge,
		Secure:   k.Secure,
		HTTPOnly: true,
		SameSite: fiber.CookieSameSiteLaxMode,
	}
	if maxAge < 0 {
		cookie.Expires = time.Unix(0, 0)
	}
	c.Cookie(cookie)
}

// queryParams hands the provider what it reads from its callback (the code).
type queryParams struct{ c fiber.Ctx }

func (p queryParams) Get(key string) string { return p.c.Query(key) }
