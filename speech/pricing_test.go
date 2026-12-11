package speech

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/money"
)

func rate(s string) *money.Amount {
	a := money.MustParseAmount(s)
	return &a
}

func sheet() Pricing {
	return Pricing{Currency: "USD", UpdatedAt: "2026-12-11",
		PerTextRune: rate("0.00008"), PerAudioHour: rate("0.20")}
}

func TestPricingValidate(t *testing.T) {
	if err := sheet().Validate(); err != nil {
		t.Fatal(err)
	}
	free := Pricing{Currency: "USD", UpdatedAt: "2026-12-11", PerTextRune: rate("0")}
	if err := free.Validate(); err != nil {
		t.Fatalf("zero rate means free and is valid: %v", err)
	}
	for name, p := range map[string]Pricing{
		"no currency":     {UpdatedAt: "2026-12-11", PerTextRune: rate("1")},
		"padded currency": {Currency: " USD", UpdatedAt: "2026-12-11", PerTextRune: rate("1")},
		"no date":         {Currency: "USD", PerTextRune: rate("1")},
		"bad date":        {Currency: "USD", UpdatedAt: "2026-12-1", PerTextRune: rate("1")},
		"no rates":        {Currency: "USD", UpdatedAt: "2026-12-11"},
		"negative":        {Currency: "USD", UpdatedAt: "2026-12-11", PerAudioHour: rate("-1")},
	} {
		if p.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPricingCloneAndJSON(t *testing.T) {
	p := sheet()
	clone := p.Clone()
	*clone.PerTextRune = 9
	if *p.PerTextRune == 9 {
		t.Fatal("clone shares a rate")
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var back Pricing
	if err := json.Unmarshal(data, &back); err != nil ||
		*back.PerTextRune != *p.PerTextRune || *back.PerAudioHour != *p.PerAudioHour {
		t.Fatalf("round trip %s: %+v %v", data, back, err)
	}
	for _, bad := range []string{
		`{"currency":"USD","updated_at":"2026-12-11"}`,
		`{"currency":"USD","updated_at":"2026-12-11","per_text_rune":"1","per_rune":"1"}`,
	} {
		if json.Unmarshal([]byte(bad), &back) == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestPricingEstimate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		p     Pricing
		u     *Usage
		total string // empty: no estimate
	}{
		{"runes", sheet(), &Usage{TextRunes: 39}, "0.00312"},
		{"seconds", sheet(), &Usage{ProviderAudioSeconds: 2.8}, "0.000155556"},
		{"both", sheet(), &Usage{TextRunes: 1000, ProviderAudioSeconds: 3600}, "0.28"},
		{"zero usage", sheet(), &Usage{}, "0"},
		// 1 s at $0.0018 / h is 0.5 nano: ties go to even (0).
		{"tie to even down", Pricing{Currency: "USD", UpdatedAt: "2026-12-11",
			PerAudioHour: rate("0.0000018")}, &Usage{ProviderAudioSeconds: 1}, "0"},
		// 3 s is 1.5 nanos: ties go to even (2).
		{"tie to even up", Pricing{Currency: "USD", UpdatedAt: "2026-12-11",
			PerAudioHour: rate("0.0000018")}, &Usage{ProviderAudioSeconds: 3}, "0.000000002"},
		// 1.8 s is 0.9 nano, from the decimal 1.8 rather than its
		// binary approximation; it rounds to 1.
		{"decimal seconds", Pricing{Currency: "USD", UpdatedAt: "2026-12-11",
			PerTextRune: rate("0.000000001"), PerAudioHour: rate("0.0000018")},
			&Usage{TextRunes: 1, ProviderAudioSeconds: 1.8}, "0.000000002"},
		{"nil usage", sheet(), nil, ""},
		{"unpriced runes", Pricing{Currency: "USD", UpdatedAt: "2026-12-11",
			PerAudioHour: rate("1")}, &Usage{TextRunes: 1}, ""},
		{"unpriced seconds", Pricing{Currency: "USD", UpdatedAt: "2026-12-11",
			PerTextRune: rate("1")}, &Usage{ProviderAudioSeconds: 1}, ""},
		{"tokens", sheet(), &Usage{TextRunes: 1,
			ProviderTokens: &llm.Usage{InputTokens: 3}}, ""},
		{"empty tokens", sheet(), &Usage{TextRunes: 1000,
			ProviderTokens: &llm.Usage{}}, "0.08"},
		{"invalid sheet", Pricing{Currency: "USD", PerTextRune: rate("1")},
			&Usage{TextRunes: 1}, ""},
		{"negative runes", sheet(), &Usage{TextRunes: -1}, ""},
		{"NaN seconds", sheet(), &Usage{ProviderAudioSeconds: math.NaN()}, ""},
		{"huge seconds", sheet(), &Usage{ProviderAudioSeconds: 1e300}, ""},
		{"overflow", Pricing{Currency: "USD", UpdatedAt: "2026-12-11",
			PerTextRune: rate("9000000000")}, &Usage{TextRunes: 2}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cost, ok := tc.p.Estimate(tc.u)
			if tc.total == "" {
				if ok {
					t.Fatalf("estimated %+v", cost)
				}
				return
			}
			if !ok || cost.Total != money.MustParseAmount(tc.total) ||
				cost.Currency != "USD" ||
				cost.Source != llm.CostSourceListPriceEstimate ||
				!cost.BreakdownUnavailable || cost.Input != 0 || cost.Output != 0 {
				t.Fatalf("cost %+v ok %v, want total %s", cost, ok, tc.total)
			}
		})
	}
}

func TestUsageClone(t *testing.T) {
	var nilUsage *Usage
	if nilUsage.Clone() != nil {
		t.Fatal("nil clone")
	}
	u := &Usage{TextRunes: 1, ProviderTokens: &llm.Usage{InputTokens: 2}}
	c := u.Clone()
	c.ProviderTokens.InputTokens = 9
	if u.ProviderTokens.InputTokens != 2 {
		t.Fatal("clone shares token usage")
	}
}
