package kernel

import (
	"fmt"
	"strings"

	"omega/internal/broadcast"
)

// The values of broadcast.bus.
const (
	busAuto     = "auto"
	busPostgres = "postgres"
	busMemory   = "memory"
)

// bootBroadcastBus connects the broadcast hub to the other processes when
// the database can carry it (PostgreSQL LISTEN/NOTIFY), so that a message
// published on one API replica, a worker or the scheduler reaches the streams
// and sockets held by every replica. listen is true for a process that serves
// HTTP: a worker or a CLI command only sends.
//
// Authorisation is untouched: every replica checks the broadcast.listen
// policy when a stream or socket joins a channel and while it stays open; the
// bus only carries messages to the subscribers already admitted.
func (a *App) bootBroadcastBus(conf *Config, listen bool) error {
	mode := strings.ToLower(strings.TrimSpace(conf.StringOr("broadcast.bus", busAuto)))
	switch mode {
	case "", busAuto:
		if !broadcast.Supported(a.DB) {
			a.singleReplica(listen, "the default connection is not PostgreSQL")
			return nil
		}
	case busPostgres:
		if !broadcast.Supported(a.DB) {
			return fmt.Errorf("kernel: broadcast.bus is %q but the default connection (%s) is not PostgreSQL",
				busPostgres, a.driverName())
		}
	case busMemory, "local":
		a.singleReplica(listen, "broadcast.bus is memory")
		return nil
	default:
		return fmt.Errorf("kernel: broadcast.bus %q is unknown (want auto, postgres or memory)", mode)
	}

	bus, err := broadcast.NewPostgresBus(a.DB, conf.StringOr("broadcast.channel", broadcast.DefaultPostgresChannel))
	if err != nil {
		return fmt.Errorf("kernel: %w", err)
	}
	bus.OnRetry(func(err error) { a.Log.Warn().Err(err).Msg("broadcast: bus") })
	a.Broadcast.UseBus(bus, listen, func(err error) {
		a.Log.Warn().Err(err).Msg("broadcast: bus")
	})
	if listen {
		a.Log.Info().Str("channel", bus.Channel()).Str("node", a.Broadcast.BusNode()).
			Msg("broadcast: cross-replica bus on PostgreSQL LISTEN/NOTIFY")
	}
	return nil
}

// singleReplica says once, at boot of a process that serves streams, that a
// message stays on the process that published it.
func (a *App) singleReplica(listen bool, why string) {
	if !listen {
		return
	}
	a.Log.Info().Str("reason", why).
		Msg("broadcast: in-process bus, messages reach only the clients of this process (single replica)")
}
