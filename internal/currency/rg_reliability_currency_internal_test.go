package currency

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// provider is a local rate provider whose answer and latency the test sets.
type provider struct {
	calls atomic.Int32
	mu    sync.Mutex
	body  string
	delay time.Duration
}

func (p *provider) set(body string, delay time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.body, p.delay = body, delay
}

func (p *provider) serve(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		p.calls.Add(1)
		p.mu.Lock()
		body, delay := p.body, p.delay
		p.mu.Unlock()
		time.Sleep(delay)
		if body == "" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestABurstOnAnEmptyTableAsksTheProviderOnce(t *testing.T) {
	remote := &provider{}
	remote.set(`{"rates":{"USD":1.10}}`, 100*time.Millisecond)
	exchange := New(Config{Endpoint: remote.serve(t)})

	var wait sync.WaitGroup
	for range 20 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if got := exchange.Convert(context.Background(), 1000, "USD"); got != 1100 {
				t.Errorf("Convert = %d, want 1100", got)
			}
		}()
	}
	wait.Wait()
	if got := remote.calls.Load(); got != 1 {
		t.Errorf("the provider was asked %d times for one burst, want 1", got)
	}
}

func TestAFailedFetchHoldsTheProviderBackForRetryAfter(t *testing.T) {
	remote := &provider{}
	exchange := New(Config{Endpoint: remote.serve(t)})
	clock := time.Now()
	exchange.now = func() time.Time { return clock }
	ctx := context.Background()

	for range 10 {
		if got := exchange.Convert(ctx, 1000, "USD"); got != 1000 {
			t.Fatalf("Convert = %d with the provider down, want the amount unchanged", got)
		}
	}
	if got := remote.calls.Load(); got != 1 {
		t.Fatalf("the provider was asked %d times while down, want 1 per RetryAfter", got)
	}

	remote.set(`{"rates":{"USD":1.10}}`, 0)
	clock = clock.Add(RetryAfter + time.Second)
	if got := exchange.Convert(ctx, 1000, "USD"); got != 1100 {
		t.Fatalf("Convert = %d once the provider is back, want 1100", got)
	}
	if got := remote.calls.Load(); got != 2 {
		t.Errorf("calls = %d, want a second try after RetryAfter", got)
	}
}

func TestAnExpiredTableIsServedWithoutWaitingForTheProvider(t *testing.T) {
	remote := &provider{}
	remote.set(`{"rates":{"USD":1.10}}`, 0)
	exchange := New(Config{Endpoint: remote.serve(t), TTL: time.Hour})
	clock := time.Now()
	var clockMu sync.Mutex
	exchange.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	ctx := context.Background()

	if got := exchange.Convert(ctx, 1000, "USD"); got != 1100 {
		t.Fatalf("Convert = %d", got)
	}

	// The table expires and the provider becomes slow with a new rate.
	remote.set(`{"rates":{"USD":1.20}}`, 500*time.Millisecond)
	clockMu.Lock()
	clock = clock.Add(2 * time.Hour)
	clockMu.Unlock()

	started := time.Now()
	if got := exchange.Convert(ctx, 1000, "USD"); got != 1100 {
		t.Fatalf("Convert = %d, want the held rate while the new one is fetched", got)
	}
	if waited := time.Since(started); waited > 250*time.Millisecond {
		t.Errorf("the caller waited %v on the provider although a table was held", waited)
	}

	deadline := time.Now().Add(5 * time.Second)
	for exchange.Convert(ctx, 1000, "USD") != 1200 {
		if time.Now().After(deadline) {
			t.Fatal("the background fetch never replaced the expired table")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := remote.calls.Load(); got != 2 {
		t.Errorf("calls = %d, want one background fetch for all the callers", got)
	}
}

func TestUnusableRatesAreDropped(t *testing.T) {
	remote := &provider{}
	remote.set(`{"rates":{"USD":-1.1,"GBP":0,"jpy":160}}`, 0)
	exchange := New(Config{Endpoint: remote.serve(t)})
	ctx := context.Background()

	if err := exchange.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := exchange.Rate(ctx, "USD"); ok {
		t.Error("a negative rate was kept")
	}
	if _, ok := exchange.Rate(ctx, "GBP"); ok {
		t.Error("a zero rate was kept")
	}
	if rate, ok := exchange.Rate(ctx, "JPY"); !ok || rate != 160 {
		t.Errorf("JPY = %v, %v (codes are normalised)", rate, ok)
	}

	remote.set(`{"rates":{"USD":0}}`, 0)
	if err := exchange.Refresh(ctx); !errors.Is(err, ErrNoRate) {
		t.Errorf("Refresh = %v, want ErrNoRate", err)
	}
	if rate, ok := exchange.Rate(ctx, "JPY"); !ok || rate != 160 {
		t.Error("a useless answer replaced the table held")
	}
}

func TestAnOversizedAnswerIsRefused(t *testing.T) {
	remote := &provider{}
	remote.set(`{"rates":{"USD":1.1},"padding":"`+strings.Repeat("x", 2<<20)+`"}`, 0)
	exchange := New(Config{Endpoint: remote.serve(t)})
	if err := exchange.Refresh(context.Background()); err == nil {
		t.Fatal("a 2 MiB answer was read whole")
	}
}
