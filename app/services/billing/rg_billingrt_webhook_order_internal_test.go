package billing

import (
	"context"
	"testing"

	"omega/app/models"
	"omega/internal/billing"
)

// at stamps an event with Stripe's created time.
func at(e billing.Event, created int64) billing.Event {
	e.Created = created
	return e
}

func subscriptionRow(t *testing.T, s *Service, stripeID string) models.BillingSubscription {
	t.Helper()
	var row models.BillingSubscription
	if err := s.db.Where("stripe_id = ?", stripeID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

// Two non-terminal events delivered newest first: the older one, arriving
// last, must not overwrite the newer state.
func TestRgBillingrtAnOlderEventDeliveredLateIsIgnored(t *testing.T) {
	s := service(t)
	ctx := context.Background()
	customerFor(t, s, 7, "cus_1")

	newer := at(event("evt_new", "customer.subscription.updated", "sub_1", "cus_1", "active", ""), 2000)
	older := at(event("evt_old", "customer.subscription.updated", "sub_1", "cus_1", "past_due", `,"cancel_at_period_end":true`), 1000)

	if err := s.Handle(ctx, newer); err != nil {
		t.Fatal(err)
	}
	if err := s.Handle(ctx, older); err != nil {
		t.Fatalf("a stale event is acknowledged, not failed: %v", err)
	}

	row := subscriptionRow(t, s, "sub_1")
	if row.Status != "active" || row.CancelAtPeriodEnd {
		t.Fatalf("row = %s cancel=%v, want the newer active state", row.Status, row.CancelAtPeriodEnd)
	}
	if row.StripeEventAt != 2000 {
		t.Fatalf("stripe_event_at = %d, want 2000", row.StripeEventAt)
	}

	// The stale event is still in the ledger: Stripe's retry is a no-op.
	if err := s.Handle(ctx, older); err == nil {
		t.Fatal("a stale event delivered twice must be reported as already handled")
	}
}

// The same pair in order: both apply, the stored time follows.
func TestRgBillingrtEventsInOrderBothApply(t *testing.T) {
	s := service(t)
	ctx := context.Background()
	customerFor(t, s, 7, "cus_1")

	if err := s.Handle(ctx, at(event("evt_1", "customer.subscription.created", "sub_1", "cus_1", "past_due", ""), 1000)); err != nil {
		t.Fatal(err)
	}
	if row := subscriptionRow(t, s, "sub_1"); row.StripeEventAt != 1000 || row.Status != "past_due" {
		t.Fatalf("after the first event: %+v", row)
	}
	if err := s.Handle(ctx, at(event("evt_2", "customer.subscription.updated", "sub_1", "cus_1", "active", ""), 2000)); err != nil {
		t.Fatal(err)
	}
	if row := subscriptionRow(t, s, "sub_1"); row.StripeEventAt != 2000 || row.Status != "active" {
		t.Fatalf("after the second event: %+v", row)
	}
}

// A terminal event is final whatever its age, and the stored time never
// moves backwards.
func TestRgBillingrtAnOlderTerminalEventStillEnds(t *testing.T) {
	s := service(t)
	ctx := context.Background()
	customerFor(t, s, 7, "cus_1")

	if err := s.Handle(ctx, at(event("evt_2", "customer.subscription.updated", "sub_1", "cus_1", "active", ""), 2000)); err != nil {
		t.Fatal(err)
	}
	if err := s.Handle(ctx, at(event("evt_1", "customer.subscription.deleted", "sub_1", "cus_1", "canceled", ""), 1500)); err != nil {
		t.Fatal(err)
	}
	row := subscriptionRow(t, s, "sub_1")
	if row.Status != "canceled" || row.StripeEventAt != 2000 {
		t.Fatalf("row = %s at %d, want canceled at 2000", row.Status, row.StripeEventAt)
	}
}

// An API answer (eventAt 0) is Stripe's current state: it applies, and it
// leaves the stored event time alone, so events keep being ordered on
// Stripe's clock only.
func TestRgBillingrtAnAPIAnswerAppliesWithoutMovingTheEventTime(t *testing.T) {
	s := service(t)
	ctx := context.Background()
	customerFor(t, s, 7, "cus_1")

	if err := s.Handle(ctx, at(event("evt_1", "customer.subscription.created", "sub_1", "cus_1", "active", ""), 1000)); err != nil {
		t.Fatal(err)
	}
	remote := billing.Subscription{ID: "sub_1", CustomerID: "cus_1", Status: "active", CancelAtPeriodEnd: true}
	if err := s.apply(ctx, s.db, 7, remote, 0); err != nil {
		t.Fatal(err)
	}
	row := subscriptionRow(t, s, "sub_1")
	if !row.CancelAtPeriodEnd || row.StripeEventAt != 1000 {
		t.Fatalf("row = cancel %v at %d, want cancel true at 1000", row.CancelAtPeriodEnd, row.StripeEventAt)
	}
}
