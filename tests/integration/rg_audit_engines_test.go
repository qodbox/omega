package integration

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"omega/internal/database"
	"omega/internal/database/dbtest"
)

// rgOnEveryAuditEngine boots the application on SQLite, then on PostgreSQL
// when OMEGA_TEST_POSTGRES_DSN is set and on MySQL when OMEGA_TEST_MYSQL_DSN
// is, each time on a database of its own dropped at the end, and runs check.
func rgOnEveryAuditEngine(t *testing.T, check func(t *testing.T, s *server)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) { check(t, rgBoot(t, nil, nil)) })

	if dsn := os.Getenv(database.PostgresTestEnv); dsn != "" {
		t.Run("postgres", func(t *testing.T) { check(t, rgBoot(t, rgPostgresEnv(t, dsn), nil)) })
	}
	if dsn := os.Getenv(database.MySQLTestEnv); dsn != "" {
		t.Run("mysql", func(t *testing.T) { check(t, rgBoot(t, rgMySQLEnv(t, dsn), nil)) })
	}
}

func rgDatabaseName() string {
	return fmt.Sprintf("rgaudit_%d", time.Now().UnixNano())
}

// rgPostgresEnv creates a database on the server dsn points at and answers
// the DB_* variables that boot the application on it.
func rgPostgresEnv(t *testing.T, dsn string) map[string]string {
	t.Helper()
	config, err := pgconn.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("postgres dsn: %v", err)
	}
	admin, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("postgres: %v", err)
	}
	name := rgDatabaseName()
	if !dbtest.ValidName(name) {
		t.Fatalf("database name %q", name)
	}
	if err := admin.Exec(`CREATE DATABASE "` + name + `"`).Error; err != nil {
		t.Fatalf("postgres: %v", err)
	}
	// Registered first, so it runs after the application has shut down.
	t.Cleanup(func() {
		_ = admin.Exec(`DROP DATABASE IF EXISTS "` + name + `" WITH (FORCE)`).Error
		if pool, err := admin.DB(); err == nil {
			_ = pool.Close()
		}
	})
	return map[string]string{
		"DB_CONNECTION": "postgres",
		"DB_HOST":       config.Host,
		"DB_PORT":       strconv.Itoa(int(config.Port)),
		"DB_DATABASE":   name,
		"DB_USERNAME":   config.User,
		"DB_PASSWORD":   config.Password,
	}
}

// rgMySQLEnv does the same on MySQL. dsn is user:pass@tcp(host:port)/...
func rgMySQLEnv(t *testing.T, dsn string) map[string]string {
	t.Helper()
	credentials, rest, found := strings.Cut(dbtest.MySQLServerDSN(dsn), "@tcp(")
	address := strings.TrimSuffix(rest, ")")
	user, pass, _ := strings.Cut(credentials, ":")
	host, port, ok := strings.Cut(address, ":")
	if !found || !ok {
		t.Fatalf("mysql dsn: expected user:pass@tcp(host:port)/")
	}

	name := rgDatabaseName()
	db, drop, err := dbtest.OpenMySQLDatabase(dsn, name)
	if err != nil {
		t.Fatalf("mysql: %v", err)
	}
	if pool, err := db.DB(); err == nil {
		_ = pool.Close()
	}
	t.Cleanup(drop)
	return map[string]string{
		"DB_CONNECTION": "mysql",
		"DB_HOST":       host,
		"DB_PORT":       port,
		"DB_DATABASE":   name,
		"DB_USERNAME":   user,
		"DB_PASSWORD":   pass,
	}
}
