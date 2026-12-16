package kernel

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"gorm.io/gorm"

	"omega/internal/ratelimit"
)

// rateLimits is where the limiters of the process count, and what they
// report to /api/metrics.
type rateLimits struct {
	// counter and global are where the limiters count (RateLimiter, and the
	// limiter on every route); fallback counts in this process while the
	// shared counters fail.
	counter, global, fallback ratelimit.Counter

	storeErrors atomic.Int64
	rejected    atomic.Int64
	// reportedAt is the Unix second of the last warning about a failing
	// store: one line a minute at most.
	reportedAt atomic.Int64
}

// bootRateLimits picks where the limiters count, from app.ratelimit.store
// ("auto", "database" or "memory"; the RATELIMIT_STORE variable while the
// configuration file does not name it) and app.ratelimit.global_store
// (RATELIMIT_GLOBAL_STORE; empty: the same as store).
func (a *App) bootRateLimits(conf *Config) {
	a.rates = &rateLimits{fallback: ratelimit.NewMemory()}
	a.rates.counter = rateCounter(a.DB, settingOrEnv(conf, "app.ratelimit.store", "RATELIMIT_STORE", "auto"))
	a.rates.global = a.rates.counter
	if global := settingOrEnv(conf, "app.ratelimit.global_store", "RATELIMIT_GLOBAL_STORE", ""); global != "" {
		a.rates.global = rateCounter(a.DB, global)
	}
	if a.Metrics != nil {
		a.Metrics.Collect(a.rates.writeMetrics)
	}
}

func settingOrEnv(conf *Config, key, env, fallback string) string {
	if value := strings.TrimSpace(conf.StringOr(key, "")); value != "" {
		return value
	}
	if value := strings.TrimSpace(os.Getenv(env)); value != "" {
		return value
	}
	return fallback
}

// rateCounter picks where the limiters count: "database", "memory", or
// "auto" (the database unless it is SQLite or missing: SQLite is one
// process and one writer the counters would compete with).
func rateCounter(db *gorm.DB, mode string) ratelimit.Counter {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "memory":
		return ratelimit.NewMemory()
	case "database":
		if db != nil {
			return ratelimit.NewDatabase(db)
		}
		return ratelimit.NewMemory()
	default:
		if shareable(db) {
			return ratelimit.NewDatabase(db)
		}
		return ratelimit.NewMemory()
	}
}

// shareable says whether the limiters count in db by default: a server
// database, never SQLite.
func shareable(db *gorm.DB) bool {
	if db == nil {
		return false
	}
	name := strings.ToLower(db.Name())
	return name == "postgres" || name == "mysql"
}

// RateLimiter is limiter.New on the application's shared counters: with
// several replicas, the limit holds across all of them. It takes the same
// configuration (Max, Expiration, KeyGenerator, Next, LimitReached), fixed
// window only.
//
// When the shared counters fail (the database is down, the rate_limits table
// is missing), this process counts alone in memory meanwhile, logs a warning
// once a minute and counts the failure in omega_ratelimit_store_errors_total:
// the limit degrades to one per replica, never to no limit, and a request is
// never refused because of the store. Failing closed instead would turn a
// missing migration or a database blip into a refusal of every login and
// every request; while the database is down, credentials cannot be checked
// anyway, so the per-replica limit costs no brute-force margin.
func (a *App) RateLimiter(cfg limiter.Config) fiber.Handler {
	return a.rateLimiter(a.limits().counter, cfg)
}

func (a *App) limits() *rateLimits {
	if a.rates == nil {
		memory := ratelimit.NewMemory()
		a.rates = &rateLimits{counter: memory, global: memory, fallback: ratelimit.NewMemory()}
	}
	return a.rates
}

func (a *App) rateLimiter(counter ratelimit.Counter, cfg limiter.Config) fiber.Handler {
	rates := a.limits()
	reached := cfg.LimitReached
	if reached == nil {
		reached = func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusTooManyRequests) }
	}
	cfg.LimitReached = func(c fiber.Ctx) error {
		rates.rejected.Add(1)
		return reached(c)
	}
	return ratelimit.New(counter, rates.fallback, func(err error) {
		rates.storeErrors.Add(1)
		now := time.Now().Unix()
		if last := rates.reportedAt.Load(); now-last >= 60 && rates.reportedAt.CompareAndSwap(last, now) {
			a.Log.Warn().Err(err).Msg("ratelimit: the shared counters failed, counting in this process meanwhile")
		}
	}, cfg)
}

// writeMetrics appends the limiters' series to /api/metrics.
func (r *rateLimits) writeMetrics(w io.Writer) error {
	shared := 0
	if _, ok := r.counter.(*ratelimit.Database); ok {
		shared = 1
	}
	_, err := fmt.Fprintf(w,
		"# HELP omega_ratelimit_shared Whether the rate limiters count in the database shared by every replica (1) or in this process (0)\n"+
			"# TYPE omega_ratelimit_shared gauge\nomega_ratelimit_shared %d\n"+
			"# HELP omega_ratelimit_store_errors_total Rate limit hits this process counted in memory because the shared counters failed\n"+
			"# TYPE omega_ratelimit_store_errors_total counter\nomega_ratelimit_store_errors_total %d\n"+
			"# HELP omega_ratelimit_rejected_total Requests this process answered 429 Too Many Requests\n"+
			"# TYPE omega_ratelimit_rejected_total counter\nomega_ratelimit_rejected_total %d\n",
		shared, r.storeErrors.Load(), r.rejected.Load())
	return err
}
