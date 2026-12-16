package broadcast

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/gorm"
)

// DefaultPostgresChannel is the NOTIFY channel the processes share unless
// broadcast.channel names another (two applications on one database).
const DefaultPostgresChannel = "omega_broadcast"

// The PostgresBus timings: each NOTIFY is bounded, and a lost LISTEN
// connection is opened again after a delay that doubles up to maxRetry.
const (
	sendTimeout   = 5 * time.Second
	firstRetry    = 500 * time.Millisecond
	maxRetry      = 30 * time.Second
	stableListen  = time.Minute
	channelMaxLen = 63
)

var channelName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// ErrChannelName reports a NOTIFY channel that is not a plain identifier: it
// is interpolated into LISTEN, which takes no bind parameter.
var ErrChannelName = errors.New("broadcast: the channel must be a lower-case identifier (letters, digits, underscores, at most 63)")

// errNotPgx is returned when the pooled connection is not a pgx one.
var errNotPgx = errors.New("broadcast: the database connection is not a pgx connection")

// PostgresBus relays the hubs' messages through PostgreSQL's LISTEN/NOTIFY on
// the application's own database: no other service to run. A listening
// process holds one pooled connection on LISTEN (it counts against
// max_open_conns); NOTIFY goes through the pool like any query.
type PostgresBus struct {
	db      *gorm.DB
	channel string
	// retry is the first reconnection delay, doubled up to maxRetry.
	retry, maxRetry time.Duration
	// onRetry hears each failed LISTEN attempt; it may be nil.
	onRetry func(error)
}

// NewPostgresBus returns a bus on db, which must be a PostgreSQL connection
// opened through pgx (gorm.io/driver/postgres), on channel (empty means
// DefaultPostgresChannel).
func NewPostgresBus(db *gorm.DB, channel string) (*PostgresBus, error) {
	if channel == "" {
		channel = DefaultPostgresChannel
	}
	if len(channel) > channelMaxLen || !channelName.MatchString(channel) {
		return nil, fmt.Errorf("%w: %q", ErrChannelName, channel)
	}
	if !Supported(db) {
		return nil, errors.New("broadcast: the postgres bus needs a PostgreSQL connection")
	}
	return &PostgresBus{db: db, channel: channel, retry: firstRetry, maxRetry: maxRetry}, nil
}

// OnRetry sets the hook that hears each failed LISTEN attempt before the bus
// waits and tries again (the kernel logs them).
func (b *PostgresBus) OnRetry(hook func(error)) *PostgresBus {
	b.onRetry = hook
	return b
}

// Channel is the NOTIFY channel of the bus.
func (b *PostgresBus) Channel() string { return b.channel }

// Supported says whether db can carry a PostgresBus.
func Supported(db *gorm.DB) bool {
	return db != nil && db.Dialector != nil && strings.EqualFold(db.Name(), "postgres")
}

// Send publishes one envelope with pg_notify. The hub already refused an
// envelope over MaxBusPayload; the check here keeps a direct caller from
// having PostgreSQL cut the message off or fail it.
func (b *PostgresBus) Send(ctx context.Context, envelope Envelope) error {
	payload, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	if len(payload) > MaxBusPayload {
		return fmt.Errorf("%w: %d bytes, at most %d", ErrPayloadTooLarge, len(payload), MaxBusPayload)
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := b.db.WithContext(ctx).Exec("SELECT pg_notify(?, ?)", b.channel, string(payload)).Error; err != nil {
		return fmt.Errorf("broadcast: notify: %w", err)
	}
	return nil
}

// Listen holds one connection on LISTEN and delivers each notification. A
// lost connection is opened again after a growing delay, reset once a
// connection has held for a minute; what was published in between is lost
// (see Bus). It returns when ctx ends.
func (b *PostgresBus) Listen(ctx context.Context, deliver func(Envelope)) error {
	wait := b.retry
	for {
		started := time.Now()
		err := b.listenOnce(ctx, deliver)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errNotPgx) {
			return err
		}
		if b.onRetry != nil {
			b.onRetry(fmt.Errorf("broadcast: listen lost, retrying in %s: %w", wait, err))
		}
		if time.Since(started) > stableListen {
			wait = b.retry
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		wait = min(wait*2, b.maxRetry)
	}
}

func (b *PostgresBus) listenOnce(ctx context.Context, deliver func(Envelope)) error {
	pool, err := b.db.DB()
	if err != nil {
		return err
	}
	conn, err := pool.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	var cause error
	rawErr := conn.Raw(func(raw any) error {
		holder, ok := raw.(*stdlib.Conn)
		if !ok {
			cause = errNotPgx
			return errNotPgx
		}
		pg := holder.Conn()
		// The channel was checked to be a plain identifier (NewPostgresBus).
		if _, err := pg.Exec(ctx, "LISTEN "+b.channel); err != nil {
			cause = err
			return driver.ErrBadConn
		}
		for {
			notification, err := pg.WaitForNotification(ctx)
			if err != nil {
				// The connection still listens, or is broken: either way it
				// must not go back to the pool.
				cause = err
				return driver.ErrBadConn
			}
			var envelope Envelope
			if json.Unmarshal([]byte(notification.Payload), &envelope) != nil || envelope.Channel == "" {
				continue
			}
			deliver(envelope)
		}
	})
	if cause != nil {
		return cause
	}
	return rawErr
}
