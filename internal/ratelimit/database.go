package ratelimit

import (
	"context"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Table is where the shared counters live.
const Table = "rate_limits"

// row is one key's window. Times are Unix milliseconds so that the
// comparison is the same on PostgreSQL, MySQL and SQLite.
type row struct {
	Bucket    string `gorm:"primaryKey;size:191"`
	Hits      int64  `gorm:"not null;default:0"`
	ExpiresAt int64  `gorm:"not null;index"`
}

func (row) TableName() string { return Table }

// Database counts in a table every replica shares. Each hit is a conditional
// UPDATE (or the first INSERT of the key), atomic in the database: two
// replicas counting the same key at once both count.
type Database struct {
	db *gorm.DB
	// lastPurge is the Unix second of the last purge of expired windows.
	lastPurge atomic.Int64
}

func NewDatabase(db *gorm.DB) *Database { return &Database{db: db} }

func (d *Database) Hit(ctx context.Context, key string, window time.Duration, now time.Time) (int, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	db := d.db.WithContext(ctx)
	at := now.UnixMilli()
	ends := now.Add(window).UnixMilli()

	d.purge(db, now)

	// Two rounds at most: the first insert of a key can lose to another
	// replica's, which the second round then counts on.
	for range 2 {
		// The window is open: one more hit.
		counted := db.Model(&row{}).Where("bucket = ? AND expires_at > ?", key, at).
			UpdateColumn("hits", gorm.Expr("hits + 1"))
		if counted.Error != nil {
			return 0, time.Time{}, counted.Error
		}
		if counted.RowsAffected > 0 {
			var current row
			if err := db.Where("bucket = ?", key).Take(&current).Error; err != nil {
				return 0, time.Time{}, err
			}
			return int(current.Hits), time.UnixMilli(current.ExpiresAt), nil
		}
		// The window is over: a new one starts with this hit. The condition
		// keeps two replicas from both restarting it.
		restarted := db.Model(&row{}).Where("bucket = ? AND expires_at <= ?", key, at).
			UpdateColumns(map[string]any{"hits": 1, "expires_at": ends})
		if restarted.Error != nil {
			return 0, time.Time{}, restarted.Error
		}
		if restarted.RowsAffected > 0 {
			return 1, time.UnixMilli(ends), nil
		}
		// No window yet for this key.
		created := db.Clauses(clause.OnConflict{DoNothing: true}).
			Create(&row{Bucket: key, Hits: 1, ExpiresAt: ends})
		if created.Error != nil {
			return 0, time.Time{}, created.Error
		}
		if created.RowsAffected > 0 {
			return 1, time.UnixMilli(ends), nil
		}
	}
	// Still contended: count this hit as the window's first rather than fail.
	return 1, time.UnixMilli(ends), nil
}

// purge drops the windows that are over, at most once a minute per process.
func (d *Database) purge(db *gorm.DB, now time.Time) {
	second := now.Unix()
	last := d.lastPurge.Load()
	if second-last < 60 || !d.lastPurge.CompareAndSwap(last, second) {
		return
	}
	db.Where("expires_at < ?", now.Add(-time.Minute).UnixMilli()).Delete(&row{})
}
