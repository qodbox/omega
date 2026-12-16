// Package dbtest gives the tests that need a real PostgreSQL or MySQL server
// an isolated place on it: a schema (PostgreSQL) or a database (MySQL) of
// their own, dropped when the test ends, so test packages running in parallel
// against one server never see each other's tables.
//
// Only test files import it, so it never ships in a binary. It opens its
// connections with the GORM drivers directly rather than through package
// database, so that package's own tests can use it without an import cycle.
package dbtest

import (
	"errors"
	"strings"

	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// ErrName reports a schema or database name that is not a plain identifier.
var ErrName = errors.New("dbtest: names are limited to letters, digits and underscores")

// adminConns is the pool of the connection that creates and drops the
// schema; testConns the pool handed to the test, large enough for the
// concurrency tests (several workers, a lock holder).
const (
	adminConns = 2
	testConns  = 20
)

func open(dialector gorm.Dialector, maxOpen int) (*gorm.DB, error) {
	db, err := gorm.Open(dialector, &gorm.Config{
		Logger:                 logger.Discard,
		PrepareStmt:            true,
		SkipDefaultTransaction: true,
	})
	if err != nil {
		return nil, err
	}
	pool, err := db.DB()
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(maxOpen)
	return db, nil
}

func closeDB(db *gorm.DB) {
	if pool, err := db.DB(); err == nil {
		_ = pool.Close()
	}
}

// ValidName reports whether name can be used as a schema or database name
// as it stands: the names are interpolated into DDL, which takes no bind
// parameter, so only plain identifiers are accepted.
func ValidName(name string) bool {
	if name == "" || len(name) > 63 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
		default:
			return false
		}
	}
	return true
}

// ScopedPostgresDSN points dsn (a URL or a key=value string) at schema
// through search_path.
func ScopedPostgresDSN(dsn, schema string) string {
	if strings.Contains(dsn, "://") {
		separator := "?"
		if strings.Contains(dsn, "?") {
			separator = "&"
		}
		return dsn + separator + "search_path=" + schema
	}
	return dsn + " search_path=" + schema
}

// MySQLServerDSN is the part of a MySQL DSN before the database name
// (user:pass@tcp(host:port)), the server the tests create databases on.
func MySQLServerDSN(dsn string) string {
	base, _, _ := strings.Cut(dsn, "/")
	return base
}

// OpenPostgresSchema opens dsn on a fresh schema of its own. drop removes the
// schema and closes the connections.
func OpenPostgresSchema(dsn, schema string) (db *gorm.DB, drop func(), err error) {
	if !ValidName(schema) {
		return nil, nil, ErrName
	}
	admin, err := open(postgres.Open(dsn), adminConns)
	if err != nil {
		return nil, nil, err
	}

	// The schema name is an identifier: GORM quotes it for the dialect
	// (clause.Table), placeholders cannot carry it.
	quoted := clause.Table{Name: schema}
	if err := admin.Exec("DROP SCHEMA IF EXISTS ? CASCADE", quoted).Error; err != nil {
		closeDB(admin)
		return nil, nil, err
	}
	if err := admin.Exec("CREATE SCHEMA ?", quoted).Error; err != nil {
		closeDB(admin)
		return nil, nil, err
	}

	db, err = open(postgres.Open(ScopedPostgresDSN(dsn, schema)), testConns)
	if err != nil {
		_ = admin.Exec("DROP SCHEMA IF EXISTS ? CASCADE", quoted).Error
		closeDB(admin)
		return nil, nil, err
	}

	drop = func() {
		closeDB(db)
		_ = admin.Exec("DROP SCHEMA IF EXISTS ? CASCADE", quoted).Error
		closeDB(admin)
	}
	return db, drop, nil
}

// OpenMySQLDatabase creates a database of its own on the server dsn points at
// and opens it. drop removes it.
func OpenMySQLDatabase(dsn, name string) (db *gorm.DB, drop func(), err error) {
	if !ValidName(name) {
		return nil, nil, ErrName
	}
	base := MySQLServerDSN(dsn)
	admin, err := open(mysql.Open(base+"/?parseTime=true"), adminConns)
	if err != nil {
		return nil, nil, err
	}

	quoted := clause.Table{Name: name}
	if err := admin.Exec("DROP DATABASE IF EXISTS ?", quoted).Error; err != nil {
		closeDB(admin)
		return nil, nil, err
	}
	if err := admin.Exec("CREATE DATABASE ?", quoted).Error; err != nil {
		closeDB(admin)
		return nil, nil, err
	}

	db, err = open(mysql.Open(base+"/"+name+"?parseTime=true&loc=UTC"), testConns)
	if err != nil {
		_ = admin.Exec("DROP DATABASE IF EXISTS ?", quoted).Error
		closeDB(admin)
		return nil, nil, err
	}
	drop = func() {
		closeDB(db)
		_ = admin.Exec("DROP DATABASE IF EXISTS ?", quoted).Error
		closeDB(admin)
	}
	return db, drop, nil
}
