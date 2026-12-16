package billing

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"omega/app/models"
	_ "omega/database/migrations"
	"omega/internal/billing"
	"omega/internal/database"
	"omega/internal/database/dbtest"
)

const eventAtMigration = "20261216200001_add_stripe_event_at_to_billing_subscriptions"

// migratedEngines yields a database migrated with the real migrations for
// SQLite always, PostgreSQL when OMEGA_TEST_POSTGRES_DSN is set and MySQL
// when OMEGA_TEST_MYSQL_DSN is.
func migratedEngines(t *testing.T) map[string]*gorm.DB {
	t.Helper()
	engines := map[string]*gorm.DB{}

	path := t.TempDir() + "/billing.db"
	lite, err := gorm.Open(sqlite.Open(path+"?_pragma=foreign_keys(1)"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	engines["sqlite"] = lite

	suffix := time.Now().UnixNano()
	if dsn := os.Getenv(database.PostgresTestEnv); dsn != "" {
		db, drop, err := dbtest.OpenPostgresSchema(dsn, fmt.Sprintf("billingrt_%d", suffix))
		if err != nil {
			t.Fatalf("postgres: %v", err)
		}
		t.Cleanup(drop)
		engines["postgres"] = db
	}
	if dsn := os.Getenv(database.MySQLTestEnv); dsn != "" {
		db, drop, err := dbtest.OpenMySQLDatabase(dsn, fmt.Sprintf("billingrt_%d", suffix))
		if err != nil {
			t.Fatalf("mysql: %v", err)
		}
		t.Cleanup(drop)
		engines["mysql"] = db
	}

	for name, db := range engines {
		if err := database.Up(db); err != nil {
			t.Fatalf("%s: migrating: %v", name, err)
		}
	}
	return engines
}

func TestRgBillingrtStripeEventAtMigrationOnEveryEngine(t *testing.T) {
	var migration func(*gorm.DB) error
	var rollback func(*gorm.DB) error
	for _, m := range database.Migrations() {
		if m.ID == eventAtMigration {
			migration, rollback = m.Migrate, m.Rollback
		}
	}
	if migration == nil {
		t.Fatalf("migration %s is not registered", eventAtMigration)
	}

	for name, db := range migratedEngines(t) {
		t.Run(name, func(t *testing.T) {
			subscriptions := &models.BillingSubscription{}
			if !db.Migrator().HasColumn(subscriptions, "StripeEventAt") {
				t.Fatal("stripe_event_at is missing after the migrations")
			}
			if err := rollback(db); err != nil {
				t.Fatalf("rollback: %v", err)
			}
			if db.Migrator().HasColumn(subscriptions, "StripeEventAt") {
				t.Fatal("stripe_event_at survived its rollback")
			}
			if err := migration(db); err != nil {
				t.Fatalf("migrate again: %v", err)
			}
			if err := migration(db); err != nil {
				t.Fatalf("migrating twice must be a no-op: %v", err)
			}
			if !db.Migrator().HasColumn(subscriptions, "StripeEventAt") {
				t.Fatal("stripe_event_at is missing after migrating again")
			}

			// Newest first on the real engine and schema.
			user := models.User{Name: "Ada", Email: fmt.Sprintf("ada-%s@example.test", name), Password: "x"}
			if err := db.Create(&user).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&models.BillingCustomer{UserID: user.ID, StripeID: "cus_" + name}).Error; err != nil {
				t.Fatal(err)
			}
			s := NewService(db, billing.New(billing.Config{}), Settings{
				SecretKey: "sk_test_x",
				Plans:     []Plan{{Name: "pro", Price: "price_pro"}},
			})
			ctx := context.Background()
			sub := "sub_" + name
			if err := s.Handle(ctx, at(event("evt_new_"+name, "customer.subscription.updated", sub, "cus_"+name, "active", ""), 2000)); err != nil {
				t.Fatal(err)
			}
			if err := s.Handle(ctx, at(event("evt_old_"+name, "customer.subscription.updated", sub, "cus_"+name, "past_due", ""), 1000)); err != nil {
				t.Fatal(err)
			}
			var row models.BillingSubscription
			if err := db.Where("stripe_id = ?", sub).Take(&row).Error; err != nil {
				t.Fatal(err)
			}
			if row.Status != "active" || row.StripeEventAt != 2000 {
				t.Fatalf("row = %s at %d, want active at 2000", row.Status, row.StripeEventAt)
			}
		})
	}
}
