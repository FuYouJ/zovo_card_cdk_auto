package cardplatform

import (
	"slices"
	"testing"
)

func TestGrokPaymentCountry(t *testing.T) {
	cases := map[string]string{"": "US", "hk": "HK", " NG ": "NG", "MX": "MX", "BR": "BR", "IL": "IL", "PH": "US", "JP": "US"}
	for in, want := range cases {
		if got := GrokPaymentCountry(in); got != want {
			t.Fatalf("GrokPaymentCountry(%q)=%q want %q", in, got, want)
		}
	}
}

func TestGrokCataloguePreservesPaymentRegions(t *testing.T) {
	const plans = `"plans":{"grok_premium_monthly":{"enabled":true}},"registry":[{"key":"premium_monthly"}]`
	t.Run("uses card platform regions", func(t *testing.T) {
		got := plansFixture(t, "grok", `{"code":0,"data":{`+plans+`,
			"payment_regions":[{"country":"US","currency":"USD"},{"country":"HK","currency":"USD"},
				{"country":"NG","currency":"USD"},{"country":"MX","currency":"USD"},
				{"country":"BR","currency":"USD"},{"country":"IL","currency":"USD"}]}}`).PaymentRegions
		want := []PaymentRegion{
			{Country: "US", Currency: "USD"},
			{Country: "HK", Currency: "USD"},
			{Country: "NG", Currency: "USD"},
			{Country: "MX", Currency: "USD"},
			{Country: "BR", Currency: "USD"},
			{Country: "IL", Currency: "USD"},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("Grok regions = %+v, want %+v", got, want)
		}
	})
	t.Run("falls back for older card platforms", func(t *testing.T) {
		got := plansFixture(t, "grok", `{"code":0,"data":{`+plans+`}}`).PaymentRegions
		want := []PaymentRegion{{Country: "US", Currency: "USD"}}
		if !slices.Equal(got, want) {
			t.Fatalf("Grok regions = %+v, want %+v", got, want)
		}
	})
}
