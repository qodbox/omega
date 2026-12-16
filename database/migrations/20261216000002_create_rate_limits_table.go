package migrations

import (
	"github.com/go-gormigrate/gormigrate/v2"
	"gorm.io/gorm"

	"omega/internal/database"
)

// rateLimitRow is the rate limiters' shared counter (internal/ratelimit):
// with several API replicas, a limit per address holds across all of them
// instead of being multiplied by their number. Frozen here, like every
// migration: a later change of the framework's row gets its own migration.
// Times are Unix milliseconds, compared the same way on SQLite, PostgreSQL
// and MySQL; 191 characters fit a MySQL utf8mb4 primary key.
type rateLimitRow struct {
	Bucket    string `gorm:"primaryKey;size:191"`
	Hits      int64  `gorm:"not null;default:0"`
	ExpiresAt int64  `gorm:"not null;index"`
}

func (rateLimitRow) TableName() string { return "rate_limits" }

func init() {
	database.Register(&gormigrate.Migration{
		ID: "20261216000002_create_rate_limits_table",
		Migrate: func(tx *gorm.DB) error {
			return tx.Migrator().CreateTable(&rateLimitRow{})
		},
		Rollback: func(tx *gorm.DB) error {
			return tx.Migrator().DropTable("rate_limits")
		},
	})
}
