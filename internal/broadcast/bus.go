package broadcast

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// A Bus carries what one process publishes to the hubs of the other
// processes: the API replicas, the queue workers and the scheduler each hold
// their own Hub, and a message published by a worker or by one replica must
// reach a browser connected to another replica. Without a bus (SQLite or
// MySQL, a single process) the hub stays in memory.
//
// The bus only carries messages. Who may hear a channel is decided when a
// stream or a socket joins it, by the Grant of the replica that holds the
// connection (the broadcast.listen policy), and asked again while it stays
// open: a message that arrives over the bus reaches the local subscribers of
// its channel and nobody else, exactly like a local Publish.
//
// Delivery is at most once and best effort, like the hub itself: a message
// published while a listener reconnects is not replayed.
type Bus interface {
	// Send relays one message to the other processes.
	Send(ctx context.Context, envelope Envelope) error
	// Listen delivers the messages of the other processes until ctx ends.
	Listen(ctx context.Context, deliver func(Envelope)) error
}

// Envelope is a message on the bus. Node names the process that published
// it, so that a process ignores its own messages when they come back: it
// already delivered them to its subscribers when they were published.
type Envelope struct {
	Node    string          `json:"n"`
	Channel string          `json:"c"`
	Event   string          `json:"e"`
	Data    json.RawMessage `json:"d,omitempty"`
}

// MaxBusPayload bounds an encoded envelope. PostgreSQL refuses a NOTIFY
// payload of 8000 bytes or more; the margin keeps clear of it whatever the
// encoding of the channel and event names.
const MaxBusPayload = 7000

// ErrPayloadTooLarge is returned by Send for a message whose encoded envelope
// is over MaxBusPayload while a bus is in use. Nothing is delivered, not even
// locally: a message that reached only the clients of one replica would be a
// bug that shows only under load. Send an id and let the client fetch the
// rest.
var ErrPayloadTooLarge = errors.New("broadcast: message too large for the cross-replica bus")

// outboxSize bounds the messages waiting for the bus. Past it new messages
// are dropped (and counted) for the other processes: the local subscribers
// still get them.
const outboxSize = 1024

// drainTimeout bounds how long StopBus spends sending what is still queued.
const drainTimeout = 2 * time.Second

// relay is the hub's side of a bus: a bounded outbox drained by one
// goroutine, so that a slow database never holds up a Publish.
type relay struct {
	bus     Bus
	node    string
	outbox  chan Envelope
	dropped atomic.Uint64
	stop    chan struct{}
	cancel  context.CancelFunc
	done    sync.WaitGroup
	onError func(error)
}

// newNode names this process on the bus.
func newNode() string {
	raw := make([]byte, 8)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)
}

// UseBus connects the hub to the other processes. listen says whether this
// process delivers what the others publish: only a process serving streams
// and sockets needs to (a worker only sends). onError hears the bus's
// failures (the caller logs them); it may be nil. A second call keeps the
// first bus.
func (h *Hub) UseBus(bus Bus, listen bool, onError func(error)) *Hub {
	if bus == nil {
		return h
	}
	h.mu.Lock()
	if h.relay != nil {
		h.mu.Unlock()
		return h
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &relay{
		bus:     bus,
		node:    newNode(),
		outbox:  make(chan Envelope, outboxSize),
		stop:    make(chan struct{}),
		cancel:  cancel,
		onError: onError,
	}
	h.relay = r
	h.mu.Unlock()

	r.done.Add(1)
	go func() {
		defer r.done.Done()
		// Not ctx: a send under way when StopBus is called must finish, and
		// each Bus bounds its own sends.
		r.sendLoop(context.Background())
	}()
	if listen {
		r.done.Add(1)
		go func() {
			defer r.done.Done()
			err := bus.Listen(ctx, func(envelope Envelope) {
				if envelope.Node == r.node {
					return
				}
				h.deliver(envelope.Channel, envelope.Event, envelope.Data)
			})
			if err != nil && ctx.Err() == nil {
				r.report(err)
			}
		}()
	}
	return h
}

// sendLoop drains the outbox until StopBus, then sends what is left within
// drainTimeout.
func (r *relay) sendLoop(ctx context.Context) {
	for {
		select {
		case envelope := <-r.outbox:
			r.forward(ctx, envelope)
		case <-r.stop:
			drain, cancel := context.WithTimeout(context.Background(), drainTimeout)
			defer cancel()
			for {
				select {
				case envelope := <-r.outbox:
					if drain.Err() != nil {
						r.dropped.Add(1)
						continue
					}
					r.forward(drain, envelope)
				default:
					return
				}
			}
		}
	}
}

func (r *relay) forward(ctx context.Context, envelope Envelope) {
	if err := r.bus.Send(ctx, envelope); err != nil {
		r.dropped.Add(1)
		r.report(err)
	}
}

func (r *relay) report(err error) {
	if r.onError != nil {
		r.onError(err)
	}
}

// StopBus disconnects the hub from the other processes after sending what is
// still queued (for at most drainTimeout), and waits for its goroutines.
// Publish stays local afterwards. Call it before closing the database the
// bus runs on.
func (h *Hub) StopBus() {
	h.mu.Lock()
	r := h.relay
	h.relay = nil
	h.mu.Unlock()
	if r == nil {
		return
	}
	close(r.stop)
	r.cancel()
	r.done.Wait()
}

// BusNode names this process on the bus; empty without a bus.
func (h *Hub) BusNode() string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.relay == nil {
		return ""
	}
	return h.relay.node
}

// BusDropped counts the messages that never left this process: outbox full,
// or the bus refused them.
func (h *Hub) BusDropped() uint64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.relay == nil {
		return 0
	}
	return h.relay.dropped.Load()
}

// envelope encodes a message for the bus, refusing one over MaxBusPayload.
func (r *relay) envelope(channel, event string, data any) (Envelope, error) {
	encoded, err := json.Marshal(data)
	if err != nil {
		return Envelope{}, fmt.Errorf("broadcast: encoding the message: %w", err)
	}
	envelope := Envelope{Node: r.node, Channel: channel, Event: event, Data: encoded}
	whole, err := json.Marshal(envelope)
	if err != nil {
		return Envelope{}, fmt.Errorf("broadcast: encoding the message: %w", err)
	}
	if len(whole) > MaxBusPayload {
		return Envelope{}, fmt.Errorf("%w: %d bytes on channel %q, at most %d (send an id and let the client fetch the rest)",
			ErrPayloadTooLarge, len(whole), channel, MaxBusPayload)
	}
	return envelope, nil
}

// enqueue hands an encoded message to the bus without waiting.
func (r *relay) enqueue(envelope Envelope) {
	select {
	case r.outbox <- envelope:
	default:
		r.dropped.Add(1)
		r.report(errors.New("broadcast: bus outbox full, message kept on this replica"))
	}
}

// MemoryBus links hubs inside one process, for the tests: it behaves as the
// PostgreSQL bus does between processes, echo included.
type MemoryBus struct {
	mu        sync.Mutex
	listeners map[int]func(Envelope)
	next      int
	sent      atomic.Uint64
}

func NewMemoryBus() *MemoryBus { return &MemoryBus{listeners: map[int]func(Envelope){}} }

func (b *MemoryBus) Send(_ context.Context, envelope Envelope) error {
	b.sent.Add(1)
	b.mu.Lock()
	listeners := make([]func(Envelope), 0, len(b.listeners))
	for _, listener := range b.listeners {
		listeners = append(listeners, listener)
	}
	b.mu.Unlock()
	for _, listener := range listeners {
		listener(envelope)
	}
	return nil
}

// Sent counts the envelopes handed to the bus.
func (b *MemoryBus) Sent() uint64 { return b.sent.Load() }

// Listening counts the hubs listening on the bus.
func (b *MemoryBus) Listening() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.listeners)
}

func (b *MemoryBus) Listen(ctx context.Context, deliver func(Envelope)) error {
	b.mu.Lock()
	id := b.next
	b.next++
	b.listeners[id] = deliver
	b.mu.Unlock()
	<-ctx.Done()
	b.mu.Lock()
	delete(b.listeners, id)
	b.mu.Unlock()
	return nil
}
