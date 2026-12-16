package currency

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"omega/app/models"
	"omega/internal/currency"
)

func choices(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("opening the database: %v", err)
	}
	if err := db.AutoMigrate(&models.User{}); err != nil {
		t.Fatalf("migrating: %v", err)
	}

	rates := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"rates":{"USD":1.1}}`))
	}))
	t.Cleanup(rates.Close)

	return NewService(db, currency.New(currency.Config{Base: "EUR", Endpoint: rates.URL})), db
}

func TestChoosingStoresTheNormalisedCode(t *testing.T) {
	s, db := choices(t)
	user := &models.User{Name: "A", Email: "a@test", Password: "x"}
	if err := db.Create(user).Error; err != nil {
		t.Fatal(err)
	}

	choice, err := s.Choose(context.Background(), user, "usd")
	if err != nil {
		t.Fatal(err)
	}
	if choice.Currency != "USD" || choice.Base != "EUR" || user.Currency != "USD" {
		t.Fatalf("choice = %+v, user currency = %q", choice, user.Currency)
	}

	var stored models.User
	if err := db.First(&stored, user.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Currency != "USD" {
		t.Fatalf("stored currency = %q, want USD", stored.Currency)
	}
}

func TestACurrencyNotOnOfferIsRefusedAndNotStored(t *testing.T) {
	s, db := choices(t)
	user := &models.User{Name: "B", Email: "b@test", Password: "x", Currency: "EUR"}
	if err := db.Create(user).Error; err != nil {
		t.Fatal(err)
	}

	if _, err := s.Choose(context.Background(), user, "XXX"); !errors.Is(err, ErrNotOffered) {
		t.Fatalf("err = %v, want ErrNotOffered", err)
	}
	var stored models.User
	if err := db.First(&stored, user.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Currency != "EUR" {
		t.Fatalf("stored currency = %q, want it untouched", stored.Currency)
	}
}
