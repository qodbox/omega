package migrations

import (
	"github.com/go-gormigrate/gormigrate/v2"
	"gorm.io/gorm"

	"omega/internal/database"
)

// subscriptionEventAt describes only the column this migration owns, so that
// it keeps meaning the same thing whatever the model becomes later.
type subscriptionEventAt struct {
	StripeEventAt int64 `gorm:"not null;default:0"`
}

func (subscriptionEventAt) TableName() string { return "billing_subscriptions" }

func init() {
	// Stripe delivers webhook events out of order. The row now remembers the
	// created time of the newest event applied, so that an older non-terminal
	// event arriving late no longer overwrites a newer state. Existing rows
	// start at 0: the next event of each subscription sets it.
	database.Register(&gormigrate.Migration{
		ID: "20261216200001_add_stripe_event_at_to_billing_subscriptions",
		Migrate: func(tx *gorm.DB) error {
			return addColumn(tx, &subscriptionEventAt{}, "StripeEventAt")
		},
		Rollback: func(tx *gorm.DB) error {
			return dropColumn(tx, &subscriptionEventAt{}, "StripeEventAt")
		},
	})
}
