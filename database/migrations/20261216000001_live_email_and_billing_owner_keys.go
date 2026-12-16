package migrations

import (
	"strings"

	"github.com/go-gormigrate/gormigrate/v2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"omega/app/models"
	"omega/internal/database"
)

// The unique index GORM drew from the old `uniqueIndex` tag on users.email,
// and the one that replaces it.
const (
	wholeEmailIndex = "idx_users_email"
	liveEmailIndex  = "idx_users_email_live"
)

// fkUser, fkBillingCustomer and fkBillingSubscription exist only to describe
// the foreign keys to GORM's migrator; the application models stay free of
// a relation field nobody loads.
type fkUser struct{ ID uint }

func (fkUser) TableName() string { return "users" }

type fkBillingCustomer struct {
	ID     uint
	UserID uint
	User   fkUser `gorm:"foreignKey:UserID;constraint:OnUpdate:CASCADE,OnDelete:RESTRICT"`
}

func (fkBillingCustomer) TableName() string { return "billing_customers" }

type fkBillingSubscription struct {
	ID     uint
	UserID uint
	User   fkUser `gorm:"foreignKey:UserID;constraint:OnUpdate:CASCADE,OnDelete:RESTRICT"`
}

func (fkBillingSubscription) TableName() string { return "billing_subscriptions" }

func init() {
	// A soft-deleted account kept its address forever: the unique index
	// covered deleted rows too, so the same person could never register again.
	// Uniqueness now holds among live rows only.
	database.Register(&gormigrate.Migration{
		ID: "20261216000001_unique_email_among_live_users",
		Migrate: func(tx *gorm.DB) error {
			if err := dropIndexIfAny(tx, wholeEmailIndex); err != nil {
				return err
			}
			return tx.Exec(liveEmailIndexSQL(tx)).Error
		},
		Rollback: func(tx *gorm.DB) error {
			if err := dropIndexIfAny(tx, liveEmailIndex); err != nil {
				return err
			}
			return tx.Exec("CREATE UNIQUE INDEX ? ON ? (?)",
				clause.Table{Name: wholeEmailIndex}, clause.Table{Name: "users"}, clause.Column{Name: "email"}).Error
		},
	})

	// Billing rows named a user id nothing enforced: a user removed for good
	// left subscriptions pointing at no one, or at whoever reused the id.
	// RESTRICT: billing history is never dropped as a side effect.
	database.Register(&gormigrate.Migration{
		ID: "20261216000002_billing_rows_reference_their_user",
		Migrate: func(tx *gorm.DB) error {
			for _, model := range []any{&fkBillingCustomer{}, &fkBillingSubscription{}} {
				if tx.Migrator().HasConstraint(model, "User") {
					continue
				}
				if err := tx.Migrator().CreateConstraint(model, "User"); err != nil {
					return err
				}
			}
			// SQLite adds a constraint by rebuilding the table, which drops its
			// indexes: one customer per user and the unique Stripe ids with
			// them. AutoMigrate puts back whatever is missing.
			return tx.AutoMigrate(&models.BillingCustomer{}, &models.BillingSubscription{})
		},
		Rollback: func(tx *gorm.DB) error {
			for _, model := range []any{&fkBillingSubscription{}, &fkBillingCustomer{}} {
				if !tx.Migrator().HasConstraint(model, "User") {
					continue
				}
				if err := tx.Migrator().DropConstraint(model, "User"); err != nil {
					return err
				}
			}
			return nil
		},
	})
}

// liveEmailIndexSQL is a partial index where the engine has them. MySQL has
// none: a functional key part does the same, since a unique index ignores
// NULLs and a deleted row's key is NULL (MySQL 8.0.13 and later).
func liveEmailIndexSQL(tx *gorm.DB) string {
	if strings.EqualFold(tx.Name(), "mysql") {
		return "CREATE UNIQUE INDEX " + liveEmailIndex +
			" ON users ((IF(deleted_at IS NULL, email, NULL)))"
	}
	return "CREATE UNIQUE INDEX " + liveEmailIndex + " ON users (email) WHERE deleted_at IS NULL"
}

func dropIndexIfAny(tx *gorm.DB, name string) error {
	if !tx.Migrator().HasIndex("users", name) {
		return nil
	}
	return tx.Migrator().DropIndex("users", name)
}
