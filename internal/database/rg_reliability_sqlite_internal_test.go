package database

import (
	"database/sql"
	"io"
	"path/filepath"
	"sync"
	"testing"

	"github.com/rs/zerolog"
	"gorm.io/gorm"
)

type counterRow struct {
	ID    uint
	Name  string `gorm:"uniqueIndex"`
	Total int
}

func openConfigured(t *testing.T, conn Connection) *gorm.DB {
	t.Helper()
	db, err := Open(conn, zerolog.New(io.Discard), "silent", 0)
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

// Two processes on one SQLite file (the API and the worker of a single-node
// install) write at the same time, with read-then-write transactions. Each
// write must wait its turn rather than fail with "database is locked".
func TestConcurrentWritersOnOneSqliteFileWaitInsteadOfFailing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	api := openConfigured(t, Connection{Driver: "sqlite", Database: path})
	worker := openConfigured(t, Connection{Driver: "sqlite", Database: path})
	if err := api.AutoMigrate(&counterRow{}); err != nil {
		t.Fatal(err)
	}
	if err := api.Create(&counterRow{Name: "hits"}).Error; err != nil {
		t.Fatal(err)
	}

	const writers, rounds = 8, 25
	var wait sync.WaitGroup
	errs := make(chan error, 2*writers*rounds)
	for _, db := range []*gorm.DB{api, worker} {
		for range writers {
			wait.Add(1)
			go func() {
				defer wait.Done()
				for range rounds {
					errs <- db.Transaction(func(tx *gorm.DB) error {
						var row counterRow
						if err := tx.Where("name = ?", "hits").Take(&row).Error; err != nil {
							return err
						}
						return tx.Model(&row).Update("total", row.Total+1).Error
					})
				}
			}()
		}
	}
	wait.Wait()
	close(errs)

	failures := 0
	var first error
	for err := range errs {
		if err != nil {
			failures++
			if first == nil {
				first = err
			}
		}
	}
	if failures > 0 {
		t.Fatalf("%d of %d transactions failed, first: %v", failures, 2*writers*rounds, first)
	}

	var row counterRow
	if err := api.Where("name = ?", "hits").Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Total != 2*writers*rounds {
		t.Errorf("total = %d, want %d: a read-then-write lost an update", row.Total, 2*writers*rounds)
	}
}

func TestASqliteFileGetsWALBusyTimeoutAndABoundedPool(t *testing.T) {
	db := openConfigured(t, Connection{Driver: "sqlite", Database: filepath.Join(t.TempDir(), "pool.db")})
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if got := pool.Stats().MaxOpenConnections; got != sqliteMaxOpenConns {
		t.Errorf("max open connections = %d, want %d", got, sqliteMaxOpenConns)
	}
	var mode string
	if err := db.Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
	var timeout int
	if err := db.Raw("PRAGMA busy_timeout").Scan(&timeout).Error; err != nil {
		t.Fatal(err)
	}
	if timeout < 1000 {
		t.Errorf("busy_timeout = %d ms", timeout)
	}
	var fk int
	if err := db.Raw("PRAGMA foreign_keys").Scan(&fk).Error; err != nil {
		t.Fatal(err)
	}
	if fk != 1 {
		t.Error("foreign keys are not enforced")
	}
}

func TestSqliteDSNKeepsAHandWrittenDSNAndAppendsToAQuery(t *testing.T) {
	if got := sqliteDSN(Connection{DSN: TestDSN}); got != TestDSN {
		t.Errorf("a hand-written DSN was changed: %q", got)
	}
	if got := sqliteDSN(Connection{Database: "a.db?mode=rwc"}); got != "a.db?mode=rwc&"+sqlitePragmas {
		t.Errorf("sqliteDSN = %q", got)
	}
	if got := sqliteDSN(Connection{}); got != "omega.db?"+sqlitePragmas {
		t.Errorf("default sqliteDSN = %q", got)
	}
	db := openConfigured(t, Connection{Driver: "sqlite", DSN: TestDSN, MaxOpenConns: 1})
	pool, _ := db.DB()
	if got := pool.Stats().MaxOpenConnections; got != 1 {
		t.Errorf("an explicit pool size was overridden: %d", got)
	}
}

func TestEveryPoolOnOneSqliteFileSharesOneWriteQueue(t *testing.T) {
	dir := t.TempDir()
	first := sqliteGate(Connection{Database: filepath.Join(dir, "app.db")})
	second := sqliteGate(Connection{Database: filepath.Join(dir, ".", "app.db") + "?mode=rwc"})
	if first == nil || first != second {
		t.Error("two pools on one file must share its write queue")
	}
	if other := sqliteGate(Connection{Database: filepath.Join(dir, "other.db")}); other == first {
		t.Error("another file must have its own queue")
	}
	for name, conn := range map[string]Connection{
		"hand-written DSN": {DSN: TestDSN},
		"in memory":        {Database: ":memory:"},
		"memory mode":      {Database: "file:app?mode=memory"},
	} {
		if sqliteGate(conn) != nil {
			t.Errorf("%s: no queue expected", name)
		}
	}
}

func TestAReadOnlyTransactionDoesNotTakeTheWriteQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ro.db")
	db := openConfigured(t, Connection{Driver: "sqlite", Database: path})
	gate := sqliteGate(Connection{Database: path})
	writer := db.Begin()
	if writer.Error != nil {
		t.Fatal(writer.Error)
	}
	if len(gate) != 1 {
		t.Fatalf("a write transaction must hold the queue, len = %d", len(gate))
	}
	reader := db.Begin(&sql.TxOptions{ReadOnly: true})
	if reader.Error != nil {
		t.Fatal(reader.Error)
	}
	if err := reader.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if err := writer.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if len(gate) != 0 {
		t.Errorf("the queue must be free after the transaction, len = %d", len(gate))
	}
}
