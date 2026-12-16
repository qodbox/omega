package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/rs/zerolog"
	"gorm.io/gorm"

	"omega/internal/database"
	"omega/internal/database/dbtest"
)

// engine opens a fresh rate_limits table on one database engine: SQLite
// always, PostgreSQL when OMEGA_TEST_POSTGRES_DSN is set and MySQL when
// OMEGA_TEST_MYSQL_DSN is.
type engine struct {
	name string
	open func(t *testing.T) *gorm.DB
}

func engines() []engine {
	list := []engine{{name: "sqlite", open: sqliteForTest}}
	if os.Getenv(database.PostgresTestEnv) != "" {
		list = append(list, engine{name: "postgres", open: postgresForTest})
	}
	if os.Getenv(database.MySQLTestEnv) != "" {
		list = append(list, engine{name: "mysql", open: mysqlForTest})
	}
	return list
}

func sqliteForTest(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := database.Open(database.Connection{
		Driver: "sqlite",
		DSN:    filepath.Join(t.TempDir(), "rates.db"),
	}, zerolog.New(io.Discard), "silent", 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if pool, err := db.DB(); err == nil {
			_ = pool.Close()
		}
	})
	migrateRates(t, db)
	return db
}

func postgresForTest(t *testing.T) *gorm.DB {
	t.Helper()
	db, drop, err := dbtest.OpenPostgresSchema(os.Getenv(database.PostgresTestEnv), fmt.Sprintf("rates_%d", time.Now().UnixNano()%1e9))
	if err != nil {
		t.Fatalf("postgres: %v", err)
	}
	t.Cleanup(drop)
	migrateRates(t, db)
	return db
}

func mysqlForTest(t *testing.T) *gorm.DB {
	t.Helper()
	db, drop, err := dbtest.OpenMySQLDatabase(os.Getenv(database.MySQLTestEnv), fmt.Sprintf("rates_test_%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatalf("mysql: %v", err)
	}
	t.Cleanup(drop)
	migrateRates(t, db)
	return db
}

func migrateRates(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.AutoMigrate(&row{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

func TestMemoryCountsAWindowThenStartsAnother(t *testing.T) {
	m := NewMemory()
	now := time.Now()
	for want := 1; want <= 3; want++ {
		if hits, _, _ := m.Hit(context.Background(), "k", time.Minute, now); hits != want {
			t.Fatalf("hit %d counted %d", want, hits)
		}
	}
	if hits, _, _ := m.Hit(context.Background(), "k", time.Minute, now.Add(time.Minute)); hits != 1 {
		t.Fatalf("a new window starts at %d", hits)
	}
}

func checkDatabaseCounter(t *testing.T, db *gorm.DB) {
	t.Helper()
	counter := NewDatabase(db)
	ctx := context.Background()
	now := time.Now()
	for want := 1; want <= 3; want++ {
		hits, ends, err := counter.Hit(ctx, "ip:1", time.Minute, now)
		if err != nil || hits != want {
			t.Fatalf("hit %d: %d %v", want, hits, err)
		}
		if ends.Sub(now) > time.Minute || ends.Sub(now) < 59*time.Second {
			t.Fatalf("window ends in %s", ends.Sub(now))
		}
	}
	if hits, _, err := counter.Hit(ctx, "ip:1", time.Minute, now.Add(61*time.Second)); err != nil || hits != 1 {
		t.Fatalf("after the window: %d %v", hits, err)
	}

	// Another replica, its own counter on the same table, counts on the same
	// window, even when both hit at once.
	other := NewDatabase(db)
	var wait sync.WaitGroup
	for range 10 {
		wait.Add(2)
		go func() { defer wait.Done(); _, _, _ = counter.Hit(ctx, "ip:2", time.Minute, now) }()
		go func() { defer wait.Done(); _, _, _ = other.Hit(ctx, "ip:2", time.Minute, now) }()
	}
	wait.Wait()
	if hits, _, err := other.Hit(ctx, "ip:2", time.Minute, now); err != nil || hits != 21 {
		t.Fatalf("two replicas counted %d hits of 21 (%v)", hits, err)
	}
}

func TestDatabaseCounterOnEveryEngine(t *testing.T) {
	for _, engine := range engines() {
		t.Run(engine.name, func(t *testing.T) { checkDatabaseCounter(t, engine.open(t)) })
	}
}

// Two applications (two replicas) limit one address together: the limit is
// not multiplied by their number.
func TestLimitHoldsAcrossTwoApps(t *testing.T) {
	db := sqliteForTest(t)
	build := func() *fiber.App {
		app := fiber.New()
		app.Use(New(NewDatabase(db), nil, nil, limiter.Config{
			Max: 3, Expiration: time.Minute,
			KeyGenerator: func(c fiber.Ctx) string { return "test:" + c.Get("X-Client") },
		}))
		app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
		return app
	}
	first, second := build(), build()
	statuses := []int{}
	for index := range 5 {
		app := first
		if index%2 == 1 {
			app = second
		}
		request := httptest.NewRequest("GET", "/", nil)
		request.Header.Set("X-Client", "a")
		answer, err := app.Test(request)
		if err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, answer.StatusCode)
		if answer.StatusCode == 429 && answer.Header.Get("Retry-After") == "" {
			t.Fatal("429 without Retry-After")
		}
	}
	if fmt.Sprint(statuses) != "[200 200 200 429 429]" {
		t.Fatalf("statuses across two apps: %v", statuses)
	}
	// Another client has its own window.
	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set("X-Client", "b")
	if answer, _ := second.Test(request); answer.StatusCode != 200 {
		t.Fatalf("another client was limited: %d", answer.StatusCode)
	}
}

type failing struct{}

func (failing) Hit(context.Context, string, time.Duration, time.Time) (int, time.Time, error) {
	return 0, time.Time{}, errors.New("database down")
}

// A store that fails never refuses a request: the process counts alone.
func TestFailingStoreFallsBackToMemory(t *testing.T) {
	reported := 0
	app := fiber.New()
	app.Use(New(failing{}, nil, func(error) { reported++ }, limiter.Config{Max: 2, Expiration: time.Minute}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendString("ok") })
	statuses := []int{}
	for range 3 {
		answer, err := app.Test(httptest.NewRequest("GET", "/", nil))
		if err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, answer.StatusCode)
	}
	if fmt.Sprint(statuses) != "[200 200 429]" || reported != 3 {
		t.Fatalf("fallback: %v, %d errors reported", statuses, reported)
	}
}

func TestLongKeysAreBounded(t *testing.T) {
	long := strings.Repeat("x", 1000)
	if got := boundKey(long); len(got) > maxKeyLength || got == boundKey(long+"y") {
		t.Fatalf("bounded key %q", got)
	}
	if boundKey("short") != "short" {
		t.Fatal("a short key was changed")
	}
}

// Windows that are over are deleted, so the table does not keep a row per
// address ever seen.
func TestDatabaseCounterPurgesExpiredWindows(t *testing.T) {
	db := sqliteForTest(t)
	now := time.Now()
	old := row{Bucket: "ip:gone", Hits: 4, ExpiresAt: now.Add(-2 * time.Minute).UnixMilli()}
	live := row{Bucket: "ip:live", Hits: 1, ExpiresAt: now.Add(time.Minute).UnixMilli()}
	if err := db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&live).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewDatabase(db).Hit(context.Background(), "ip:new", time.Minute, now); err != nil {
		t.Fatal(err)
	}
	var buckets []string
	if err := db.Model(&row{}).Order("bucket").Pluck("bucket", &buckets).Error; err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(buckets) != "[ip:live ip:new]" {
		t.Fatalf("buckets after the purge: %v", buckets)
	}
}

// A missing table (the migration not run) is an error the limiter hears of,
// not a silent pass.
func TestDatabaseCounterReportsAMissingTable(t *testing.T) {
	db := sqliteForTest(t)
	if err := db.Migrator().DropTable(&row{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewDatabase(db).Hit(context.Background(), "ip:1", time.Minute, time.Now()); err == nil {
		t.Fatal("a missing table was not reported")
	}
}
