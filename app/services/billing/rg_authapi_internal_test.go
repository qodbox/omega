package billing

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"omega/app/models"
)

// A late "updated" event that still says active must not revive a
// subscription a "deleted" event already ended: the plan would be handed back
// for free.
func TestALateEventDoesNotReviveACanceledSubscription(t *testing.T) {
	s := service(t)
	ctx := context.Background()
	customerFor(t, s, 1, "cus_1")

	if err := s.Handle(ctx, event("evt_del", "customer.subscription.deleted", "sub_1", "cus_1", "canceled", "")); err != nil {
		t.Fatal(err)
	}
	if err := s.Handle(ctx, event("evt_old", "customer.subscription.updated", "sub_1", "cus_1", "active", "")); err != nil {
		t.Fatal(err)
	}

	subscribed, err := s.Subscribed(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if subscribed {
		t.Fatal("a late event revived a canceled subscription")
	}
	var row models.BillingSubscription
	if err := s.db.Where("stripe_id = ?", "sub_1").Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Status != "canceled" {
		t.Fatalf("status = %q, want canceled", row.Status)
	}
}

// A live subscription still moves between live states in any order Stripe
// sends them.
func TestALiveSubscriptionStillFollowsStripe(t *testing.T) {
	s := service(t)
	ctx := context.Background()
	customerFor(t, s, 1, "cus_1")

	for i, status := range []string{"trialing", "active", "past_due", "canceled"} {
		id := "evt_" + string(rune('a'+i))
		if err := s.Handle(ctx, event(id, "customer.subscription.updated", "sub_1", "cus_1", status, "")); err != nil {
			t.Fatal(err)
		}
		var row models.BillingSubscription
		if err := s.db.Where("stripe_id = ?", "sub_1").Take(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.Status != status {
			t.Fatalf("after %s: status = %q", status, row.Status)
		}
	}
}

// A second checkout for an account already subscribed would bill it twice.
func TestCheckoutIsRefusedToALiveSubscriber(t *testing.T) {
	calls := 0
	s := serviceTalkingTo(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{}`))
	})
	user := &models.User{Name: "Ada", Email: "a@b.c"}
	if err := s.db.Create(user).Error; err != nil {
		t.Fatal(err)
	}
	customerFor(t, s, user.ID, "cus_1")
	if err := s.Handle(context.Background(), event("evt_1", "customer.subscription.created", "sub_1", "cus_1", "active", "")); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Checkout(context.Background(), user, "pro"); !errors.Is(err, ErrAlreadySubscribed) {
		t.Fatalf("err = %v, want ErrAlreadySubscribed", err)
	}
	if calls != 0 {
		t.Fatalf("Stripe was called %d times for a refused checkout", calls)
	}
}

// With no usable rate the price cannot be shown in the currency asked for: it
// is quoted in the currency Stripe charges, never as the unconverted figure
// labelled with another currency.
func TestAPlanWithoutARateIsQuotedInTheChargedCurrency(t *testing.T) {
	s := serviceTalkingTo(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"price_pro","currency":"eur","unit_amount":1900,
			"recurring":{"interval":"month"}}`))
	})
	// The provider answers nothing usable: no rate for USD.
	s.WithCurrency(exchangeQuoting(t, `{"rates":{"GBP":0.8}}`))

	offers, err := s.Plans(context.Background(), "USD")
	if err != nil {
		t.Fatal(err)
	}
	offer := offers[0]
	if offer.Currency == "USD" && offer.Amount == 1900 {
		t.Fatal("1900 euro cents were quoted as 1900 US cents")
	}
	if offer.Currency != "EUR" || offer.Amount != 1900 || !offer.Charged || offer.Settles != "EUR" {
		t.Fatalf("offer = %+v, want 1900 EUR charged", offer)
	}
}
