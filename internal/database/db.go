package database

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"gorm.io/gorm"
)

type Connection struct {
	Driver   string `mapstructure:"driver"`
	DSN      string `mapstructure:"dsn"`
	Host     string `mapstructure:"host"`
	Port     int    `mapstructure:"port"`
	Database string `mapstructure:"database"`
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
	SSLMode  string `mapstructure:"sslmode"`
	Charset  string `mapstructure:"charset"`
	TimeZone string `mapstructure:"timezone"`

	MaxOpenConns    int           `mapstructure:"max_open_conns"`
	MaxIdleConns    int           `mapstructure:"max_idle_conns"`
	ConnMaxLifetime time.Duration `mapstructure:"conn_max_lifetime"`
}

type Config struct {
	Default       string                `mapstructure:"default"`
	Connections   map[string]Connection `mapstructure:"connections"`
	LogLevel      string                `mapstructure:"log_level"`
	SlowThreshold time.Duration         `mapstructure:"slow_threshold"`
}

type Manager struct {
	cfg Config
	log zerolog.Logger

	mu    sync.Mutex
	conns map[string]*gorm.DB
}

func NewManager(cfg Config, log zerolog.Logger) *Manager {
	if cfg.Default == "" {
		cfg.Default = "sqlite"
	}
	return &Manager{cfg: cfg, log: log, conns: make(map[string]*gorm.DB)}
}

func (m *Manager) Default() (*gorm.DB, error) { return m.Connection(m.cfg.Default) }

func (m *Manager) DefaultName() string { return m.cfg.Default }

func (m *Manager) Connection(name string) (*gorm.DB, error) {
	if name == "" {
		name = m.cfg.Default
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if db, ok := m.conns[name]; ok {
		return db, nil
	}

	conn, ok := m.cfg.Connections[name]
	if !ok {
		return nil, fmt.Errorf("database: no connection named %q", name)
	}

	db, err := Open(conn, m.log, m.cfg.LogLevel, m.cfg.SlowThreshold)
	if err != nil {
		return nil, fmt.Errorf("database: connection %q: %w", name, err)
	}

	m.conns[name] = db
	m.log.Debug().Str("connection", name).Str("driver", conn.Driver).Msg("database connected")
	return db, nil
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	var errs []string
	for name, db := range m.conns {
		sqlDB, err := db.DB()
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		if err := sqlDB.Close(); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
		}
	}
	m.conns = make(map[string]*gorm.DB)

	if len(errs) > 0 {
		return fmt.Errorf("database: close: %s", strings.Join(errs, "; "))
	}
	return nil
}

func Open(conn Connection, log zerolog.Logger, logLevel string, slow time.Duration) (*gorm.DB, error) {
	dialector, err := dialector(conn)
	if err != nil {
		return nil, err
	}

	// The connection's credentials never reach a log line or an error: a
	// driver that quotes its DSN when it fails (or GORM, which logs the
	// failure) would otherwise print the password.
	secrets := connectionSecrets(conn)
	db, err := gorm.Open(dialector, &gorm.Config{
		Logger:                                   newGormLogger(log, logLevel, slow, secrets...),
		DisableForeignKeyConstraintWhenMigrating: false,
		PrepareStmt:                              true,
		SkipDefaultTransaction:                   true,
	})
	if err != nil {
		return nil, redactError(err, secrets)
	}

	if err := applyPool(db, conn); err != nil {
		return nil, redactError(err, secrets)
	}
	return db, nil
}

// Each driver registers here from its own file, behind a build tag: a
// SQLite-only binary does not embed pgx.
var dialectors = map[string]func(Connection) gorm.Dialector{}

func registerDialector(build func(Connection) gorm.Dialector, aliases ...string) {
	for _, alias := range aliases {
		dialectors[alias] = build
	}
}

func availableDrivers() []string {
	seen := map[string]bool{}
	names := []string{}
	for alias := range dialectors {
		canonical := alias
		switch alias {
		case "sqlite3":
			canonical = "sqlite"
		case "postgresql", "pgsql":
			canonical = "postgres"
		case "mariadb":
			canonical = "mysql"
		}
		if !seen[canonical] {
			seen[canonical] = true
			names = append(names, canonical)
		}
	}
	sort.Strings(names)
	return names
}

func dialector(conn Connection) (gorm.Dialector, error) {
	build, ok := dialectors[strings.ToLower(conn.Driver)]
	if !ok {
		return nil, fmt.Errorf("unsupported driver %q (want %s)",
			conn.Driver, strings.Join(availableDrivers(), ", "))
	}
	return build(conn), nil
}

// SQLite accepts one writer at a time. Without the WAL journal and a busy
// timeout, two concurrent writes (an API request and the queue worker on a
// single-node install, say) end in an immediate SQLITE_BUSY: a request lost
// to a collision of a few milliseconds.
//
//	journal_mode(WAL)   reads stop blocking writes
//	busy_timeout(5000)  a write waits its turn instead of failing
//	foreign_keys(1)     SQLite ignores them by default, which nobody expects
//	_txlock=immediate   a transaction takes the write lock when it begins
//
// The last one matters under WAL: a transaction that reads first and writes
// next fails outright (SQLITE_BUSY_SNAPSHOT) if someone committed in between,
// and no timeout helps; retrying would act on stale state. Taking the write
// lock at BEGIN makes it wait instead.
const sqlitePragmas = "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)" +
	"&_pragma=foreign_keys(1)&_txlock=immediate"

func sqliteDSN(conn Connection) string {
	// A hand-written DSN is taken as it stands: whoever wrote it may want an
	// in-memory database or different pragmas.
	if conn.DSN != "" {
		return conn.DSN
	}

	path := conn.Database
	if path == "" {
		path = "omega.db"
	}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + sqlitePragmas
}

func postgresDSN(conn Connection) string {
	if conn.DSN != "" {
		return conn.DSN
	}
	if conn.Port == 0 {
		conn.Port = 5432
	}
	if conn.SSLMode == "" {
		conn.SSLMode = "disable"
	}
	if conn.TimeZone == "" {
		conn.TimeZone = "UTC"
	}
	// A value with a space, a quote or a backslash is quoted: unquoted, a
	// password like "x sslmode=disable" would end early and the rest would be
	// read as more settings (TLS turned off). Plain values stay as they are,
	// because the GORM driver reads TimeZone out of the string itself and does
	// not understand quotes.
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=%s TimeZone=%s",
		pgValue(conn.Host), conn.Port, pgValue(conn.Username), pgValue(conn.Password),
		pgValue(conn.Database), pgValue(conn.SSLMode), pgValue(conn.TimeZone))
}

// pgValue renders a libpq key/value value: as it is when it holds nothing
// special, otherwise in single quotes with backslash and quote escaped.
func pgValue(value string) string {
	if value != "" && !strings.ContainsAny(value, " \t\r\n'\\=") {
		return value
	}
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value) + "'"
}

func mysqlDSN(conn Connection) string {
	if conn.DSN != "" {
		return conn.DSN
	}
	if conn.Port == 0 {
		conn.Port = 3306
	}
	if conn.Charset == "" {
		conn.Charset = "utf8mb4"
	}
	if conn.TimeZone == "" {
		conn.TimeZone = "Local"
	}
	// The parameters are URL-encoded: a time zone such as America/New_York
	// would otherwise add a "/" the driver takes for the database separator.
	return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=%s&parseTime=True&loc=%s",
		conn.Username, conn.Password, conn.Host, conn.Port, conn.Database,
		url.QueryEscape(conn.Charset), url.QueryEscape(conn.TimeZone))
}

// SQLite takes one writer at a time whatever the pool holds, so an unbounded
// pool only piles up connections (each with its own page cache and file
// handle) waiting on the same lock. Unless the configuration says otherwise,
// a SQLite pool stays at sqliteMaxOpenConns: enough for WAL's concurrent
// readers and for the migration lock (which needs two), small enough that a
// burst queues in Go rather than in busy_timeout.
const (
	sqliteMaxOpenConns = 8
	sqliteMaxIdleConns = 4
)

func applyPool(db *gorm.DB, conn Connection) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	if isSQLite(conn.Driver) {
		if conn.MaxOpenConns <= 0 {
			conn.MaxOpenConns = sqliteMaxOpenConns
		}
		if conn.MaxIdleConns <= 0 {
			conn.MaxIdleConns = min(sqliteMaxIdleConns, conn.MaxOpenConns)
		}
	}
	if conn.MaxOpenConns > 0 {
		sqlDB.SetMaxOpenConns(conn.MaxOpenConns)
	}
	if conn.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(conn.MaxIdleConns)
	}
	if conn.ConnMaxLifetime > 0 {
		sqlDB.SetConnMaxLifetime(conn.ConnMaxLifetime)
	}
	return nil
}

func isSQLite(driver string) bool {
	switch strings.ToLower(driver) {
	case "sqlite", "sqlite3":
		return true
	}
	return false
}
