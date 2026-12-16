package auth

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/markbates/goth"
	"github.com/markbates/goth/providers/discord"
	"github.com/markbates/goth/providers/facebook"
	"github.com/markbates/goth/providers/github"
	"github.com/markbates/goth/providers/gitlab"
	"github.com/markbates/goth/providers/google"
	"github.com/markbates/goth/providers/linkedin"
	"github.com/markbates/goth/providers/microsoftonline"
)

type Social struct {
	Name     string   `mapstructure:"name"`
	Key      string   `mapstructure:"key"`
	Secret   string   `mapstructure:"secret"`
	Callback string   `mapstructure:"callback"`
	Scopes   []string `mapstructure:"scopes"`
}

func (s Social) enabled() bool { return s.Key != "" && s.Secret != "" }

// oauthClient bounds the token exchange and the profile fetch of a social
// sign-in. goth falls back to http.DefaultClient, which never times out: a
// provider that stops answering would pin one goroutine and one connection per
// callback, and a script replaying callbacks would pile them up.
var oauthClient = &http.Client{Timeout: OAuthTimeout}

// OAuthTimeout bounds one call to a provider (token exchange, profile).
const OAuthTimeout = 10 * time.Second

var builders = map[string]func(Social) goth.Provider{
	"google": func(s Social) goth.Provider {
		p := google.New(s.Key, s.Secret, s.Callback, s.scopesOr("email", "profile")...)
		p.HTTPClient = oauthClient
		return p
	},
	"github": func(s Social) goth.Provider {
		p := github.New(s.Key, s.Secret, s.Callback, s.scopesOr("user:email")...)
		p.HTTPClient = oauthClient
		return p
	},
	"gitlab": func(s Social) goth.Provider {
		p := gitlab.New(s.Key, s.Secret, s.Callback, s.scopesOr("read_user")...)
		p.HTTPClient = oauthClient
		return p
	},
	"microsoftonline": func(s Social) goth.Provider {
		p := microsoftonline.New(s.Key, s.Secret, s.Callback, s.scopesOr("openid", "email", "profile")...)
		p.HTTPClient = oauthClient
		return p
	},
	"facebook": func(s Social) goth.Provider {
		p := facebook.New(s.Key, s.Secret, s.Callback, s.scopesOr("email")...)
		p.HTTPClient = oauthClient
		return p
	},
	"discord": func(s Social) goth.Provider {
		p := discord.New(s.Key, s.Secret, s.Callback, s.scopesOr(discord.ScopeIdentify, discord.ScopeEmail)...)
		p.HTTPClient = oauthClient
		return p
	},
	"linkedin": func(s Social) goth.Provider {
		p := linkedin.New(s.Key, s.Secret, s.Callback, s.scopesOr("r_liteprofile", "r_emailaddress")...)
		p.HTTPClient = oauthClient
		return p
	},
}

func (s Social) scopesOr(defaults ...string) []string {
	if len(s.Scopes) > 0 {
		return s.Scopes
	}
	return defaults
}

func UseProviders(socials []Social) ([]string, error) {
	var (
		providers []goth.Provider
		names     []string
	)

	for _, social := range socials {
		social.Name = strings.ToLower(strings.TrimSpace(social.Name))
		if !social.enabled() {
			continue
		}

		build, ok := builders[social.Name]
		if !ok {
			return nil, fmt.Errorf("auth: unknown provider %q (known: %s)", social.Name, strings.Join(known(), ", "))
		}
		if social.Callback == "" {
			return nil, fmt.Errorf("auth: provider %q has no callback URL", social.Name)
		}

		providers = append(providers, build(social))
		names = append(names, social.Name)
	}

	goth.ClearProviders()
	goth.UseProviders(providers...)

	sort.Strings(names)
	return names, nil
}

func known() []string {
	names := make([]string, 0, len(builders))
	for name := range builders {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
