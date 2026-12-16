package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/markbates/goth"
	"github.com/markbates/goth/providers/faux"
)

// oauthTestSecret signs the trip cookies of this suite only, built at run
// time.
var oauthTestSecret = strings.Repeat("o", 40)

// requestCookie is a cookie as a browser sends it back. The attributes only
// matter on Set-Cookie; they are set so the request looks like the real one.
func requestCookie(name, value string) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
}

func oauthApp(t *testing.T) (*fiber.App, *Guard, *error) {
	t.Helper()
	goth.ClearProviders()
	goth.UseProviders(&faux.Provider{})
	t.Cleanup(goth.ClearProviders)

	guard := New(Config{Secret: oauthTestSecret})
	var completeErr error
	app := fiber.New()
	app.Get("/auth/:provider", func(c fiber.Ctx) error {
		target, err := guard.BeginOAuth(c, c.Params("provider"))
		if err != nil {
			return c.SendStatus(fiber.StatusBadRequest)
		}
		return c.Redirect().Status(fiber.StatusTemporaryRedirect).To(target)
	})
	app.Get("/auth/:provider/callback", func(c fiber.Ctx) error {
		user, err := guard.CompleteOAuth(c, c.Params("provider"))
		completeErr = err
		if err != nil {
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		return c.SendString(user.Provider + ":" + user.AccessToken)
	})
	return app, guard, &completeErr
}

// answer is a response already read and closed.
type answer struct {
	status   int
	body     string
	location string
	cookies  []*http.Cookie
}

func send(t *testing.T, app *fiber.App, target string, cookies ...*http.Cookie) answer {
	t.Helper()
	req := httptest.NewRequest(fiber.MethodGet, target, nil)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return answer{
		status:   resp.StatusCode,
		body:     string(body),
		location: resp.Header.Get(fiber.HeaderLocation),
		cookies:  resp.Cookies(),
	}
}

func begin(t *testing.T, app *fiber.App, target string) (string, *http.Cookie) {
	t.Helper()
	resp := send(t, app, target)
	if resp.status != fiber.StatusTemporaryRedirect {
		t.Fatalf("begin status = %d, want 307", resp.status)
	}

	location, err := url.Parse(resp.location)
	if err != nil {
		t.Fatal(err)
	}
	state := location.Query().Get("state")
	if len(state) < 40 {
		t.Fatalf("state %q is too short to be unguessable", state)
	}

	for _, cookie := range resp.cookies {
		if cookie.Name == CookieOAuth {
			if !cookie.HttpOnly {
				t.Error("the oauth trip cookie must be HttpOnly")
			}
			if cookie.SameSite != http.SameSiteLaxMode {
				t.Errorf("the oauth trip cookie is SameSite %v, want Lax", cookie.SameSite)
			}
			if cookie.Path != "/auth/faux" {
				t.Errorf("the oauth trip cookie path = %q, want /auth/faux", cookie.Path)
			}
			return state, cookie
		}
	}
	t.Fatal("begin set no oauth trip cookie")
	return "", nil
}

func TestOAuthRoundTripCompletesWithTheSameState(t *testing.T) {
	app, _, _ := oauthApp(t)
	state, cookie := begin(t, app, "/auth/faux")

	resp := send(t, app, "/auth/faux/callback?state="+url.QueryEscape(state), cookie)
	if resp.status != fiber.StatusOK || resp.body != "faux:access" {
		t.Fatalf("callback = %d %q, want 200 faux:access", resp.status, resp.body)
	}

	// The callback expires the cookie whatever the outcome.
	expired := false
	for _, set := range resp.cookies {
		if set.Name == CookieOAuth && set.MaxAge < 0 {
			expired = true
		}
	}
	if !expired {
		t.Fatal("the callback did not expire the oauth trip cookie")
	}
}

func TestOAuthCallbackRefusesAnotherState(t *testing.T) {
	app, _, completeErr := oauthApp(t)
	_, cookie := begin(t, app, "/auth/faux")

	resp := send(t, app, "/auth/faux/callback?state=forged", cookie)
	if resp.status != fiber.StatusUnauthorized {
		t.Fatalf("callback with a forged state = %d, want 401", resp.status)
	}
	if !errors.Is(*completeErr, ErrOAuthState) {
		t.Fatalf("error = %v, want ErrOAuthState", *completeErr)
	}
}

func TestOAuthCallbackWithoutTheCookieFails(t *testing.T) {
	app, _, completeErr := oauthApp(t)
	state, _ := begin(t, app, "/auth/faux")

	resp := send(t, app, "/auth/faux/callback?state="+url.QueryEscape(state))
	if resp.status != fiber.StatusUnauthorized || !errors.Is(*completeErr, ErrOAuthState) {
		t.Fatalf("callback from another browser = %d %v, want 401 ErrOAuthState", resp.status, *completeErr)
	}
}

func TestOAuthCallbackRefusesAForgedCookie(t *testing.T) {
	app, _, completeErr := oauthApp(t)
	state, cookie := begin(t, app, "/auth/faux")

	payload, _, _ := strings.Cut(cookie.Value, ".")
	forged := requestCookie(CookieOAuth, payload+".deadbeef")
	resp := send(t, app, "/auth/faux/callback?state="+url.QueryEscape(state), forged)
	if resp.status != fiber.StatusUnauthorized || !errors.Is(*completeErr, ErrOAuthState) {
		t.Fatalf("forged cookie = %d %v, want 401 ErrOAuthState", resp.status, *completeErr)
	}

	for _, value := range []string{"", "nodot", ".sig", "!!!." + "x"} {
		resp := send(t, app, "/auth/faux/callback?state=x", requestCookie(CookieOAuth, value))
		if resp.status != fiber.StatusUnauthorized {
			t.Fatalf("cookie %q = %d, want 401", value, resp.status)
		}
	}
}

func TestOAuthCallbackRefusesAnotherProvidersTrip(t *testing.T) {
	app, _, completeErr := oauthApp(t)
	other := &faux.Provider{}
	other.SetName("other")
	goth.UseProviders(other)

	state, cookie := begin(t, app, "/auth/faux")

	resp := send(t, app, "/auth/other/callback?state="+url.QueryEscape(state), cookie)
	if resp.status != fiber.StatusUnauthorized || !errors.Is(*completeErr, ErrOAuthState) {
		t.Fatalf("another provider's trip = %d %v, want 401 ErrOAuthState", resp.status, *completeErr)
	}
}

func TestOAuthCallbackRefusesAnExpiredTrip(t *testing.T) {
	app, guard, completeErr := oauthApp(t)

	session, _ := (&faux.Provider{}).BeginAuth("state")
	payload := encodeTrip(t, oauthTrip{Provider: "faux", State: "state", Expires: time.Now().Add(-time.Second).Unix(), Session: session.Marshal()})
	cookie := requestCookie(CookieOAuth, payload+"."+guard.Digest(oauthPurpose, payload))

	resp := send(t, app, "/auth/faux/callback?state=state", cookie)
	if resp.status != fiber.StatusUnauthorized || !errors.Is(*completeErr, ErrOAuthState) {
		t.Fatalf("expired trip = %d %v, want 401 ErrOAuthState", resp.status, *completeErr)
	}
}

func encodeTrip(t *testing.T, trip oauthTrip) string {
	t.Helper()
	encoded, err := json.Marshal(trip)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(encoded)
}

// A state chosen by the client is what a login CSRF needs: it is ignored, and
// the state sent to the provider is always one drawn by the server.
func TestOAuthIgnoresAStateTheCallerPassed(t *testing.T) {
	app, _, _ := oauthApp(t)

	state, _ := begin(t, app, "/auth/faux?state=chosen")
	if state == "chosen" {
		t.Fatal("the caller chose the oauth state")
	}
}

func TestOAuthUnknownProvider(t *testing.T) {
	app, _, completeErr := oauthApp(t)

	if resp := send(t, app, "/auth/nobody"); resp.status != fiber.StatusBadRequest {
		t.Fatalf("begin on an unknown provider = %d, want 400", resp.status)
	}
	if resp := send(t, app, "/auth/nobody/callback"); resp.status != fiber.StatusUnauthorized || *completeErr == nil {
		t.Fatalf("callback on an unknown provider = %d %v, want 401 and an error", resp.status, *completeErr)
	}
}
