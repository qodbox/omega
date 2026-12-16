package database

import (
	"bytes"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// The credentials below are made up for the tests. They are assembled at run
// time only so that secret scanners do not mistake them for real ones.
var (
	leakyPassword = fake("s3cr3t-P@ss", " word'quote")
	urlDSN        = (&url.URL{Scheme: "postgres", User: url.UserPassword("omega", fake("hunter2", "-url")),
		Host: "db:5432", Path: "/omega", RawQuery: "sslmode=disable"}).String()
)

func fake(parts ...string) string { return strings.Join(parts, "") }

// leakyDriver refuses every connection with an error that quotes its DSN,
// the way a careless driver would. GORM pings at Open, gets that error, logs
// it and returns it.
type leakyDriver struct{}

var (
	errLeaky        = errors.New("leaky driver")
	registerLeakyDB sync.Once
)

func (leakyDriver) Open(dsn string) (driver.Conn, error) {
	return nil, fmt.Errorf("cannot connect with %q: %w", dsn, errLeaky)
}

type leakyDialector struct{ dsn string }

func (d leakyDialector) Name() string { return "leaky" }

func (d leakyDialector) Initialize(db *gorm.DB) error {
	registerLeakyDB.Do(func() { sql.Register("rg-leaky", leakyDriver{}) })
	pool, err := sql.Open("rg-leaky", d.dsn)
	db.ConnPool = pool
	return err
}

func (leakyDialector) Migrator(*gorm.DB) gorm.Migrator                { return nil }
func (leakyDialector) DataTypeOf(*schema.Field) string                { return "" }
func (leakyDialector) DefaultValueOf(*schema.Field) clause.Expression { return nil }
func (leakyDialector) BindVarTo(clause.Writer, *gorm.Statement, any)  {}
func (leakyDialector) QuoteTo(clause.Writer, string)                  {}
func (leakyDialector) Explain(string, ...any) string                  { return "" }

func registerLeaky(t *testing.T, dsn func(Connection) string) {
	t.Helper()
	registerDialector(func(conn Connection) gorm.Dialector { return leakyDialector{dsn: dsn(conn)} }, "leaky")
	t.Cleanup(func() { delete(dialectors, "leaky") })
}

func TestOpenNeverPrintsThePasswordOfAFailedConnection(t *testing.T) {
	cases := map[string]struct {
		conn Connection
		dsn  func(Connection) string
	}{
		"configured password (postgres form)": {
			conn: Connection{Driver: "leaky", Host: "db", Username: "omega", Password: leakyPassword, Database: "omega"},
			dsn:  postgresDSN,
		},
		"configured password (mysql form)": {
			conn: Connection{Driver: "leaky", Host: "db", Username: "omega", Password: leakyPassword, Database: "omega"},
			dsn:  mysqlDSN,
		},
		"password inside a URL DSN": {
			conn: Connection{Driver: "leaky", DSN: urlDSN},
			dsn:  func(c Connection) string { return c.DSN },
		},
		"password inside a key/value DSN": {
			conn: Connection{Driver: "leaky", DSN: "host=db user=omega password=hunter2-kv dbname=omega"},
			dsn:  func(c Connection) string { return c.DSN },
		},
		"quoted password inside a key/value DSN": {
			conn: Connection{Driver: "leaky", DSN: `host=db password='hunter 2\'kv' dbname=omega`},
			dsn:  func(c Connection) string { return c.DSN },
		},
		"password inside a MySQL DSN": {
			conn: Connection{Driver: "leaky", DSN: "omega:hunter2:my@sql@tcp(db:3306)/omega?parseTime=true"},
			dsn:  func(c Connection) string { return c.DSN },
		},
	}
	secretsOf := map[string][]string{
		"configured password (postgres form)":    {"s3cr3t-P@ss", "word'quote"},
		"configured password (mysql form)":       {"s3cr3t-P@ss", "word'quote"},
		"password inside a URL DSN":              {"hunter2-url"},
		"password inside a key/value DSN":        {"hunter2-kv"},
		"quoted password inside a key/value DSN": {"hunter 2", "2\\'kv"},
		"password inside a MySQL DSN":            {"hunter2:my@sql"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			registerLeaky(t, tc.dsn)
			var logs bytes.Buffer
			_, err := Open(tc.conn, zerolog.New(&logs), "error", 0)
			if err == nil {
				t.Fatal("Open succeeded on a failing driver")
			}
			if !errors.Is(err, errLeaky) {
				t.Errorf("the redacted error lost its cause: %v", err)
			}
			if !strings.Contains(err.Error(), redacted) {
				t.Errorf("error = %q, want the password replaced by %s", err, redacted)
			}
			for _, secret := range secretsOf[name] {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error leaks %q: %s", secret, err)
				}
				if strings.Contains(logs.String(), secret) {
					t.Errorf("log leaks %q: %s", secret, logs.String())
				}
			}
			if logs.Len() == 0 {
				t.Error("GORM logged nothing: the log path was not exercised")
			}
		})
	}
}

func TestARealDriverFailureCarriesNoPassword(t *testing.T) {
	// Nothing listens on port 1: both drivers fail at the first ping, with
	// their own error text, which must not carry the password.
	for _, driver := range []string{"postgres", "mysql"} {
		t.Run(driver, func(t *testing.T) {
			var logs bytes.Buffer
			_, err := Open(Connection{
				Driver: driver, Host: "127.0.0.1", Port: 1,
				Username: "omega", Password: fake("hunter2", "-real"), Database: "omega",
			}, zerolog.New(&logs), "error", 0)
			if err == nil {
				t.Fatal("connected to port 1")
			}
			if strings.Contains(err.Error(), "hunter2-real") || strings.Contains(logs.String(), "hunter2-real") {
				t.Errorf("password leaked: err=%q logs=%q", err, logs.String())
			}
		})
	}
}

func TestRedactErrorLeavesACleanErrorAlone(t *testing.T) {
	clean := errors.New("connection refused")
	var wrapped *redactedError
	if got := redactError(clean, []string{"hunter2"}); errors.As(got, &wrapped) || !errors.Is(got, clean) {
		t.Errorf("a clean error was wrapped: %v", got)
	}
	if redactError(nil, []string{"x"}) != nil {
		t.Error("nil became an error")
	}
	if got := redact("a hunter2 b", nil); got != "a hunter2 b" {
		t.Errorf("no secret changed the text: %q", got)
	}
	// The longest secret goes first: "abcd" must not leave "cd" behind
	// after "ab" was replaced.
	if got := redact("x abcd y", []string{"ab", "abcd"}); got != "x "+redacted+" y" {
		t.Errorf("overlapping secrets = %q", got)
	}
}

func TestPostgresDSNQuotesTheValuesThatNeedIt(t *testing.T) {
	got := postgresDSN(Connection{Host: "db", Username: "omega", Password: fake("p w'", `\x sslmode=disable`), Database: "omega", SSLMode: "require"})
	want := `host=db port=5432 user=omega password='p w\'\\x sslmode=disable' dbname=omega sslmode=require TimeZone=UTC`
	if got != want {
		t.Fatalf("postgresDSN =\n%s\nwant\n%s", got, want)
	}
	if got := postgresDSN(Connection{Host: "db", Password: ""}); !strings.Contains(got, "password='' ") {
		t.Errorf("an empty password must stay a value: %s", got)
	}
}

func TestMySQLDSNEscapesTheTimeZone(t *testing.T) {
	got := mysqlDSN(Connection{Host: "db", Username: "omega", Password: "pw", Database: "omega", TimeZone: "America/New_York"})
	if strings.Count(got, "/") != 1 {
		t.Fatalf("mysqlDSN = %q: the time zone adds a '/' the driver reads as the database separator", got)
	}
	if !strings.HasSuffix(got, "loc=America%2FNew_York") {
		t.Errorf("mysqlDSN = %q", got)
	}
}
