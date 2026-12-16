package dbtest

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestValidNameOnlyAcceptsPlainIdentifiers(t *testing.T) {
	for _, name := range []string{"queue_test_1", "dbtest_1734300000000000000", "A_b_9"} {
		if !ValidName(name) {
			t.Errorf("ValidName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", `a"; DROP SCHEMA public; --`, "a`b", "a b", "a-b", "é", string(make([]byte, 64))} {
		if ValidName(name) {
			t.Errorf("ValidName(%q) = true, want false", name)
		}
	}
}

func TestScopedPostgresDSNKeepsTheFormOfTheDSN(t *testing.T) {
	cases := map[string]string{
		"host=db user=omega":                        "host=db user=omega search_path=s1",
		"postgres://omega@db/omega":                 "postgres://omega@db/omega?search_path=s1",
		"postgres://omega@db/omega?sslmode=disable": "postgres://omega@db/omega?sslmode=disable&search_path=s1",
	}
	for dsn, want := range cases {
		if got := ScopedPostgresDSN(dsn, "s1"); got != want {
			t.Errorf("ScopedPostgresDSN(%q) = %q, want %q", dsn, got, want)
		}
	}
}

func TestMySQLServerDSNDropsTheDatabase(t *testing.T) {
	server := "root@tcp(127.0.0.1:3306)"
	for _, dsn := range []string{server + "/", server + "/omega?loc=UTC", server} {
		if got := MySQLServerDSN(dsn); got != server {
			t.Errorf("MySQLServerDSN(%q) = %q, want %q", dsn, got, server)
		}
	}
}

func TestOpenRefusesANameThatIsNotAnIdentifier(t *testing.T) {
	if _, _, err := OpenPostgresSchema("host=127.0.0.1", `x"; --`); !errors.Is(err, ErrName) {
		t.Errorf("postgres = %v, want ErrName", err)
	}
	if _, _, err := OpenMySQLDatabase("root@tcp(127.0.0.1)/", "x`y"); !errors.Is(err, ErrName) {
		t.Errorf("mysql = %v, want ErrName", err)
	}
}

func TestOpenPostgresSchemaIsolatesAndDrops(t *testing.T) {
	dsn := os.Getenv("OMEGA_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OMEGA_TEST_POSTGRES_DSN is not set")
	}
	schema := fmt.Sprintf("dbtest_self_%d", time.Now().UnixNano())
	db, drop, err := OpenPostgresSchema(dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	var current string
	if err := db.Raw("SELECT current_schema()").Scan(&current).Error; err != nil {
		drop()
		t.Fatal(err)
	}
	drop()
	if current != schema {
		t.Fatalf("current_schema = %q, want %q", current, schema)
	}

	check, closeCheck, err := OpenPostgresSchema(dsn, schema+"_check")
	if err != nil {
		t.Fatal(err)
	}
	defer closeCheck()
	var left int64
	if err := check.Raw("SELECT count(*) FROM information_schema.schemata WHERE schema_name = ?", schema).Scan(&left).Error; err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("schema %s still exists after drop", schema)
	}
}

func TestOpenMySQLDatabaseIsolatesAndDrops(t *testing.T) {
	dsn := os.Getenv("OMEGA_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("OMEGA_TEST_MYSQL_DSN is not set")
	}
	name := fmt.Sprintf("dbtest_self_%d", time.Now().UnixNano())
	db, drop, err := OpenMySQLDatabase(dsn, name)
	if err != nil {
		t.Fatal(err)
	}
	var current string
	if err := db.Raw("SELECT DATABASE()").Scan(&current).Error; err != nil {
		drop()
		t.Fatal(err)
	}
	drop()
	if current != name {
		t.Fatalf("DATABASE() = %q, want %q", current, name)
	}
}
