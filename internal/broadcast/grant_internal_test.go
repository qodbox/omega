package broadcast

import (
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	client "github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v3"
)

func TestASubscriberWithoutChannelsHearsNothing(t *testing.T) {
	hub := New()
	quiet := hub.subscribe(nil)
	t.Cleanup(func() { hub.unsubscribe(quiet) })

	if delivered := hub.Publish("anything", "tick", 1); delivered != 0 {
		t.Fatalf("a subscriber with no channel heard a publish: %d", delivered)
	}
}

func TestAStreamRefusesAChannelOutsideItsGrant(t *testing.T) {
	hub := New()
	app := streamAppWith(hub, func(fiber.Ctx) Grant { return Grant{Channels: []string{"users.1"}} })

	resp, err := app.Test(httptest.NewRequest("GET", "/events?channels=users.2", nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != fiber.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if hub.Count() != 0 {
		t.Fatalf("a refused stream registered a subscriber")
	}
}

func TestAStreamWithoutAGrantHearsNothing(t *testing.T) {
	hub := New()
	app := fiber.New()
	app.Get("/events", hub.Stream(time.Second))

	resp, err := app.Test(httptest.NewRequest("GET", "/events?channels=orders", nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != fiber.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func TestAStreamRefusesTooManyChannels(t *testing.T) {
	hub := New()
	app := streamApp(hub)

	names := make([]string, MaxChannelsPerConnection+1)
	for i := range names {
		names[i] = "c" + strings.Repeat("x", i)
	}
	resp, err := app.Test(httptest.NewRequest("GET", "/events?channels="+strings.Join(names, ","), nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != fiber.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestOneOwnerHoldsABoundedNumberOfConnections(t *testing.T) {
	hub := New().LimitPerOwner(1)
	if !hub.claim("user:1") {
		t.Fatal("the first slot was refused")
	}
	if hub.claim("user:1") {
		t.Fatal("a second connection past the limit was admitted")
	}
	if !hub.claim("user:2") {
		t.Fatal("another owner was refused")
	}
	hub.release("user:1")
	if !hub.claim("user:1") {
		t.Fatal("a released slot was not given back")
	}

	app := streamAppWith(hub, func(fiber.Ctx) Grant { return Grant{Channels: []string{"a"}, Owner: "user:1"} })
	resp, err := app.Test(httptest.NewRequest("GET", "/events", nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != fiber.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}
}

func TestASocketMaySubscribeOnlyToItsGrant(t *testing.T) {
	hub := New()
	c := socketServerWith(t, hub, nil, func(fiber.Ctx) Grant {
		return Grant{Channels: []string{"users.1"}, Owner: "user:1"}
	})

	waitForCount(t, hub, 1)
	// The opening channel is heard without a subscribe.
	if delivered := hub.Publish("users.1", "hello", 1); delivered != 1 {
		t.Fatalf("the opening channel was not heard: %d", delivered)
	}
	c.expect(t, "hello")

	c.send(t, map[string]any{"action": "subscribe", "channel": "users.2"})
	if frame := c.expect(t, "error"); frame["data"] != "this channel is not yours to hear" {
		t.Fatalf("data = %v", frame["data"])
	}
	if delivered := hub.Publish("users.2", "secret", 1); delivered != 0 {
		t.Fatalf("another account's channel reached the socket: %d", delivered)
	}
}

func TestASocketWithoutAGrantHearsNothing(t *testing.T) {
	hub := New()
	c := socketServerWith(t, hub, nil, func(fiber.Ctx) Grant { return Grant{} })

	c.send(t, map[string]any{"action": "subscribe", "channel": "orders"})
	c.expect(t, "error")
	if delivered := hub.Publish("orders", "created", 1); delivered != 0 {
		t.Fatalf("a socket without a grant heard: %d", delivered)
	}
}

func TestASocketRefusesAnOversizedMessage(t *testing.T) {
	hub := New()
	c := socketServer(t, hub, nil)

	big := `{"action":"subscribe","channel":"` + strings.Repeat("x", MaxMessageSize) + `"}`
	if err := c.conn.WriteMessage(client.TextMessage, []byte(big)); err != nil {
		t.Fatal(err)
	}
	_ = c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			break
		}
	}
	waitForCount(t, hub, 0)
}

func TestASocketWhoseAccountFallsIsClosed(t *testing.T) {
	hub := New().RecheckEvery(20 * time.Millisecond)
	var alive atomic.Bool
	alive.Store(true)
	c := socketServerWith(t, hub, nil, func(fiber.Ctx) Grant {
		return Grant{Channels: []string{"users.1"}, Alive: alive.Load}
	})
	waitForCount(t, hub, 1)

	alive.Store(false)
	_ = c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			break
		}
	}
	waitForCount(t, hub, 0)
}

func TestARevokedChannelIsDroppedFromASocket(t *testing.T) {
	hub := New().RecheckEvery(20 * time.Millisecond)
	var allowed atomic.Bool
	allowed.Store(true)
	c := socketServerWith(t, hub, nil, func(fiber.Ctx) Grant {
		return Grant{Channels: []string{"admin"}, Allow: func(string) bool { return allowed.Load() }}
	})
	waitForCount(t, hub, 1)

	allowed.Store(false)
	if frame := c.expect(t, "revoked"); frame["data"] != "admin" {
		t.Fatalf("data = %v", frame["data"])
	}
	if delivered := hub.Publish("admin", "secret", 1); delivered != 0 {
		t.Fatalf("a revoked channel still reached the socket: %d", delivered)
	}
}

func TestAStreamWhoseAccountFallsEnds(t *testing.T) {
	hub := New().RecheckEvery(20 * time.Millisecond)
	var alive atomic.Bool
	alive.Store(true)
	app := streamAppWith(hub, func(fiber.Ctx) Grant {
		return Grant{Channels: []string{"users.1"}, Alive: alive.Load}
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = app.Test(httptest.NewRequest("GET", "/events", nil), fiber.TestConfig{Timeout: 3 * time.Second})
	}()
	waitFor(t, "the stream opens", func() bool { return hub.Count() == 1 })

	alive.Store(false)
	waitFor(t, "the stream ends", func() bool { return hub.Count() == 0 })
	<-done
}
