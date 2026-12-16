package kernel

import (
	"net/url"
	"strings"

	"github.com/gofiber/fiber/v3"

	"omega/internal/auth"
)

// Redacted replaces a sensitive value in a request log.
const Redacted = "REDACTED"

// redactedParams are the query parameters a request log must never carry:
// bearer tokens passed in a URL (an EventSource cannot send a header), OAuth
// codes and states, reset and verification tokens, signatures, keys.
// Names are compared in lower case.
var redactedParams = map[string]bool{
	"token": true, "access_token": true, "refresh_token": true, "id_token": true,
	"code": true, "state": true, "password": true, "secret": true, "key": true,
	"signature": true, "sig": true, "client_secret": true, "apikey": true,
	"otp": true, "ticket": true, "session": true, "session_id": true,
	"x-amz-signature": true, "x-amz-credential": true, "x-amz-security-token": true,
	"jwt": true, "auth": true, "authorization": true, "passwd": true, "pwd": true,
	"auth_code": true, "authorization_code": true, "otp_code": true, "verification_code": true,
	"reset_code": true, "device_code": true, "user_code": true, "samlresponse": true,
}

// redactedSuffixes widen the list to any parameter named like a credential
// (reset_token, api_key, webhook_secret, new_password, url_signature,
// aws_credentials, code_verifier, client_assertion, passphrase...).
var redactedSuffixes = []string{
	"token", "secret", "password", "passphrase", "_key", "-key", "signature",
	"credential", "credentials", "verifier", "assertion",
}

// nestedURLParams carry an address (where to go after signing in): the
// parameters of that address are redacted in turn, so
// ?redirect=/callback%3Ftoken%3D... does not log the token.
var nestedURLParams = map[string]bool{
	"redirect": true, "redirect_to": true, "redirect_uri": true, "next": true,
	"return_to": true, "returnto": true, "callback": true,
}

func sensitiveParam(name string) bool {
	lower := strings.ToLower(name)
	if redactedParams[lower] {
		return true
	}
	for _, suffix := range redactedSuffixes {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	// camelCase keys (accessKey, privateKey, apiKey): "Key" after a lower
	// case letter. Plain words ending in "key" (monkey, hotkey) are kept.
	if n := len(name); n > 3 && strings.HasSuffix(name, "Key") {
		before := name[n-4]
		return before >= 'a' && before <= 'z' || before >= '0' && before <= '9'
	}
	return false
}

// loggedURL is the path of the request with the values of its sensitive
// query parameters replaced by Redacted.
func loggedURL(c fiber.Ctx) string {
	return RedactURL(c.Path(), string(c.Request().URI().QueryString()))
}

// RedactURL is what a log line shows of a request: the path, then the query
// with the values of its sensitive parameters replaced by Redacted. Names and
// order are kept, so the line still tells which parameters were sent.
func RedactURL(path, query string) string {
	if query == "" {
		return path
	}
	return path + "?" + redactQuery(query)
}

func redactQuery(query string) string {
	parts := strings.Split(query, "&")
	for i, part := range parts {
		rawName, rawValue, found := strings.Cut(part, "=")
		name, err := url.QueryUnescape(rawName)
		if err != nil {
			name = rawName
		}
		switch {
		case sensitiveParam(name):
			// A bare name (?token) carries no value; a value goes.
			if found {
				parts[i] = rawName + "=" + Redacted
			}
		case found && nestedURLParams[strings.ToLower(name)]:
			parts[i] = rawName + "=" + redactNested(rawValue)
		}
	}
	return strings.Join(parts, "&")
}

// redactNested redacts the query of an address carried, escaped, in a
// parameter. A value that does not decode is dropped whole: it cannot be
// checked.
func redactNested(raw string) string {
	decoded, err := url.QueryUnescape(raw)
	if err != nil {
		return Redacted
	}
	path, query, found := strings.Cut(decoded, "?")
	if !found {
		return raw
	}
	return url.QueryEscape(path + "?" + redactQuery(query))
}

// actorOf is the signed-in account behind a request, for the request log: an
// action can then be traced to whoever did it. Empty for a visitor.
func actorOf(c fiber.Ctx) string {
	if claims, ok := auth.ClaimsOf(c); ok {
		return claims.Subject
	}
	return ""
}
