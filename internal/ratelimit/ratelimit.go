// Package ratelimit counts requests per key in fixed windows, in memory or in
// the database, so that a limit holds across every replica of the API rather
// than being multiplied by their number.
//
// New takes Fiber's own limiter.Config (Max, Expiration, KeyGenerator, Next,
// LimitReached), so a route moves from limiter.New to a shared counter by
// changing the constructor only. Only the fixed window is supported.
package ratelimit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/limiter"
)

// Counter counts the hits of one key in its current window.
type Counter interface {
	// Hit adds one hit to key and returns the hits of the window, this one
	// included, and when the window ends. A window starts at the first hit.
	Hit(ctx context.Context, key string, window time.Duration, now time.Time) (int, time.Time, error)
}

// maxKeyLength bounds a key before it reaches a store: a key built from a
// header could otherwise be as long as the client likes. 191 fits a MySQL
// utf8mb4 index.
const maxKeyLength = 191

// boundKey keeps a short key as it is and replaces a long one with its digest.
func boundKey(key string) string {
	if len(key) <= maxKeyLength {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// New returns a fixed-window limiter counting on counter. When the counter
// fails (the database is down), fallback counts instead, in this process
// only, and onError hears of it: the limit degrades to per process rather
// than to no limit at all, and a request is never refused for the store's
// failure. fallback and onError may be nil.
func New(counter, fallback Counter, onError func(error), cfg limiter.Config) fiber.Handler {
	if cfg.Max <= 0 {
		cfg.Max = 5
	}
	if cfg.Expiration <= 0 {
		cfg.Expiration = time.Minute
	}
	if cfg.KeyGenerator == nil {
		cfg.KeyGenerator = func(c fiber.Ctx) string { return c.IP() }
	}
	if cfg.LimitReached == nil {
		cfg.LimitReached = func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusTooManyRequests) }
	}
	if counter == nil {
		counter = NewMemory()
	}
	if fallback == nil {
		fallback = NewMemory()
	}

	return func(c fiber.Ctx) error {
		if cfg.Next != nil && cfg.Next(c) {
			return c.Next()
		}
		key := boundKey(cfg.KeyGenerator(c))
		now := time.Now()
		hits, resets, err := counter.Hit(c.Context(), key, cfg.Expiration, now)
		if err != nil {
			if onError != nil {
				onError(err)
			}
			hits, resets, _ = fallback.Hit(c.Context(), key, cfg.Expiration, now)
		}
		wait := int64(resets.Sub(now).Round(time.Second) / time.Second)
		if wait < 1 {
			wait = 1
		}
		if hits > cfg.Max {
			if !cfg.DisableHeaders {
				c.Set(fiber.HeaderRetryAfter, strconv.FormatInt(wait, 10))
			}
			return cfg.LimitReached(c)
		}
		if !cfg.DisableHeaders {
			c.Set("X-RateLimit-Limit", strconv.Itoa(cfg.Max))
			c.Set("X-RateLimit-Remaining", strconv.Itoa(cfg.Max-hits))
			c.Set("X-RateLimit-Reset", strconv.FormatInt(wait, 10))
		}
		return c.Next()
	}
}

// Memory counts in this process only.
type Memory struct {
	mu      sync.Mutex
	windows map[string]memoryWindow
	swept   time.Time
}

type memoryWindow struct {
	hits int
	ends time.Time
}

func NewMemory() *Memory { return &Memory{windows: map[string]memoryWindow{}} }

func (m *Memory) Hit(_ context.Context, key string, window time.Duration, now time.Time) (int, time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Expired windows are swept once a window at most, so that the map does
	// not grow with every address ever seen.
	if now.Sub(m.swept) > time.Minute {
		for stored, current := range m.windows {
			if !now.Before(current.ends) {
				delete(m.windows, stored)
			}
		}
		m.swept = now
	}
	current, ok := m.windows[key]
	if !ok || !now.Before(current.ends) {
		current = memoryWindow{ends: now.Add(window)}
	}
	current.hits++
	m.windows[key] = current
	return current.hits, current.ends, nil
}
