package broadcast

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v3"
)

type Message struct {
	Event string
	Data  any
}

// A subscriber hears the channels it holds and nothing else: an empty set is
// silence, never the whole hub. Treating "no channel" as "every channel" let
// any signed-in stream or socket that named no channel hear everything every
// other account was sent.
type subscriber struct {
	channels map[string]bool
	inbox    chan Message
	once     sync.Once

	// owner is the account holding the connection (Grant.Owner).
	owner string
}

// The limits of one connection and of one account. Every open stream or
// socket costs a goroutine or two and a share of every Publish: without a cap
// per account one signed-in caller could hold thousands.
const (
	// DefaultMaxPerOwner is how many streams and sockets one account keeps
	// open at once (a few browser tabs).
	DefaultMaxPerOwner = 8
	// MaxChannelsPerConnection bounds the channels one connection holds.
	MaxChannelsPerConnection = 64
	// DefaultRecheck is how often an open connection asks again whether its
	// account still stands and still hears each channel it holds. Rights are
	// read when a channel is joined; without this, a demoted or signed-out
	// account would keep hearing for as long as the connection stayed open.
	DefaultRecheck = 30 * time.Second
)

type Hub struct {
	mu          sync.RWMutex
	subscribers map[*subscriber]bool
	buffer      int
	dropped     atomic.Uint64

	ownersMu    sync.Mutex
	owners      map[string]int
	maxPerOwner int
	recheck     time.Duration

	// relay carries what this process publishes to the other processes'
	// hubs (UseBus); nil keeps every message in this process. Guarded by mu.
	relay *relay
}

func New() *Hub {
	return &Hub{
		subscribers: map[*subscriber]bool{},
		buffer:      16,
		owners:      map[string]int{},
		maxPerOwner: DefaultMaxPerOwner,
		recheck:     DefaultRecheck,
	}
}

// LimitPerOwner sets how many streams and sockets one owner keeps open at
// once; 0 or less removes the limit.
func (h *Hub) LimitPerOwner(max int) *Hub {
	h.ownersMu.Lock()
	h.maxPerOwner = max
	h.ownersMu.Unlock()
	return h
}

// RecheckEvery sets how often every connection opened from now on reviews its
// grant (Grant.Alive and Grant.Allow). 0 or less turns the review off.
func (h *Hub) RecheckEvery(every time.Duration) *Hub {
	h.ownersMu.Lock()
	h.recheck = every
	h.ownersMu.Unlock()
	return h
}

func (h *Hub) recheckEvery() time.Duration {
	h.ownersMu.Lock()
	defer h.ownersMu.Unlock()
	return h.recheck
}

// claim takes a connection slot for owner, or reports that it holds them
// all. An empty owner is not counted.
func (h *Hub) claim(owner string) bool {
	if owner == "" {
		return true
	}
	h.ownersMu.Lock()
	defer h.ownersMu.Unlock()
	if h.maxPerOwner > 0 && h.owners[owner] >= h.maxPerOwner {
		return false
	}
	h.owners[owner]++
	return true
}

func (h *Hub) release(owner string) {
	if owner == "" {
		return
	}
	h.ownersMu.Lock()
	defer h.ownersMu.Unlock()
	if h.owners[owner] <= 1 {
		delete(h.owners, owner)
		return
	}
	h.owners[owner]--
}

func (h *Hub) subscribe(channels []string) *subscriber { return h.subscribeAs(channels, "") }

func (h *Hub) subscribeAs(channels []string, owner string) *subscriber {
	wanted := map[string]bool{}
	for _, channel := range channels {
		wanted[channel] = true
	}

	client := &subscriber{channels: wanted, inbox: make(chan Message, h.buffer), owner: owner}

	h.mu.Lock()
	h.subscribers[client] = true
	h.mu.Unlock()
	return client
}

func (h *Hub) unsubscribe(client *subscriber) {
	h.mu.Lock()
	delete(h.subscribers, client)
	h.mu.Unlock()
	client.once.Do(func() { close(client.inbox) })
}

func (h *Hub) Shutdown() {
	h.mu.Lock()
	clients := make([]*subscriber, 0, len(h.subscribers))
	for client := range h.subscribers {
		clients = append(clients, client)
	}
	h.subscribers = map[*subscriber]bool{}
	h.mu.Unlock()

	for _, client := range clients {
		client.once.Do(func() { close(client.inbox) })
	}
}

// Publish delivers a message to the subscribers of channel, and only to them,
// on this process and, through the bus (UseBus), on every other one. It
// returns how many local subscribers took it. A message the bus refuses (see
// Send) is not delivered at all; the error goes to the bus's error hook.
func (h *Hub) Publish(channel, event string, data any) int {
	delivered, err := h.Send(channel, event, data)
	if err != nil {
		h.mu.RLock()
		r := h.relay
		h.mu.RUnlock()
		if r != nil {
			r.report(err)
		}
	}
	return delivered
}

// Send is Publish with the error: with a bus in use, a message whose encoded
// envelope is over MaxBusPayload, or that cannot be encoded, is refused with
// an error wrapping ErrPayloadTooLarge (or the encoding error) and reaches
// nobody. Without a bus there is no size limit and Send never fails.
func (h *Hub) Send(channel, event string, data any) (int, error) {
	h.mu.RLock()
	r := h.relay
	h.mu.RUnlock()

	if r == nil {
		return h.deliver(channel, event, data), nil
	}
	envelope, err := r.envelope(channel, event, data)
	if err != nil {
		return 0, err
	}
	delivered := h.deliver(channel, event, data)
	r.enqueue(envelope)
	return delivered, nil
}

// deliver hands a message to this process's subscribers of channel. The
// subscribers were admitted by their Grant when they joined the channel; a
// message from the bus goes through here too, so it reaches nobody a local
// Publish would not.
func (h *Hub) deliver(channel, event string, data any) int {
	h.mu.RLock()
	defer h.mu.RUnlock()

	delivered := 0
	for client := range h.subscribers {
		if !client.channels[channel] {
			continue
		}
		select {
		case client.inbox <- Message{Event: event, Data: data}:
			delivered++
		default:
			h.dropped.Add(1)
		}
	}
	return delivered
}

func (h *Hub) Dropped() uint64 { return h.dropped.Load() }

func (h *Hub) Count() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subscribers)
}

// review asks the grant again: whether the account still stands, and which of
// the channels the connection holds it no longer hears. Those are dropped
// from the subscriber before review returns, so nothing more reaches them.
func (h *Hub) review(grant Grant, client *subscriber) (alive bool, revoked []string) {
	if grant.Alive != nil && !grant.Alive() {
		return false, nil
	}

	h.mu.RLock()
	held := make([]string, 0, len(client.channels))
	for channel := range client.channels {
		held = append(held, channel)
	}
	h.mu.RUnlock()

	for _, channel := range held {
		if !grant.allows(channel) {
			revoked = append(revoked, channel)
		}
	}
	if len(revoked) > 0 {
		h.mu.Lock()
		for _, channel := range revoked {
			delete(client.channels, channel)
		}
		h.mu.Unlock()
	}
	return true, revoked
}

// Stream serves server-sent events on the channels named in ?channels=, or on
// the grant's own channels when none is named. Every channel asked must pass
// the grant (see Permit): a stream mounted without one hears nothing. While
// it stays open the grant is asked again every RecheckEvery: a channel no
// longer heard is dropped with a "revoked" event, and an account that no
// longer stands ends the stream.
func (h *Hub) Stream(heartbeat time.Duration) fiber.Handler {
	if heartbeat <= 0 {
		heartbeat = 25 * time.Second
	}

	return func(c fiber.Ctx) error {
		grant, _ := c.Locals(LocalsGrant).(Grant)

		wanted := splitAndTrim(c.Query("channels"))
		if len(wanted) == 0 {
			wanted = append(wanted, grant.Channels...)
		}
		if len(wanted) > MaxChannelsPerConnection {
			return fiber.NewError(fiber.StatusBadRequest,
				fmt.Sprintf("At most %d channels per stream.", MaxChannelsPerConnection))
		}
		for _, channel := range wanted {
			if !grant.allows(channel) {
				return fiber.NewError(fiber.StatusForbidden, "You may not listen to this channel.")
			}
		}

		if !h.claim(grant.Owner) {
			return fiber.NewError(fiber.StatusTooManyRequests, "Too many open connections for this account.")
		}

		c.Set(fiber.HeaderContentType, "text/event-stream")
		c.Set(fiber.HeaderCacheControl, "no-cache")
		c.Set(fiber.HeaderConnection, "keep-alive")
		c.Set("X-Accel-Buffering", "no")

		every := h.recheckEvery()

		return c.SendStreamWriter(func(w *bufio.Writer) {
			defer h.release(grant.Owner)
			client := h.subscribeAs(wanted, grant.Owner)
			defer h.unsubscribe(client)
			h.pump(w, client, grant, heartbeat, every)
		})
	}
}

// pump writes the client's messages to the stream until the client goes, the
// stream breaks or the grant falls; a heartbeat keeps proxies from closing an
// idle stream, and the grant is asked again every so often.
func (h *Hub) pump(w *bufio.Writer, client *subscriber, grant Grant, heartbeat, every time.Duration) {
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()

	var due <-chan time.Time
	if every > 0 && grant.watches() {
		recheck := time.NewTicker(every)
		defer recheck.Stop()
		due = recheck.C
	}

	if sendRaw(w, "retry: 3000\n\n") != nil {
		return
	}
	for {
		var err error
		select {
		case message, open := <-client.inbox:
			if !open {
				return
			}
			err = sendEvent(w, message.Event, message.Data)
		case <-ticker.C:
			err = sendRaw(w, ": ping\n\n")
		case <-due:
			err = h.recheckStream(w, grant, client)
		}
		if err != nil {
			return
		}
	}
}

// errFallen ends a stream whose grant no longer holds.
var errFallen = errors.New("broadcast: the grant fell")

// recheckStream asks the grant again: a fallen grant ends the stream, each
// revoked channel is announced before it goes quiet.
func (h *Hub) recheckStream(w *bufio.Writer, grant Grant, client *subscriber) error {
	alive, revoked := h.review(grant, client)
	if !alive {
		return errFallen
	}
	for _, channel := range revoked {
		if err := sendEvent(w, "revoked", map[string]any{"channel": channel}); err != nil {
			return err
		}
	}
	return nil
}

// sendEvent writes one server-sent event. A payload that cannot be encoded is
// skipped rather than ending the stream.
func sendEvent(w *bufio.Writer, event string, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, payload); err != nil {
		return err
	}
	return w.Flush()
}

func sendRaw(w *bufio.Writer, text string) error {
	if _, err := fmt.Fprint(w, text); err != nil {
		return err
	}
	return w.Flush()
}

func splitAndTrim(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
