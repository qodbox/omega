package migrations

import (
	"time"

	"github.com/go-gormigrate/gormigrate/v2"
	"gorm.io/gorm"

	"omega/internal/database"
)

// auditLogRow is the audit trail (internal/audit): who changed which watched
// row, who signed in and who failed to. Frozen here, like every migration: a
// later change of the framework's row gets its own migration. user_id is the
// actor, subject_type and subject_id what the action was done to.
type auditLogRow struct {
	ID          uint64    `gorm:"primaryKey"`
	UserID      *string   `gorm:"size:64;index"`
	Action      string    `gorm:"size:64;not null;index"`
	SubjectType string    `gorm:"size:64;index:idx_audit_logs_subject"`
	SubjectID   string    `gorm:"size:64;index:idx_audit_logs_subject"`
	Changes     *string   `gorm:"type:text"`
	IP          string    `gorm:"size:45"`
	CreatedAt   time.Time `gorm:"not null;index"`
}

func (auditLogRow) TableName() string { return "audit_logs" }

func init() {
	database.Register(&gormigrate.Migration{
		ID: "20261216300001_create_audit_logs_table",
		Migrate: func(tx *gorm.DB) error {
			return tx.Migrator().CreateTable(&auditLogRow{})
		},
		Rollback: func(tx *gorm.DB) error {
			return tx.Migrator().DropTable("audit_logs")
		},
	})
}
