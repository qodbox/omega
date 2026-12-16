package auth

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/markbates/goth"
	"github.com/markbates/goth/providers/faux"
	"github.com/markbates/goth/providers/github"
)

// goth falls back to http.DefaultClient, which never times out: every
// provider gets the shared bounded client instead.
func TestEveryProviderUsesTheBoundedClient(t *testing.T) {
	if oauthClient.Timeout != OAuthTimeout || OAuthTimeout != 10*time.Second {
		t.Fatalf("oauth client timeout = %v, want 10s", oauthClient.Timeout)
	}
	social := Social{Key: "k", Secret: "s", Callback: "https://app.test/cb"}
	for name, build := range builders {
		provider := build(social)
		field := reflect.ValueOf(provider).Elem().FieldByName("HTTPClient")
		if !field.IsValid() {
			t.Fatalf("%s has no HTTPClient field", name)
		}
		if client, _ := field.Interface().(*http.Client); client != oauthClient {
			t.Errorf("%s does not use the bounded client", name)
		}
	}
}

type codeParams map[string]string

func (p codeParams) Get(key string) string { return p[key] }

// A provider whose token endpoint stops answering fails within the timeout
// instead of pinning the callback forever.
func TestAStalledTokenEndpointFailsWithinTheTimeout(t *testing.T) {
	release := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer stalled.Close()
	defer close(release)

	saved := oauthClient.Timeout
	oauthClient.Timeout = 100 * time.Millisecond
	defer func() { oauthClient.Timeout = saved }()

	provider := github.NewCustomisedURL("k", "s", "https://app.test/cb",
		stalled.URL+"/authorize", stalled.URL+"/token", stalled.URL+"/user", stalled.URL+"/emails")
	provider.HTTPClient = oauthClient

	session, err := provider.BeginAuth("state")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := session.Authorize(provider, codeParams{"code": "c"}); err == nil {
		t.Fatal("a stalled token endpoint did not fail")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the exchange took %v: the timeout did not apply", elapsed)
	}
}

// Outside local and testing the routes turn Secure on: the trip cookie then
// carries it, and is always HttpOnly and SameSite=Lax.
func TestTheOAuthTripCookieIsSecureWhenTheTransportIs(t *testing.T) {
	goth.ClearProviders()
	goth.UseProviders(&faux.Provider{})
	t.Cleanup(goth.ClearProviders)

	guard := New(Config{Secret: oauthTestSecret, Cookies: Cookies{Secure: true}})
	app := fiber.New()
	app.Get("/auth/:provider", func(c fiber.Ctx) error {
		if _, err := guard.BeginOAuth(c, c.Params("provider")); err != nil {
			return err
		}
		return c.SendStatus(fiber.StatusNoContent)
	})

	resp := send(t, app, "/auth/faux")
	for _, cookie := range resp.cookies {
		if cookie.Name == CookieOAuth {
			if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
				t.Fatalf("trip cookie = %+v, want Secure, HttpOnly, Lax", cookie)
			}
			return
		}
	}
	t.Fatal("no trip cookie was set")
}
