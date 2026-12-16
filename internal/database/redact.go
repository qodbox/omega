package database

import (
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// redacted replaces a credential in a log line or an error message.
const redacted = "[REDACTED]"

// keyValuePassword finds the password of a libpq key/value DSN, quoted or not.
var keyValuePassword = regexp.MustCompile(`(?i)(?:^|\s)password\s*=\s*('(?:[^'\\]|\\.)*'|\S+)`)

// connectionSecrets lists the credentials of a connection: the configured
// password and the one written inside a hand-written DSN, in the forms the
// supported drivers accept (URL, libpq key/value, MySQL user:pass@...).
func connectionSecrets(conn Connection) []string {
	secrets := []string{}
	add := func(secret string) {
		if secret != "" {
			secrets = append(secrets, secret)
		}
	}
	add(conn.Password)
	if conn.Password != "" {
		// The quoted form postgresDSN may write, in case a driver echoes it.
		add(pgValue(conn.Password))
	}

	dsn := conn.DSN
	if dsn == "" {
		return withQuotedForms(secrets)
	}
	if strings.Contains(dsn, "://") {
		if parsed, err := url.Parse(dsn); err == nil {
			if password, ok := parsed.User.Password(); ok {
				add(password)
				add(url.QueryEscape(password))
				add(url.PathEscape(password))
			}
			add(parsed.Query().Get("password"))
		}
	}
	for _, match := range keyValuePassword.FindAllStringSubmatch(dsn, -1) {
		value := match[1]
		add(value)
		if len(value) >= 2 && strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'") {
			inner := value[1 : len(value)-1]
			add(inner)
			add(strings.NewReplacer(`\'`, `'`, `\\`, `\`).Replace(inner))
		}
	}
	add(mysqlPassword(dsn))
	return withQuotedForms(secrets)
}

// withQuotedForms adds the form each secret takes once an error message
// quotes it with %q (backslashes doubled, quotes escaped).
func withQuotedForms(secrets []string) []string {
	out := append([]string(nil), secrets...)
	for _, secret := range secrets {
		quoted := strconv.Quote(secret)
		if inner := quoted[1 : len(quoted)-1]; inner != secret {
			out = append(out, inner)
		}
	}
	return out
}

// mysqlPassword reads the password of a go-sql-driver DSN
// ([user[:password]@][net[(addr)]]/dbname[?params]) the way the driver does:
// the last "/" ends the address, the last "@" before it ends the
// credentials, and the first ":" in them separates user and password.
func mysqlPassword(dsn string) string {
	if strings.Contains(dsn, "://") {
		return ""
	}
	slash := strings.LastIndex(dsn, "/")
	if slash < 0 {
		return ""
	}
	at := strings.LastIndex(dsn[:slash], "@")
	if at < 0 {
		return ""
	}
	_, password, found := strings.Cut(dsn[:at], ":")
	if !found {
		return ""
	}
	return password
}

// redact removes every secret from text, the longest first so that a secret
// containing another is not left half visible.
func redact(text string, secrets []string) string {
	if len(secrets) == 0 || text == "" {
		return text
	}
	ordered := append([]string(nil), secrets...)
	sort.SliceStable(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	for _, secret := range ordered {
		text = strings.ReplaceAll(text, secret, redacted)
	}
	return text
}

// redactedError carries a cleaned message while keeping the original error
// reachable for errors.Is / errors.As. Printing it never shows a secret.
type redactedError struct {
	message string
	err     error
}

func (e *redactedError) Error() string { return e.message }

func (e *redactedError) Unwrap() error { return e.err }

// redactError returns err unchanged when its message holds no secret, and an
// error whose message is cleaned otherwise.
func redactError(err error, secrets []string) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	clean := redact(message, secrets)
	if clean == message {
		return err
	}
	return &redactedError{message: clean, err: err}
}
