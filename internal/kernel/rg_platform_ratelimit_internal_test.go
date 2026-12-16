package kernel

import (
	"fmt"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"gorm.io/gorm"

	_ "omega/database/migrations" // the real rate_limits migration
	"omega/internal/database"
	"omega/internal/observability"
	"omega/internal/ratelimit"
)

// migratedSQLite is a database with every migration applied, rate_limits
// included.
func migratedSQLite(t *testing.T) *gorm.DB {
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
	if _, err := database.Migrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// replica is one API process on db: its own App, its own Fiber, the
// register limiter at max 2.
func replica(t *testing.T, db *gorm.DB, store string) (*App, *fiber.App) {
	t.Helper()
	v := viper.New()
	v.Set("app.ratelimit.store", store)
	v.Set("app.ratelimit.register.max", 2)
	v.Set("app.ratelimit.register.window", "1m")
	app := &App{Cfg: &Config{v: v}, Log: zerolog.New(io.Discard), DB: db, Metrics: observability.New()}
	app.bootRateLimits(app.Cfg)

	server := fiber.New(fiber.Config{ErrorHandler: ErrorHandler(app.Log, false, false)})
	server.Post("/register", app.Limiter("register"), func(c fiber.Ctx) error { return c.SendString("ok") })
	return app, server
}

func post(t *testing.T, server *fiber.App) (int, string) {
	t.Helper()
	answer, err := server.Test(httptest.NewRequest("POST", "/register", nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = answer.Body.Close()
	return answer.StatusCode, answer.Header.Get("Retry-After")
}

// Two replicas on one database limit an address together: the third
// attempt is refused whichever replica receives it. With the old in-memory
// limiter each replica allowed 2, so 4 went through.
func TestRegisterLimitHoldsAcrossReplicas(t *testing.T) {
	db := migratedSQLite(t)
	_, first := replica(t, db, "database")
	_, second := replica(t, db, "database")

	statuses := []int{}
	for index := range 4 {
		server := first
		if index%2 == 1 {
			server = second
		}
		status, retry := post(t, server)
		statuses = append(statuses, status)
		if status == fiber.StatusTooManyRequests && retry == "" {
			t.Fatal("429 without Retry-After")
		}
	}
	if fmt.Sprint(statuses) != "[200 200 429 429]" {
		t.Fatalf("statuses across two replicas: %v", statuses)
	}
}

// A failing store (here the migration rolled back) still limits, in this
// process, and says so in the metrics.
func TestFailingSharedStoreStillLimitsAndIsMeasured(t *testing.T) {
	db := migratedSQLite(t)
	if err := db.Migrator().DropTable(ratelimit.Table); err != nil {
		t.Fatal(err)
	}
	app, server := replica(t, db, "database")

	statuses := []int{}
	for range 3 {
		status, _ := post(t, server)
		statuses = append(statuses, status)
	}
	if fmt.Sprint(statuses) != "[200 200 429]" {
		t.Fatalf("statuses with a failing store: %v", statuses)
	}
	metrics := app.Metrics.Render()
	for _, want := range []string{
		"omega_ratelimit_shared 1",
		"omega_ratelimit_store_errors_total 3",
		"omega_ratelimit_rejected_total 1",
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics miss %q", want)
		}
	}
}

func TestRateCounterFollowsTheStoreSetting(t *testing.T) {
	db := migratedSQLite(t)
	cases := []struct {
		db     *gorm.DB
		mode   string
		shared bool
	}{
		{db, "database", true},
		{db, " Database ", true},
		{db, "memory", false},
		// SQLite is one process: auto keeps the counters in memory.
		{db, "auto", false},
		{db, "", false},
		{nil, "database", false},
		{nil, "auto", false},
	}
	for _, tc := range cases {
		_, shared := rateCounter(tc.db, tc.mode).(*ratelimit.Database)
		if shared != tc.shared {
			t.Errorf("rateCounter(db=%v, %q) shared = %v, want %v", tc.db != nil, tc.mode, shared, tc.shared)
		}
	}
	if shareable(nil) || shareable(db) {
		t.Error("only PostgreSQL and MySQL are shareable by default")
	}
}

func TestStoreSettingFallsBackToTheEnvironment(t *testing.T) {
	conf := &Config{v: viper.New()}
	t.Setenv("RATELIMIT_STORE", "database")
	if got := settingOrEnv(conf, "app.ratelimit.store", "RATELIMIT_STORE", "auto"); got != "database" {
		t.Errorf("from the environment: %q", got)
	}
	conf.v.Set("app.ratelimit.store", "memory")
	if got := settingOrEnv(conf, "app.ratelimit.store", "RATELIMIT_STORE", "auto"); got != "memory" {
		t.Errorf("the configuration wins: %q", got)
	}
	t.Setenv("RATELIMIT_STORE", "")
	if got := settingOrEnv(&Config{v: viper.New()}, "app.ratelimit.store", "RATELIMIT_STORE", "auto"); got != "auto" {
		t.Errorf("default: %q", got)
	}
}

// A global store of its own: the limiter on every route may count in memory
// while the others share.
func TestGlobalStoreMayDifferFromTheOthers(t *testing.T) {
	db := migratedSQLite(t)
	v := viper.New()
	v.Set("app.ratelimit.store", "database")
	v.Set("app.ratelimit.global_store", "memory")
	app := &App{Cfg: &Config{v: v}, Log: zerolog.New(io.Discard), DB: db}
	app.bootRateLimits(app.Cfg)
	if _, ok := app.rates.counter.(*ratelimit.Database); !ok {
		t.Error("store=database did not share")
	}
	if _, ok := app.rates.global.(*ratelimit.Memory); !ok {
		t.Error("global_store=memory did not stay in memory")
	}
}

// An App built by hand (no boot) still gets working limiters.
func TestRateLimiterWithoutBootCountsInMemory(t *testing.T) {
	v := viper.New()
	v.Set("app.ratelimit.register.max", 1)
	app := &App{Cfg: &Config{v: v}, Log: zerolog.New(io.Discard)}
	server := fiber.New()
	server.Post("/register", app.Limiter("register"), func(c fiber.Ctx) error { return c.SendString("ok") })
	first, _ := post(t, server)
	second, _ := post(t, server)
	if first != 200 || second != fiber.StatusTooManyRequests {
		t.Fatalf("statuses %d %d", first, second)
	}
}
