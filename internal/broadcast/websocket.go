package broadcast

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/gofiber/contrib/v3/websocket"
	"github.com/gofiber/fiber/v3"
)

type Inbound struct {
	Action  string          `json:"action"`
	Channel string          `json:"channel"`
	Event   string          `json:"event"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type Handler func(conn *Socket, message Inbound) error

// The limits of a socket. A client only ever sends subscribe and unsubscribe
// messages, a few dozen bytes: anything bigger is refused before it is read
// into memory. A peer that answers no ping within PongWait is gone, and a
// write that cannot complete within WriteWait (a client that stopped reading)
// ends the socket instead of pinning its goroutine.
const (
	MaxMessageSize = 4096
	PongWait       = 60 * time.Second
	PingPeriod     = PongWait * 9 / 10
	WriteWait      = 10 * time.Second
)

// LocalsGrant is the Locals key Permit stores the connection's Grant under.
const LocalsGrant = "broadcast_grant"

// Grant is what a stream or a socket may hear: the channels it joins on
// opening when the client names none, and the rule every channel must pass.
// A nil Allow admits only the opening channels. A connection opened without a
// Grant hears nothing and may subscribe to nothing: the route decides who
// hears what, never the client.
type Grant struct {
	Channels []string
	Allow    func(channel string) bool

	// Owner names who holds the connection (an account). The hub keeps at
	// most LimitPerOwner connections open per owner; empty is not counted.
	Owner string

	// Alive reports whether the account behind the connection still stands
	// (it exists, its token has not expired or been revoked). It is asked
	// every RecheckEvery with Allow for every channel held; a connection
	// whose account fell is closed.
	Alive func() bool
}

func (g Grant) allows(channel string) bool {
	if channel == "" {
		return false
	}
	if g.Allow != nil {
		return g.Allow(channel)
	}
	for _, granted := range g.Channels {
		if granted == channel {
			return true
		}
	}
	return false
}

// watches reports whether a grant has anything to review.
func (g Grant) watches() bool { return g.Alive != nil || g.Allow != nil }

// Permit computes the Grant of a stream or a socket before it opens, while
// the request and its authenticated caller are still at hand.
func Permit(grant func(c fiber.Ctx) Grant) fiber.Handler {
	return func(c fiber.Ctx) error {
		c.Locals(LocalsGrant, grant(c))
		return c.Next()
	}
}

type Socket struct {
	mu     sync.Mutex
	conn   *websocket.Conn
	client *subscriber
	hub    *Hub
	grant  Grant
	closed bool
}

func (s *Socket) Send(event string, data any) error {
	payload, err := json.Marshal(map[string]any{"event": event, "data": data})
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(WriteWait)); err != nil {
		return err
	}
	return s.conn.WriteMessage(websocket.TextMessage, payload)
}

// ping sends a ping under the write lock, so it never interleaves with a
// message.
func (s *Socket) ping() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(WriteWait))
}

// shut closes the connection from a helper goroutine: the read loop then
// fails and the handler cleans up. The connection is touched only under the
// lock and only while the handler has not marked the socket closed.
func (s *Socket) shut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		_ = s.conn.Close()
	}
}

// Subscribe adds a channel to the socket, if its grant allows it. It reports
// whether the socket now hears the channel.
func (s *Socket) Subscribe(channel string) bool {
	if !s.grant.allows(channel) {
		return false
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	if !s.client.channels[channel] && len(s.client.channels) >= MaxChannelsPerConnection {
		return false
	}
	s.client.channels[channel] = true
	return true
}

func (s *Socket) Unsubscribe(channel string) {
	s.hub.mu.Lock()
	delete(s.client.channels, channel)
	s.hub.mu.Unlock()
}

func Upgrade() fiber.Handler {
	return func(c fiber.Ctx) error {
		if websocket.IsWebSocketUpgrade(c) {
			return c.Next()
		}
		return fiber.ErrUpgradeRequired
	}
}

func (h *Hub) Socket(handle Handler) fiber.Handler {
	return websocket.New(func(conn *websocket.Conn) {
		grant, _ := conn.Locals(LocalsGrant).(Grant)
		conn.SetReadLimit(MaxMessageSize)

		if !h.claim(grant.Owner) {
			_ = conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "too many connections"),
				time.Now().Add(WriteWait))
			_ = conn.Close()
			return
		}
		defer h.release(grant.Owner)

		opening := make([]string, 0, len(grant.Channels))
		for _, channel := range grant.Channels {
			if grant.allows(channel) {
				opening = append(opening, channel)
			}
		}
		client := h.subscribeAs(opening, grant.Owner)
		socket := &Socket{conn: conn, client: client, hub: h, grant: grant}
		done := make(chan struct{})

		defer func() {
			close(done)
			socket.mu.Lock()
			socket.closed = true
			socket.mu.Unlock()
			h.unsubscribe(client)
			_ = conn.Close()
		}()

		go func() {
			for message := range client.inbox {
				if socket.Send(message.Event, message.Data) != nil {
					socket.shut()
					return
				}
			}
		}()

		go h.keepAlive(socket, done)

		// A deadline that cannot be set leaves a dead peer holding the
		// connection forever: close it rather than read without one.
		if err := conn.SetReadDeadline(time.Now().Add(PongWait)); err != nil {
			return
		}
		conn.SetPongHandler(func(string) error {
			return conn.SetReadDeadline(time.Now().Add(PongWait))
		})

		for {
			kind, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if kind != websocket.TextMessage {
				continue
			}

			var message Inbound
			if json.Unmarshal(raw, &message) != nil {
				_ = socket.Send("error", "malformed message")
				continue
			}

			switch message.Action {
			case "subscribe":
				if !socket.Subscribe(message.Channel) {
					_ = socket.Send("error", "this channel is not yours to hear")
					continue
				}
				_ = socket.Send("subscribed", message.Channel)
			case "unsubscribe":
				socket.Unsubscribe(message.Channel)
				_ = socket.Send("unsubscribed", message.Channel)
			default:
				if handle == nil {
					_ = socket.Send("error", "unknown action")
					continue
				}
				if err := handle(socket, message); err != nil {
					_ = socket.Send("error", err.Error())
				}
			}
		}
	})
}

// keepAlive pings the peer every PingPeriod, so its pong moves the read
// deadline forward, and reviews the grant every RecheckEvery: an account that
// no longer stands has its socket closed, a channel no longer heard is
// dropped with a "revoked" frame.
func (h *Hub) keepAlive(socket *Socket, done <-chan struct{}) {
	ping := time.NewTicker(PingPeriod)
	defer ping.Stop()

	var due <-chan time.Time
	if every := h.recheckEvery(); every > 0 && socket.grant.watches() {
		recheck := time.NewTicker(every)
		defer recheck.Stop()
		due = recheck.C
	}

	for {
		select {
		case <-done:
			return
		case <-ping.C:
			if socket.ping() != nil {
				socket.shut()
				return
			}
		case <-due:
			alive, revoked := h.review(socket.grant, socket.client)
			if !alive {
				socket.shut()
				return
			}
			for _, channel := range revoked {
				_ = socket.Send("revoked", channel)
			}
		}
	}
}
