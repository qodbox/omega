package integration

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The billing and currency endpoints are presented in the README as working.
// These tests drive them over HTTP, from the route to a fake Stripe and a fake
// rate provider, so a broken wire between routes, controllers, services and
// the Stripe client fails here and not in production.

const (
	fakeStripeAPIKey = "sk_test_quality_e2e"
	fakeStripeSigner = "whsec_quality_e2e"
)

// fakeStripe answers the handful of Stripe endpoints the billing layer calls
// and records what it was asked.
type fakeStripe struct {
	mu       sync.Mutex
	calls    []string
	checkout url.Values
}

func (f *fakeStripe) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
}

func (f *fakeStripe) subscription(cancelAtPeriodEnd bool, status string) map[string]any {
	return map[string]any{
		"id": "sub_quality", "customer": "cus_quality", "status": status, "currency": "eur",
		"cancel_at_period_end": cancelAtPeriodEnd,
		"current_period_end":   time.Now().Add(30 * 24 * time.Hour).Unix(),
		"items":                map[string]any{"data": []any{map[string]any{"price": map[string]any{"id": "price_quality_pro"}}}},
	}
}

func (f *fakeStripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	if r.Header.Get("Authorization") != "Bearer "+fakeStripeAPIKey {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_ = r.ParseForm()
	var answer map[string]any
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/prices/price_quality_pro":
		answer = map[string]any{
			"id": "price_quality_pro", "currency": "eur", "unit_amount": 1900,
			"recurring":        map[string]any{"interval": "month", "interval_count": 1},
			"currency_options": map[string]any{"usd": map[string]any{"unit_amount": 2100}},
		}
	case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
		answer = map[string]any{"id": "cus_quality", "email": r.PostForm.Get("email")}
	case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
		f.mu.Lock()
		f.checkout = r.PostForm
		f.mu.Unlock()
		answer = map[string]any{"id": "cs_quality", "url": "https://checkout.stripe.test/cs_quality"}
	case r.Method == http.MethodPost && r.URL.Path == "/v1/billing_portal/sessions":
		answer = map[string]any{"id": "bps_quality", "url": "https://billing.stripe.test/portal"}
	case r.Method == http.MethodPost && r.URL.Path == "/v1/subscriptions/sub_quality":
		answer = f.subscription(r.PostForm.Get("cancel_at_period_end") == "true", "active")
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

func fakeRates() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"base":"EUR","rates":{"USD":1.1,"GBP":0.85,"JPY":160}}`))
	}))
}

func bootBilling(t *testing.T) (*server, *fakeStripe) {
	t.Helper()
	stripe := &fakeStripe{}
	stripeServer := httptest.NewServer(stripe)
	t.Cleanup(stripeServer.Close)
	rates := fakeRates()
	t.Cleanup(rates.Close)

	s := bootWith(t, map[string]string{
		"BILLING_ENABLED":       "true",
		"STRIPE_SECRET_KEY":     fakeStripeAPIKey,
		"STRIPE_WEBHOOK_SECRET": fakeStripeSigner,
		"STRIPE_BASE_URL":       stripeServer.URL,
		"STRIPE_PRICE_PRO":      "price_quality_pro",
		"CURRENCY_ENDPOINT":     rates.URL,
	})
	return s, stripe
}

// signedWebhook posts a Stripe event signed the way Stripe signs it.
func signedWebhook(t *testing.T, s *server, id, kind string, object map[string]any) response {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"id": id, "type": kind, "created": time.Now().Unix(), "livemode": false,
		"data": map[string]any{"object": object},
	})
	if err != nil {
		t.Fatal(err)
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(fakeStripeSigner))
	mac.Write([]byte(stamp + "." + string(payload)))

	request := httptest.NewRequest(http.MethodPost, "/api/billing/webhook", strings.NewReader(string(payload)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Stripe-Signature", "t="+stamp+",v1="+hex.EncodeToString(mac.Sum(nil)))
	result, err := s.app.Fiber.Test(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = result.Body.Close() }()
	answer := response{status: result.StatusCode, body: map[string]any{}}
	_ = json.NewDecoder(result.Body).Decode(&answer.body)
	return answer
}

func TestBillingPlansArePricedFromStripeInTheReadersCurrency(t *testing.T) {
	s, _ := bootBilling(t)

	answer := s.get("/api/billing/plans?currency=USD")
	if answer.status != http.StatusOK {
		t.Fatalf("plans: %d %s", answer.status, answer.raw)
	}
	var pro map[string]any
	for _, item := range answer.list() {
		if offer, _ := item.(map[string]any); offer["name"] == "pro" {
			pro = offer
		}
	}
	if pro == nil {
		t.Fatalf("the pro plan is missing: %s", answer.raw)
	}
	// USD is declared on the Stripe price: Stripe's own amount, really charged.
	if pro["amount"] != float64(2100) || pro["currency"] != "USD" || pro["charged"] != true {
		t.Errorf("pro in USD = %v, want 2100 USD charged", pro)
	}

	converted := s.get("/api/billing/plans?currency=GBP")
	for _, item := range converted.list() {
		if offer, _ := item.(map[string]any); offer["name"] == "pro" && offer["charged"] != false {
			t.Errorf("a converted price must say it is not charged in GBP: %v", offer)
		}
	}
}

func TestBillingCheckoutWebhookCancelResumeEndToEnd(t *testing.T) {
	s, stripe := bootBilling(t)
	s.signUp("billing@integration.test")

	if answer := s.get("/api/billing/subscription"); answer.status != http.StatusOK || answer.body["data"] != nil {
		t.Fatalf("before any checkout: %d %s, want a null subscription", answer.status, answer.raw)
	}
	billingCheckout(t, s, stripe)
	billingWebhook(t, s, stripe)

	if portal := s.post("/api/billing/portal", nil); portal.status != http.StatusOK || portal.data()["url"] != "https://billing.stripe.test/portal" {
		t.Errorf("portal: %d %s", portal.status, portal.raw)
	}
	billingCancelAndResume(t, s)
}

// billingCheckout refuses an unknown plan, then opens a checkout on the
// configured price id.
func billingCheckout(t *testing.T, s *server, stripe *fakeStripe) {
	t.Helper()
	if answer := s.post("/api/billing/checkout", map[string]any{"plan": "gold"}); answer.status != http.StatusUnprocessableEntity {
		t.Errorf("unknown plan: status = %d, want 422", answer.status)
	}
	checkout := s.post("/api/billing/checkout", map[string]any{"plan": "pro"})
	if checkout.status != http.StatusOK || checkout.data()["url"] != "https://checkout.stripe.test/cs_quality" {
		t.Fatalf("checkout: %d %s", checkout.status, checkout.raw)
	}
	stripe.mu.Lock()
	price := stripe.checkout.Get("line_items[0][price]")
	stripe.mu.Unlock()
	if price != "price_quality_pro" {
		t.Errorf("checkout sent price %q to Stripe, want the configured price id", price)
	}
}

// billingWebhook applies a signed subscription event, acknowledges its replay,
// and checks the subscription it created. Stripe owns the truth: nothing is
// subscribed until the webhook says so.
func billingWebhook(t *testing.T, s *server, stripe *fakeStripe) {
	t.Helper()
	created := signedWebhook(t, s, "evt_quality_1", "customer.subscription.created", stripe.subscription(false, "active"))
	if created.status != http.StatusOK {
		t.Fatalf("webhook: %d %v", created.status, created.body)
	}
	if replay := signedWebhook(t, s, "evt_quality_1", "customer.subscription.created", stripe.subscription(false, "active")); replay.status != http.StatusOK {
		t.Errorf("a replayed event must be acknowledged: %d", replay.status)
	}
	current := s.get("/api/billing/subscription")
	if data := current.data(); data["plan"] != "pro" || data["active"] != true || data["cancel_at_period_end"] != false {
		t.Fatalf("after the webhook: %s", current.raw)
	}
}

// billingCancelAndResume cancels at period end, resumes, and refuses a second
// resume.
func billingCancelAndResume(t *testing.T, s *server) {
	t.Helper()
	cancelled := s.post("/api/billing/cancel", nil)
	if cancelled.status != http.StatusOK || cancelled.data()["cancel_at_period_end"] != true {
		t.Fatalf("cancel: %d %s", cancelled.status, cancelled.raw)
	}
	resumed := s.post("/api/billing/resume", nil)
	if resumed.status != http.StatusOK || resumed.data()["cancel_at_period_end"] != false {
		t.Fatalf("resume: %d %s", resumed.status, resumed.raw)
	}
	if again := s.post("/api/billing/resume", nil); again.status == http.StatusOK {
		t.Errorf("resuming a subscription that is not cancelled must be refused: %s", again.raw)
	}
}

func TestBillingRoutesNeedACallerAndAValidSignature(t *testing.T) {
	s, _ := bootBilling(t)

	for _, path := range []string{"/api/billing/checkout", "/api/billing/portal", "/api/billing/cancel", "/api/billing/resume"} {
		if answer := s.post(path, map[string]any{"plan": "pro"}); answer.status != http.StatusUnauthorized {
			t.Errorf("%s without a token: status = %d, want 401", path, answer.status)
		}
	}
	if answer := s.get("/api/billing/subscription"); answer.status != http.StatusUnauthorized {
		t.Errorf("subscription without a token: status = %d, want 401", answer.status)
	}

	forged := httptest.NewRequest(http.MethodPost, "/api/billing/webhook", strings.NewReader(`{"id":"evt_x","type":"customer.subscription.created"}`))
	forged.Header.Set("Stripe-Signature", "t="+strconv.FormatInt(time.Now().Unix(), 10)+",v1=00")
	result, err := s.app.Fiber.Test(forged)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = result.Body.Close() }()
	if result.StatusCode != http.StatusBadRequest {
		t.Errorf("forged webhook: status = %d, want 400", result.StatusCode)
	}
}

func TestCurrencyCatalogueServesTheProviderRates(t *testing.T) {
	rates := fakeRates()
	t.Cleanup(rates.Close)
	s := bootWith(t, map[string]string{"CURRENCY_ENDPOINT": rates.URL})

	answer := s.get("/api/currencies")
	if answer.status != http.StatusOK {
		t.Fatalf("currencies: %d %s", answer.status, answer.raw)
	}
	data := answer.data()
	if data["base"] != "EUR" {
		t.Errorf("base = %v, want EUR", data["base"])
	}
	table, _ := data["rates"].(map[string]any)
	if table["USD"] != 1.1 || table["EUR"] != float64(1) {
		t.Errorf("rates = %v, want the provider's USD and EUR at 1", table)
	}
	if list, _ := data["currencies"].([]any); len(list) == 0 {
		t.Error("the catalogue lists no currency")
	}
}
