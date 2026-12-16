package kernel

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/rs/zerolog"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"omega/internal/broadcast"
	"omega/internal/database"
)

// busApp is an App with a broadcast config, a log buffer and db.
func busApp(t *testing.T, yaml string, db *gorm.DB) (*App, *bytes.Buffer) {
	t.Helper()
	t.Setenv("BROADCAST_BUS", "")
	t.Setenv("BROADCAST_CHANNEL", "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broadcast.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	conf, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	app := &App{Cfg: conf, Log: zerolog.New(&out), DB: db, Broadcast: broadcast.New()}
	t.Cleanup(app.Broadcast.StopBus)
	return app, &out
}

func sqliteDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "bus.db")), &gorm.Config{Logger: logger.Discard})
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

func TestRgRealtimeAutoOnSQLiteStaysInProcessAndSaysSoOnce(t *testing.T) {
	app, out := busApp(t, "bus: auto\n", sqliteDB(t))
	if err := app.bootBroadcastBus(app.Cfg, true); err != nil {
		t.Fatal(err)
	}
	if app.Broadcast.BusNode() != "" {
		t.Fatal("a bus was installed on SQLite")
	}
	if got := strings.Count(out.String(), "single replica"); got != 1 {
		t.Fatalf("logged the single-replica notice %d times: %s", got, out.String())
	}

	// A process that only sends (worker, CLI) stays quiet.
	worker, quiet := busApp(t, "bus: auto\n", sqliteDB(t))
	if err := worker.bootBroadcastBus(worker.Cfg, false); err != nil {
		t.Fatal(err)
	}
	if quiet.Len() != 0 {
		t.Fatalf("a worker logged: %s", quiet.String())
	}
}

func TestRgRealtimeMemoryBusAndNoDatabaseStayInProcess(t *testing.T) {
	app, out := busApp(t, "bus: memory\n", nil)
	if err := app.bootBroadcastBus(app.Cfg, true); err != nil {
		t.Fatal(err)
	}
	if app.Broadcast.BusNode() != "" || !strings.Contains(out.String(), "broadcast.bus is memory") {
		t.Fatalf("memory: node %q, log %s", app.Broadcast.BusNode(), out.String())
	}

	bare, _ := busApp(t, "", nil)
	if err := bare.bootBroadcastBus(bare.Cfg, true); err != nil {
		t.Fatalf("no config and no database: %v", err)
	}
}

func TestRgRealtimeBusConfigMistakesFailTheBoot(t *testing.T) {
	app, _ := busApp(t, "bus: postgres\n", sqliteDB(t))
	if err := app.bootBroadcastBus(app.Cfg, true); err == nil || !strings.Contains(err.Error(), "not PostgreSQL") {
		t.Fatalf("postgres on SQLite: %v", err)
	}

	typo, _ := busApp(t, "bus: redis\n", sqliteDB(t))
	if err := typo.bootBroadcastBus(typo.Cfg, true); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("an unknown bus: %v", err)
	}
}

func TestRgRealtimeShippedConfigDefaultsToAuto(t *testing.T) {
	t.Setenv("BROADCAST_BUS", "")
	t.Setenv("BROADCAST_CHANNEL", "")
	_, here, _, _ := runtime.Caller(0)
	conf, err := LoadConfig(filepath.Join(filepath.Dir(here), "..", "..", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if conf.String("broadcast.bus") != busAuto || conf.String("broadcast.channel") != broadcast.DefaultPostgresChannel {
		t.Fatalf("broadcast.bus = %q, broadcast.channel = %q", conf.String("broadcast.bus"), conf.String("broadcast.channel"))
	}
}

func TestRgRealtimeAutoOnPostgresInstallsTheBus(t *testing.T) {
	dsn := os.Getenv(database.PostgresTestEnv)
	if dsn == "" {
		t.Skipf("%s is not set", database.PostgresTestEnv)
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pool, err := db.DB(); err == nil {
			_ = pool.Close()
		}
	})

	app, out := busApp(t, "bus: auto\nchannel: omega_rg_kernel\n", db)
	if err := app.bootBroadcastBus(app.Cfg, true); err != nil {
		t.Fatal(err)
	}
	if app.Broadcast.BusNode() == "" || !strings.Contains(out.String(), "omega_rg_kernel") {
		t.Fatalf("no bus on PostgreSQL: %s", out.String())
	}

	bad, _ := busApp(t, "bus: postgres\nchannel: Not-An-Identifier\n", db)
	if err := bad.bootBroadcastBus(bad.Cfg, true); err == nil {
		t.Fatal("an invalid channel name was accepted")
	}
}

func TestRgRealtimeShutdownStopsTheBusBeforeTheDatabase(t *testing.T) {
	app, _ := busApp(t, "", nil)
	bus := broadcast.NewMemoryBus()
	app.Broadcast.UseBus(bus, true, nil)
	for app.Broadcast.BusNode() == "" || bus.Listening() != 1 {
		runtime.Gosched()
	}
	app.Broadcast.Publish("c", "e", 1)
	if err := app.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if app.Broadcast.BusNode() != "" || bus.Listening() != 0 {
		t.Fatal("Shutdown left the bus running")
	}
	if bus.Sent() != 1 {
		t.Fatalf("Shutdown dropped the queued message (sent %d)", bus.Sent())
	}
}
