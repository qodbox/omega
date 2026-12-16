package integration

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"omega/app/models"
)

// The unique index on users.email covered soft-deleted rows: once an account
// was deleted its address could never register again. Two live accounts still
// cannot share one. The users resource also ignored its DeletedAt field
// (json:"-"), so a delete removed the row for good and lists served rows the
// application had soft-deleted.
func TestRGADeletedAccountsAddressCanRegisterAgain(t *testing.T) {
	s := boot(t)
	first := s.signUp("again@rg.test")
	if first.status != http.StatusOK {
		t.Fatalf("register: %d %s", first.status, flat(first.raw))
	}
	id := rgUserID(t, first)
	path := "/api/users/" + strconv.FormatUint(uint64(id), 10)

	// A second registration is answered 202 like any other (RG-06.C3) and
	// creates nothing: the address still has one live account.
	s.signUp("again@rg.test")
	var live int64
	s.app.DB.Table("users").Where("email = ? AND deleted_at IS NULL", "again@rg.test").Count(&live)
	if live != 1 {
		t.Fatalf("live accounts for the address = %d, want 1", live)
	}

	s.signUpAdmin("again-admin@rg.test")
	if answer := s.delete(path); answer.status != http.StatusNoContent {
		t.Fatalf("delete: %d %s", answer.status, flat(answer.raw))
	}
	var deleted int64
	s.app.DB.Table("users").Where("email = ? AND deleted_at IS NOT NULL", "again@rg.test").Count(&deleted)
	if deleted != 1 {
		t.Fatalf("the account was not soft-deleted (%d rows)", deleted)
	}
	if answer := s.get(path); answer.status != http.StatusNotFound {
		t.Fatalf("a deleted account is still served: %d", answer.status)
	}
	if answer := s.get("/api/users?per_page=200"); strings.Contains(answer.raw, "again@rg.test") {
		t.Fatalf("a deleted account is still listed: %s", flat(answer.raw))
	}

	if answer := s.signUp("again@rg.test"); answer.status != http.StatusOK || rgUserID(t, answer) == id {
		t.Fatalf("the address of a deleted account cannot register again: %d %s", answer.status, flat(answer.raw))
	}

	// The database itself holds the rule, not only the service's lookup: a
	// second live row is refused, a row beside a deleted one is not.
	now := time.Now()
	insert := "INSERT INTO users (name, email, password, role, currency, token_version, created_at, updated_at, deleted_at)" +
		" VALUES ('Raw', ?, 'x', 'user', 'EUR', 0, ?, ?, ?)"
	if err := s.app.DB.Exec(insert, "again@rg.test", now, now, nil).Error; err == nil {
		t.Fatal("the database accepted a second live account with the same address")
	}
	if err := s.app.DB.Exec(insert, "again@rg.test", now, now, now).Error; err != nil {
		t.Fatalf("a deleted row beside the live one was refused: %v", err)
	}
}

// billing_*.user_id named a user nothing enforced. The application's SQLite
// connections do not turn foreign keys on, so each statement here runs on a
// connection that does.
func TestRGBillingRowsMustReferenceAUser(t *testing.T) {
	s := boot(t)
	now := time.Now()
	owner := rgUserID(t, s.signUp("billed@rg.test"))
	customer := "INSERT INTO billing_customers (user_id, stripe_id, created_at, updated_at) VALUES (?, ?, ?, ?)"
	subscription := "INSERT INTO billing_subscriptions" +
		" (user_id, stripe_id, customer_id, status, price_id, plan, created_at, updated_at)" +
		" VALUES (?, ?, ?, ?, ?, ?, ?, ?)"

	if err := rgEnforced(t, s, customer, 987654, "cus_orphan", now, now); err == nil {
		t.Fatal("a billing customer was stored for a user that does not exist")
	}
	if err := rgEnforced(t, s, subscription, 987654, "sub_orphan", "cus_orphan", "active", "price_x", "pro", now, now); err == nil {
		t.Fatal("a subscription was stored for a user that does not exist")
	}
	if err := rgEnforced(t, s, customer, owner, "cus_real", now, now); err != nil {
		t.Fatalf("a customer of a real user was refused: %v", err)
	}
	if err := rgEnforced(t, s, "DELETE FROM users WHERE id = ?", owner); err == nil {
		t.Fatal("a user with billing history was removed for good, leaving orphans")
	}

	// Adding the keys must not cost the billing tables their unique indexes
	// (SQLite rebuilds a table to add a constraint).
	if err := rgEnforced(t, s, customer, owner, "cus_second", now, now); err == nil {
		t.Fatal("a user got a second Stripe customer: the unique index on user_id is gone")
	}
	migrator := s.app.DB.Migrator()
	for _, index := range []struct {
		model any
		field string
	}{
		{&models.BillingCustomer{}, "UserID"}, {&models.BillingCustomer{}, "StripeID"},
		{&models.BillingSubscription{}, "StripeID"}, {&models.BillingSubscription{}, "UserID"},
	} {
		if !migrator.HasIndex(index.model, index.field) {
			t.Errorf("index on %T.%s is missing", index.model, index.field)
		}
	}
}

// The same two rules on PostgreSQL and MySQL (skipped when the engines of
// audit_engines_test.go are not reachable): MySQL has no partial index and
// holds the address rule through a functional key part.
func TestRGEveryEngineHoldsTheLiveEmailAndBillingKeys(t *testing.T) {
	for _, e := range engines {
		t.Run(e.name, func(t *testing.T) {
			s := bootOn(t, e)
			now := time.Now()
			insert := "INSERT INTO users (name, email, password, role, currency, token_version, created_at, updated_at, deleted_at)" +
				" VALUES ('Raw', ?, 'x', 'user', 'EUR', 0, ?, ?, ?)"

			if err := s.app.DB.Exec(insert, "engine@rg.test", now, now, now).Error; err != nil {
				t.Fatalf("a deleted row: %v", err)
			}
			if err := s.app.DB.Exec(insert, "engine@rg.test", now, now, nil).Error; err != nil {
				t.Fatalf("a live row beside a deleted one was refused: %v", err)
			}
			if err := s.app.DB.Exec(insert, "engine@rg.test", now, now, nil).Error; err == nil {
				t.Fatal("a second live row with the same address was accepted")
			}

			if err := s.app.DB.Exec(
				"INSERT INTO billing_customers (user_id, stripe_id, created_at, updated_at) VALUES (?, ?, ?, ?)",
				987654, "cus_orphan", now, now).Error; err == nil {
				t.Fatal("a billing customer was stored for a user that does not exist")
			}
		})
	}
}

// rgEnforced runs one statement with foreign keys on, on a single pooled
// connection, then turns them off again. Each statement gets a fresh session:
// the one Connection hands over keeps its first error for every later call.
func rgEnforced(t *testing.T, s *server, statement string, args ...any) error {
	t.Helper()
	var outcome error
	err := s.app.DB.Connection(func(db *gorm.DB) error {
		fresh := func() *gorm.DB { return db.Session(&gorm.Session{NewDB: true}) }
		if err := fresh().Exec("PRAGMA foreign_keys = ON").Error; err != nil {
			return err
		}
		outcome = fresh().Exec(statement, args...).Error
		return fresh().Exec("PRAGMA foreign_keys = OFF").Error
	})
	if err != nil {
		t.Fatal(err)
	}
	return outcome
}
