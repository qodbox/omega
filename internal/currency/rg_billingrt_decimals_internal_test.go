package currency

import (
	"context"
	"math"
	"testing"
)

// A rate is quoted in major units: one euro buys 160 yen. Amounts travel in
// minor units, so the conversion must also move from cents to yen (which
// have no minor unit) or to fils (a thousandth of a dinar).

func TestRgBillingrtConvertHonoursTheTargetsDecimals(t *testing.T) {
	exchange, _ := quoting(t, `{"rates":{"USD":1.10,"JPY":160.0}}`, Config{})
	ctx := context.Background()

	// 10.00 EUR is 1600 yen, not 160000.
	if got := exchange.Convert(ctx, 1000, "JPY"); got != 1600 {
		t.Fatalf("1000 EUR cents -> JPY = %d, want 1600", got)
	}
	// 0.03 EUR is 4.8 yen: rounded to 5.
	if got := exchange.Convert(ctx, 3, "JPY"); got != 5 {
		t.Fatalf("3 EUR cents -> JPY = %d, want 5", got)
	}
	if got := exchange.Convert(ctx, -3, "JPY"); got != -5 {
		t.Fatalf("-3 EUR cents -> JPY = %d, want -5", got)
	}
	// Two decimals on both sides: unchanged behaviour.
	if got := exchange.Convert(ctx, 1000, "USD"); got != 1100 {
		t.Fatalf("1000 EUR cents -> USD = %d, want 1100", got)
	}
}

func TestRgBillingrtConvertFromHonoursBothSidesDecimals(t *testing.T) {
	exchange, _ := quoting(t, `{"rates":{"USD":1.10,"JPY":160.0}}`, Config{})
	ctx := context.Background()

	cases := []struct {
		minor    int64
		from, to string
		want     int64
	}{
		{1000, "EUR", "JPY", 1600}, // 10.00 EUR -> 1600 yen
		{1600, "JPY", "EUR", 1000}, // 1600 yen -> 10.00 EUR
		{1, "JPY", "EUR", 1},       // 1 yen is 0.625 cent -> 1
		{1000, "EUR", "USD", 1100}, // 10.00 EUR -> 11.00 USD
		{1100, "USD", "EUR", 1000}, // 11.00 USD -> 10.00 EUR
		{1100, "USD", "JPY", 1600}, // 11.00 USD -> 10 EUR -> 1600 yen
		{1600, "JPY", "USD", 1100}, // and back
	}
	for _, c := range cases {
		if got := exchange.ConvertFrom(ctx, c.minor, c.from, c.to); got != c.want {
			t.Errorf("%d %s -> %s = %d, want %d", c.minor, c.from, c.to, got, c.want)
		}
	}
}

// The ECB does not quote three-decimal currencies, so the catalogue holds
// none; an application may still store its amounts in one (its base). The
// fils is a thousandth of a dinar.
func TestRgBillingrtThreeDecimalBaseCurrency(t *testing.T) {
	exchange, _ := quoting(t, `{"rates":{"EUR":3.0,"JPY":480.0}}`, Config{Base: "KWD"})
	ctx := context.Background()

	unit, found := exchange.Unit("KWD")
	if !found || unit.Decimals != 3 {
		t.Fatalf("KWD unit = %+v (found %v), want 3 decimals", unit, found)
	}
	// 1.000 KWD (1000 fils) is 3.00 EUR (300 cents).
	if got := exchange.Convert(ctx, 1000, "EUR"); got != 300 {
		t.Fatalf("1000 fils -> EUR = %d, want 300", got)
	}
	// 1.000 KWD is 480 yen.
	if got := exchange.Convert(ctx, 1000, "JPY"); got != 480 {
		t.Fatalf("1000 fils -> JPY = %d, want 480", got)
	}
	// 3.00 EUR is 1.000 KWD.
	if got := exchange.ConvertFrom(ctx, 300, "EUR", "KWD"); got != 1000 {
		t.Fatalf("300 EUR cents -> KWD = %d, want 1000", got)
	}
	// 480 yen is 1.000 KWD.
	if got := exchange.ConvertFrom(ctx, 480, "JPY", "KWD"); got != 1000 {
		t.Fatalf("480 yen -> KWD = %d, want 1000", got)
	}
	if got := exchange.Format(1500, "KWD"); got != "KWD1.500" {
		t.Fatalf("Format(1500 fils) = %q, want KWD1.500", got)
	}
}

func TestRgBillingrtDecimalsOf(t *testing.T) {
	for code, want := range map[string]int{"EUR": 2, "jpy": 0, "KRW": 0, "BHD": 3, "KWD": 3, "XOF": 0, "ZZZ": 2} {
		if got := decimalsOf(code); got != want {
			t.Errorf("decimalsOf(%s) = %d, want %d", code, got, want)
		}
	}
}

func TestRgBillingrtRescaleSaturatesInsteadOfWrapping(t *testing.T) {
	if got := rescale(math.MaxInt64, 1000, 2, 2); got != math.MaxInt64 {
		t.Fatalf("overflow = %d, want MaxInt64", got)
	}
	if got := rescale(math.MinInt64, 1000, 2, 2); got != math.MinInt64 {
		t.Fatalf("underflow = %d, want MinInt64", got)
	}
	if got := rescale(5, math.NaN(), 2, 2); got != 0 {
		t.Fatalf("NaN = %d, want 0", got)
	}
}
