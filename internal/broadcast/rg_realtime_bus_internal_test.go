package broadcast

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// waitFor polls cond for up to two seconds.
func busWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// receive takes one message from the inbox, or fails after a second.
func receive(t *testing.T, client *subscriber) Message {
	t.Helper()
	select {
	case message := <-client.inbox:
		return message
	case <-time.After(time.Second):
		t.Fatal("no message arrived")
		return Message{}
	}
}

// quiet checks that nothing more arrives for a short while.
func quiet(t *testing.T, client *subscriber, why string) {
	t.Helper()
	select {
	case message := <-client.inbox:
		t.Fatalf("%s: got %+v", why, message)
	case <-time.After(100 * time.Millisecond):
	}
}

// replica is a hub on bus, listening, with a cleanup.
func replica(t *testing.T, bus Bus, listen bool) *Hub {
	t.Helper()
	hub := New().UseBus(bus, listen, nil)
	t.Cleanup(hub.StopBus)
	return hub
}

type errorLog struct {
	mu   sync.Mutex
	errs []error
}

func (l *errorLog) add(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, err)
}

func (l *errorLog) all() []error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]error(nil), l.errs...)
}

func TestRgRealtimeOversizeMessageIsRefusedNotTruncated(t *testing.T) {
	bus := NewMemoryBus()
	var log errorLog
	hub := New().UseBus(bus, true, log.add)
	t.Cleanup(hub.StopBus)
	client := hub.subscribe([]string{"orders"})
	t.Cleanup(func() { hub.unsubscribe(client) })

	big := strings.Repeat("x", MaxBusPayload)
	delivered, err := hub.Send("orders", "created", map[string]string{"blob": big})
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("err = %v, want ErrPayloadTooLarge", err)
	}
	if !strings.Contains(err.Error(), "7000") || !strings.Contains(err.Error(), `"orders"`) {
		t.Fatalf("the error must name the limit and the channel: %v", err)
	}
	if delivered != 0 {
		t.Fatalf("delivered = %d, want 0", delivered)
	}
	quiet(t, client, "a refused message reached a local subscriber")
	if bus.Sent() != 0 {
		t.Fatalf("a refused message went on the bus (%d)", bus.Sent())
	}

	// Publish swallows the error but reports it.
	if got := hub.Publish("orders", "created", big); got != 0 {
		t.Fatalf("Publish delivered %d oversize messages", got)
	}
	if errs := log.all(); len(errs) != 1 || !errors.Is(errs[0], ErrPayloadTooLarge) {
		t.Fatalf("the error hook heard %v", errs)
	}

	// Just under the limit passes.
	fits := strings.Repeat("y", MaxBusPayload-100)
	if delivered, err := hub.Send("orders", "created", fits); err != nil || delivered != 1 {
		t.Fatalf("a message under the limit: delivered %d, err %v", delivered, err)
	}
	receive(t, client)

	// An encoding failure is an error too, never a silent drop.
	if _, err := hub.Send("orders", "created", make(chan int)); err == nil {
		t.Fatal("an unencodable message was accepted")
	}
}

func TestRgRealtimePostgresBusRefusesOversizeEnvelopes(t *testing.T) {
	bus := &PostgresBus{channel: DefaultPostgresChannel}
	err := bus.Send(context.Background(), Envelope{Channel: "c", Data: json.RawMessage(`"` + strings.Repeat("z", MaxBusPayload) + `"`)})
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("err = %v, want ErrPayloadTooLarge", err)
	}
}

func TestRgRealtimeWithoutBusThereIsNoLimit(t *testing.T) {
	hub := New()
	client := hub.subscribe([]string{"orders"})
	t.Cleanup(func() { hub.unsubscribe(client) })

	delivered, err := hub.Send("orders", "created", strings.Repeat("x", 3*MaxBusPayload))
	if err != nil || delivered != 1 {
		t.Fatalf("in-process: delivered %d, err %v", delivered, err)
	}
	if hub.BusNode() != "" || hub.BusDropped() != 0 {
		t.Fatal("a hub without a bus reports one")
	}
}

func TestRgRealtimeEchoIsIgnoredAndOtherReplicasHear(t *testing.T) {
	bus := NewMemoryBus()
	a := replica(t, bus, true)
	b := replica(t, bus, true)
	busWaitFor(t, "both replicas listening", func() bool { return bus.Listening() == 2 })
	if a.BusNode() == "" || a.BusNode() == b.BusNode() {
		t.Fatalf("node ids must be set and distinct: %q %q", a.BusNode(), b.BusNode())
	}

	onA := a.subscribe([]string{"room"})
	onB := b.subscribe([]string{"room"})
	t.Cleanup(func() { a.unsubscribe(onA); b.unsubscribe(onB) })

	if delivered, err := a.Send("room", "said", map[string]string{"text": "hi"}); err != nil || delivered != 1 {
		t.Fatalf("Send: delivered %d, err %v", delivered, err)
	}

	local := receive(t, onA)
	if local.Event != "said" {
		t.Fatalf("local event = %q", local.Event)
	}
	quiet(t, onA, "the publishing replica heard its own echo")

	remote := receive(t, onB)
	raw, ok := remote.Data.(json.RawMessage)
	if remote.Event != "said" || !ok || string(raw) != `{"text":"hi"}` {
		t.Fatalf("remote = %+v", remote)
	}
	quiet(t, onB, "the other replica heard the message twice")
}

func TestRgRealtimeBusOnlyReachesSubscribersTheGrantAdmitted(t *testing.T) {
	bus := NewMemoryBus()
	a := replica(t, bus, true)
	b := replica(t, bus, true)
	busWaitFor(t, "both replicas listening", func() bool { return bus.Listening() == 2 })

	// On replica B, user 2 was admitted to its own channel only.
	allowed := map[string]bool{"user.2": true}
	var mu sync.Mutex
	grant := Grant{Allow: func(channel string) bool {
		mu.Lock()
		defer mu.Unlock()
		return allowed[channel]
	}}
	socket := &Socket{client: b.subscribe(nil), hub: b, grant: grant}
	t.Cleanup(func() { b.unsubscribe(socket.client) })
	if socket.Subscribe("user.1") {
		t.Fatal("replica B admitted a channel its policy refuses")
	}
	if !socket.Subscribe("user.2") {
		t.Fatal("replica B refused an allowed channel")
	}

	a.Publish("user.1", "secret", "for user 1")
	quiet(t, socket.client, "a remote message reached a channel the subscriber was never admitted to")

	a.Publish("user.2", "hello", "for user 2")
	if got := receive(t, socket.client); got.Event != "hello" {
		t.Fatalf("got %+v", got)
	}

	// The policy changes on B: the review drops the channel, and the next
	// remote message no longer reaches it.
	mu.Lock()
	allowed["user.2"] = false
	mu.Unlock()
	if alive, revoked := b.review(grant, socket.client); !alive || len(revoked) != 1 {
		t.Fatalf("review: alive %v revoked %v", alive, revoked)
	}
	a.Publish("user.2", "hello", "after revocation")
	quiet(t, socket.client, "a revoked channel still heard the bus")
}

func TestRgRealtimeSenderOnlyProcessDoesNotListen(t *testing.T) {
	bus := NewMemoryBus()
	api := replica(t, bus, true)
	worker := replica(t, bus, false)
	busWaitFor(t, "the api listening", func() bool { return bus.Listening() == 1 })
	time.Sleep(20 * time.Millisecond)
	if bus.Listening() != 1 {
		t.Fatalf("the worker listens too (%d listeners)", bus.Listening())
	}

	client := api.subscribe([]string{"jobs"})
	t.Cleanup(func() { api.unsubscribe(client) })
	if delivered := worker.Publish("jobs", "done", 1); delivered != 0 {
		t.Fatalf("the worker has no subscriber, delivered %d", delivered)
	}
	if got := receive(t, client); got.Event != "done" {
		t.Fatalf("got %+v", got)
	}
}

func TestRgRealtimeStopBusDrainsThenStaysLocal(t *testing.T) {
	bus := NewMemoryBus()
	hub := New().UseBus(bus, false, nil)
	for i := range 50 {
		if _, err := hub.Send("c", "e", i); err != nil {
			t.Fatal(err)
		}
	}
	hub.StopBus()
	if bus.Sent() != 50 {
		t.Fatalf("StopBus sent %d of the 50 queued messages", bus.Sent())
	}
	if hub.BusNode() != "" {
		t.Fatal("the hub still reports a bus after StopBus")
	}
	if _, err := hub.Send("c", "e", strings.Repeat("x", 2*MaxBusPayload)); err != nil {
		t.Fatalf("after StopBus the hub is local again: %v", err)
	}
	hub.StopBus() // twice is harmless
	if hub.UseBus(nil, true, nil).BusNode() != "" {
		t.Fatal("a nil bus was installed")
	}
}

func TestRgRealtimeSecondUseBusKeepsTheFirst(t *testing.T) {
	first, second := NewMemoryBus(), NewMemoryBus()
	hub := New().UseBus(first, false, nil)
	t.Cleanup(hub.StopBus)
	node := hub.BusNode()
	hub.UseBus(second, false, nil)
	if hub.BusNode() != node {
		t.Fatal("the second bus replaced the first")
	}
	hub.Publish("c", "e", 1)
	busWaitFor(t, "the first bus to carry the message", func() bool { return first.Sent() == 1 })
	if second.Sent() != 0 {
		t.Fatal("the second bus carried a message")
	}
}

type failingBus struct{ err error }

func (b failingBus) Send(context.Context, Envelope) error { return b.err }
func (b failingBus) Listen(ctx context.Context, _ func(Envelope)) error {
	return b.err
}

func TestRgRealtimeBusFailuresAreCountedAndReported(t *testing.T) {
	var log errorLog
	boom := errors.New("database down")
	hub := New().UseBus(failingBus{err: boom}, true, log.add)
	t.Cleanup(hub.StopBus)
	client := hub.subscribe([]string{"c"})
	t.Cleanup(func() { hub.unsubscribe(client) })

	if delivered := hub.Publish("c", "e", 1); delivered != 1 {
		t.Fatalf("a failing bus must not stop local delivery (delivered %d)", delivered)
	}
	busWaitFor(t, "the failure to be counted", func() bool { return hub.BusDropped() == 1 })
	busWaitFor(t, "the send and listen failures to be reported", func() bool { return len(log.all()) == 2 })
	for _, err := range log.all() {
		if !errors.Is(err, boom) {
			t.Fatalf("reported %v", err)
		}
	}
}

type blockingBus struct{ release chan struct{} }

func (b blockingBus) Send(ctx context.Context, _ Envelope) error {
	<-b.release
	return nil
}
func (b blockingBus) Listen(ctx context.Context, _ func(Envelope)) error { <-ctx.Done(); return nil }

func TestRgRealtimeFullOutboxDropsForOtherReplicasOnly(t *testing.T) {
	bus := blockingBus{release: make(chan struct{})}
	var log errorLog
	hub := New().UseBus(bus, false, log.add)
	client := hub.subscribe([]string{"c"})
	t.Cleanup(func() { hub.unsubscribe(client) })

	// One message is held by the blocked Send, outboxSize wait, the rest drop.
	for i := range outboxSize + 10 {
		hub.Publish("c", "e", i)
	}
	if hub.BusDropped() < 9 {
		t.Fatalf("dropped %d, want at least 9", hub.BusDropped())
	}
	if len(log.all()) == 0 {
		t.Fatal("a full outbox was not reported")
	}
	close(bus.release)
	hub.StopBus()
}

func TestRgRealtimeNewPostgresBusChecksItsInputs(t *testing.T) {
	for _, bad := range []string{"Omega", "omega-broadcast", "1omega", "omega;drop", strings.Repeat("a", 64)} {
		if _, err := NewPostgresBus(nil, bad); !errors.Is(err, ErrChannelName) {
			t.Fatalf("channel %q: err = %v, want ErrChannelName", bad, err)
		}
	}
	if _, err := NewPostgresBus(nil, ""); err == nil || errors.Is(err, ErrChannelName) {
		t.Fatalf("a nil database must be refused, got %v", err)
	}
	if Supported(nil) || Supported(&gorm.DB{Config: &gorm.Config{}}) {
		t.Fatal("Supported accepted a database that is not PostgreSQL")
	}
}

// unreachablePostgres is a PostgreSQL handle on a port nobody listens on.
func unreachablePostgres(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(postgres.Open("host=127.0.0.1 port=1 user=u password=p dbname=d sslmode=disable connect_timeout=1"),
		&gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pool, err := db.DB(); err == nil {
			_ = pool.Close()
		}
	})
	return db
}

func TestRgRealtimeListenRetriesWithDoublingBackoff(t *testing.T) {
	bus, err := NewPostgresBus(unreachablePostgres(t), "")
	if err != nil {
		t.Fatal(err)
	}
	bus.retry, bus.maxRetry = time.Millisecond, 4*time.Millisecond
	var log errorLog
	bus.OnRetry(log.add)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- bus.Listen(ctx, func(Envelope) {}) }()
	busWaitFor(t, "five failed attempts", func() bool { return len(log.all()) >= 5 })
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Listen returned %v after its context ended", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Listen did not stop with its context")
	}

	want := []string{"1ms", "2ms", "4ms", "4ms", "4ms"}
	for i, err := range log.all()[:5] {
		if !strings.Contains(err.Error(), "retrying in "+want[i]) {
			t.Fatalf("attempt %d: %v, want a wait of %s", i, err, want[i])
		}
	}
}
