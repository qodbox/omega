//go:build !nosqlite

package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func init() {
	registerDialector(func(conn Connection) gorm.Dialector {
		dsn := sqliteDSN(conn)
		gate := sqliteGate(conn)
		if gate == nil {
			return sqlite.Open(dsn)
		}
		base, err := sqliteDriver()
		if err != nil {
			return sqlite.Open(dsn)
		}
		return &sqlite.Dialector{
			DriverName: sqlite.DriverName,
			DSN:        dsn,
			Conn:       sql.OpenDB(gatedConnector{driver: base, dsn: dsn, gate: gate}),
		}
	}, "sqlite", "sqlite3")
}

// sqliteDriver is the driver glebarez/sqlite registers, taken from
// database/sql rather than imported: sql.Open does not connect.
func sqliteDriver() (driver.Driver, error) {
	db, err := sql.Open(sqlite.DriverName, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	return db.Driver(), nil
}

// A write transaction on SQLite (BEGIN IMMEDIATE, see sqlitePragmas) that
// finds the file locked waits in SQLite's busy handler, which polls: it sleeps
// up to 100 ms between tries, and a connection that wakes up to a lock
// already taken again sleeps once more. With a dozen connections writing at
// once, one of them can lose every round until busy_timeout runs out and its
// transaction fails with SQLITE_BUSY, while the others went through in a few
// milliseconds each.
//
// So the write transactions of every pool this process opens on one file
// queue in Go first, in arrival order, and only the head of the queue asks
// SQLite for the lock. Only that one can still meet another process's writer
// in the busy handler. This costs no concurrency: SQLite serialises write
// transactions anyway. Reads outside a transaction and read-only
// transactions do not queue.
var sqliteGates sync.Map // absolute file path → chan struct{}

// sqliteGateWait bounds the wait in the queue. A transaction opened inside
// another one on the same goroutine (on the parent handle rather than the
// transaction's) would wait forever for its own lock; past this delay it goes
// to SQLite unqueued and fails there after busy_timeout, as it would without
// the queue.
const sqliteGateWait = 30 * time.Second

// sqliteGate is the queue of conn's file, or nil for a hand-written DSN or an
// in-memory database.
func sqliteGate(conn Connection) chan struct{} {
	if conn.DSN != "" {
		return nil
	}
	path, _, _ := strings.Cut(conn.Database, "?")
	if path == "" {
		path = "omega.db"
	}
	if strings.Contains(path, ":memory:") || strings.Contains(conn.Database, "mode=memory") {
		return nil
	}
	absolute, err := filepath.Abs(strings.TrimPrefix(path, "file:"))
	if err != nil {
		return nil
	}
	gate, _ := sqliteGates.LoadOrStore(absolute, make(chan struct{}, 1))
	return gate.(chan struct{})
}

// errNoBeginTx stops a SQLite driver that cannot take a context and options
// when it begins a transaction: the queue needs to see read-only ones.
var errNoBeginTx = errors.New("database: the SQLite driver does not implement driver.ConnBeginTx")

type gatedConnector struct {
	driver driver.Driver
	dsn    string
	gate   chan struct{}
}

func (c gatedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	begins, ok := conn.(driver.ConnBeginTx)
	if !ok {
		_ = conn.Close()
		return nil, errNoBeginTx
	}
	return &gatedConn{Conn: conn, begins: begins, gate: c.gate}, nil
}

func (c gatedConnector) Driver() driver.Driver { return c.driver }

// gatedConn is one SQLite connection whose write transactions take the
// file's queue (see sqliteGates). database/sql uses a connection from one
// goroutine at a time, so held needs no lock.
type gatedConn struct {
	driver.Conn
	begins driver.ConnBeginTx
	gate   chan struct{}
	held   bool
}

func (c *gatedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *gatedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if opts.ReadOnly {
		return c.begins.BeginTx(ctx, opts)
	}
	if err := c.acquire(ctx); err != nil {
		return nil, err
	}
	tx, err := c.begins.BeginTx(ctx, opts)
	if err != nil {
		c.release()
		return nil, err
	}
	return &gatedTx{Tx: tx, conn: c}, nil
}

func (c *gatedConn) acquire(ctx context.Context) error {
	timer := time.NewTimer(sqliteGateWait)
	defer timer.Stop()
	select {
	case c.gate <- struct{}{}:
		c.held = true
		return nil
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *gatedConn) release() {
	if c.held {
		c.held = false
		<-c.gate
	}
}

func (c *gatedConn) Close() error {
	c.release()
	return c.Conn.Close()
}

func (c *gatedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, query)
	}
	return c.Prepare(query)
}

func (c *gatedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if e, ok := c.Conn.(driver.ExecerContext); ok {
		return e.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *gatedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := c.Conn.(driver.QueryerContext); ok {
		return q.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *gatedConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

// gatedTx gives the queue back when the transaction ends, whichever way.
type gatedTx struct {
	driver.Tx
	conn *gatedConn
}

func (t *gatedTx) Commit() error {
	defer t.conn.release()
	return t.Tx.Commit()
}

func (t *gatedTx) Rollback() error {
	defer t.conn.release()
	return t.Tx.Rollback()
}
