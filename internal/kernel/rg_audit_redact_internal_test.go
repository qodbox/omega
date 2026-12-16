package kernel

import "testing"

// Every credential-like parameter the audit asked about (token, code, state,
// password, secret, key, signature) is redacted, alone, prefixed, suffixed
// and in camelCase, and so are the OAuth/PKCE/SAML ones; ordinary
// parameters, including words that merely end in "key" or "code", are kept.
func TestRgAuditRedactCoversCredentialParams(t *testing.T) {
	redacted := []string{
		"token", "code", "state", "password", "secret", "key", "signature",
		"Token", "CODE", "State",
		"access_token", "refresh_token", "id_token", "reset_token", "accessToken", "resetToken",
		"new_password", "currentPassword", "passwd", "pwd", "passphrase",
		"client_secret", "clientSecret", "webhook_secret",
		"api_key", "api-key", "apikey", "apiKey", "accessKey", "privateKey", "secretKey", "x2Key",
		"sig", "url_signature", "X-Amz-Signature", "X-Amz-Credential", "aws_credentials",
		"auth_code", "authorization_code", "device_code", "user_code", "otp", "otp_code",
		"code_verifier", "client_assertion", "SAMLResponse", "jwt", "auth", "authorization",
		"session", "session_id", "ticket",
	}
	for _, name := range redacted {
		if got := RedactURL("/p", name+"=s3cr3t-value"); got != "/p?"+name+"="+Redacted {
			t.Errorf("%s: %q", name, got)
		}
	}

	kept := []string{
		"page", "sort", "filter[name]", "email", "channels", "monkey", "hotkey", "Turnkey",
		"country_code", "currency", "statement", "keyword", "include", "per_page",
	}
	for _, name := range kept {
		if got := RedactURL("/p", name+"=plain"); got != "/p?"+name+"=plain" {
			t.Errorf("%s redacted: %q", name, got)
		}
	}

	// Several parameters, escaped names and a nested redirect together.
	got := RedactURL("/api/auth/github/callback",
		"code=c&state=s&%63ode_verifier=v&redirect_uri=%2Fdone%3Faccess_token%3Dt&page=1")
	want := "/api/auth/github/callback?code=REDACTED&state=REDACTED&%63ode_verifier=REDACTED" +
		"&redirect_uri=%2Fdone%3Faccess_token%3DREDACTED&page=1"
	if got != want {
		t.Errorf("combined:\n got %q\nwant %q", got, want)
	}
}
