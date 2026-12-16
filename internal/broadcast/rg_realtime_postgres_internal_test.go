package broadcast

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"omega/internal/database"
)

// postgresReplica opens its own pool on the PostgreSQL of
// OMEGA_TEST_POSTGRES_DSN, as a separate replica would, and returns a
// listening hub on channel. The test is skipped without the variable.
func postgresReplica(t *testing.T, channel string) (*Hub, *PostgresBus, *gorm.DB) {
	t.Helper()
	dsn := os.Getenv(database.PostgresTestEnv)
	if dsn == "" {
		t.Skipf("%s is not set", database.PostgresTestEnv)
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("postgres: %v", err)
	}
	bus, err := NewPostgresBus(db, channel)
	if err != nil {
		t.Fatal(err)
	}
	bus.retry, bus.maxRetry = 20*time.Millisecond, 200*time.Millisecond
	hub := New().UseBus(bus, true, nil)
	t.Cleanup(func() {
		hub.StopBus()
		if pool, err := db.DB(); err == nil {
			_ = pool.Close()
		}
	})
	return hub, bus, db
}

// listeners counts the sessions that hold LISTEN on channel.
func listeners(t *testing.T, db *gorm.DB, channel string) int64 {
	t.Helper()
	var count int64
	if err := db.Raw("SELECT count(*) FROM pg_stat_activity WHERE query = ? AND state = 'idle'",
		"LISTEN "+channel).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func waitListeners(t *testing.T, db *gorm.DB, channel string, want int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for listeners(t, db, channel) != want {
		if time.Now().After(deadline) {
			t.Fatalf("%d sessions listen on %s, want %d", listeners(t, db, channel), channel, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func uniqueChannel() string { return fmt.Sprintf("omega_rg_%d", time.Now().UnixNano()) }

func TestRgRealtimePostgresCarriesMessagesAcrossReplicas(t *testing.T) {
	channel := uniqueChannel()
	a, _, dbA := postgresReplica(t, channel)
	b, _, _ := postgresReplica(t, channel)
	waitListeners(t, dbA, channel, 2)

	onA := a.subscribe([]string{"user.1"})
	onB := b.subscribe([]string{"user.1"})
	other := b.subscribe([]string{"user.2"})
	t.Cleanup(func() { a.unsubscribe(onA); b.unsubscribe(onB); b.unsubscribe(other) })

	if delivered, err := a.Send("user.1", "invoice.paid", map[string]any{"id": 42, "note": "réglé"}); err != nil || delivered != 1 {
		t.Fatalf("Send: delivered %d, err %v", delivered, err)
	}

	got := receive(t, onB)
	raw, _ := got.Data.(json.RawMessage)
	if got.Event != "invoice.paid" || string(raw) != `{"id":42,"note":"réglé"}` {
		t.Fatalf("replica B got %+v (%s)", got, raw)
	}
	if local := receive(t, onA); local.Event != "invoice.paid" {
		t.Fatalf("replica A got %+v", local)
	}
	time.Sleep(300 * time.Millisecond)
	quiet(t, onA, "replica A heard its own NOTIFY")
	quiet(t, onB, "replica B heard the message twice")
	quiet(t, other, "a subscriber of another channel heard the message")
}

func TestRgRealtimePostgresLimitHoldsOnTheRealServer(t *testing.T) {
	channel := uniqueChannel()
	a, busA, dbA := postgresReplica(t, channel)
	b, _, _ := postgresReplica(t, channel)
	waitListeners(t, dbA, channel, 2)
	onB := b.subscribe([]string{"c"})
	t.Cleanup(func() { b.unsubscribe(onB) })

	// The largest message the hub accepts goes through NOTIFY whole.
	overhead := len(fmt.Sprintf(`{"n":"%s","c":"c","e":"e","d":""}`, a.BusNode()))
	largest := strings.Repeat("é", (MaxBusPayload-overhead)/2)
	if _, err := a.Send("c", "e", largest); err != nil {
		t.Fatalf("the largest accepted message: %v", err)
	}
	got := receive(t, onB)
	var text string
	if raw, _ := got.Data.(json.RawMessage); json.Unmarshal(raw, &text) != nil || text != largest {
		t.Fatalf("the message arrived altered (%d bytes)", len(text))
	}

	// One byte more is refused before PostgreSQL sees it.
	if _, err := a.Send("c", "e", largest+"xx"); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("err = %v, want ErrPayloadTooLarge", err)
	}
	quiet(t, onB, "a refused message reached the other replica")

	// PostgreSQL itself refuses 8000 bytes: the margin is needed.
	err := busA.db.Exec("SELECT pg_notify(?, ?)", channel, strings.Repeat("x", 8000)).Error
	if err == nil {
		t.Fatal("PostgreSQL accepted an 8000-byte payload: the limit can be revisited")
	}
}

func TestRgRealtimePostgresListenerReconnects(t *testing.T) {
	channel := uniqueChannel()
	a, _, dbA := postgresReplica(t, channel)
	b, _, _ := postgresReplica(t, channel)
	waitListeners(t, dbA, channel, 2)
	onB := b.subscribe([]string{"c"})
	t.Cleanup(func() { b.unsubscribe(onB) })

	// Kill every LISTEN session: both replicas lose their listener.
	if err := dbA.Exec("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query = ?",
		"LISTEN "+channel).Error; err != nil {
		t.Fatal(err)
	}
	waitListeners(t, dbA, channel, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		if _, err := a.Send("c", "after", 1); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-onB.inbox:
			if got.Event != "after" {
				t.Fatalf("got %+v", got)
			}
			return
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("no message crossed after the listener was killed")
		}
	}
}
