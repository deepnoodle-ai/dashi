package catalog

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/money"
)

// regionalSurchargesChecked is the date every regional surcharge was last
// checked against the provider's page.
const regionalSurchargesChecked = "2027-01-01"

// regionalSurchargeSource is one provider page that states what the listed
// models cost at the provider's regional endpoints. Every surcharge in the
// catalog, zero included, must appear here.
type regionalSurchargeSource struct {
	provider string
	url      string
	checked  string
	percent  int
	models   []string
}

var regionalSurchargeSources = []regionalSurchargeSource{
	{
		// "Regional processing (data residency) endpoints are charged a 10%
		// uplift for models released on or after March 5, 2026." The models
		// served in the United States are listed for /v1/responses at
		// https://developers.openai.com/api/docs/guides/data-residency.md;
		// gpt-5.6 is OpenAI's alias for the listed gpt-5.6-sol.
		provider: "openai",
		url:      openAIPricing,
		checked:  regionalSurchargesChecked,
		percent:  10,
		models: []string{
			"gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-astra",
			"gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol", "gpt-6-luna",
			"gpt-5.6", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
			"gpt-5.5", "gpt-5.5-pro", "gpt-5.4", "gpt-5.4-pro",
			"gpt-5.4-mini", "gpt-5.4-nano",
		},
	},
	{
		// Served in the United States and released before March 5, 2026.
		provider: "openai",
		url:      openAIPricing,
		checked:  regionalSurchargesChecked,
		percent:  0,
		models: []string{
			"gpt-5.2", "gpt-5.2-pro", "gpt-5.1", "gpt-4.1", "gpt-4.1-mini",
			"gpt-4o",
		},
	},
	{
		// "their token usage is billed at 1.1x the global token rates". The
		// two models are the only ones served there:
		// https://docs.x.ai/developers/advanced-api-usage/regions.
		provider: "grok",
		url:      grokPricing,
		checked:  regionalSurchargesChecked,
		percent:  10,
		models:   []string{"grok-4.7", "grok-4.6"},
	},
	{
		// "Regional inference is billed at 1.1× standard list pricing (a 10%
		// upcharge) for input tokens, output tokens, cached reads, and cache
		// writes." The EU endpoint listed every cataloged model on
		// 2027-01-01 and the U.S. one three of them.
		provider: "mistral",
		url:      "https://docs.mistral.ai/inference/regional-inference",
		checked:  regionalSurchargesChecked,
		percent:  10,
		models: []string{
			"mistral-5-flash",
			"mistral-5-nano",
			"mistral-medium-latest",
			"magistral-medium-latest",
			"mistral-medium-2604",
			"mistral-medium-3-5",
			"mistral-small-latest",
			"magistral-small-latest",
			"mistral-small-2603",
			"mistral-large-4",
			"mistral-large-4-0",
			"mistral-large-latest",
			"zai-glm-5-4",
			"zai-glm-5-3",
			"zai-glm-5-3-flash",
			"deepseek-v4-1-flash-1017",
			"ministral-14b-latest",
			"ministral-14b-2512",
			"ministral-8b-latest",
			"ministral-8b-2512",
			"ministral-3b-latest",
			"ministral-3b-2512",
			"codestral-latest",
		},
	},
	{
		// Vertex AI lists a "Non-global" row 10% above the "Global" row, in
		// effect since 2026-07-01 for "Generally available Gemini 3 and
		// later" models. The preview models have no such row.
		provider: "google",
		url:      vertexPricing,
		checked:  regionalSurchargesChecked,
		percent:  10,
		models: []string{
			"gemini-4-carbon", "gemini-4-neon", "gemini-helium",
			"gemini-4-hydrogen", "gemini-4-argon", "gemini-3.8-flash",
			"gemini-3.7-flash", "gemini-3.6-flash", "gemini-3.5-flash",
			"gemini-3.5-flash-lite", "gemini-3.1-flash-lite",
		},
	},
	{
		// Vertex AI lists one Gemini 2.5 price for every location.
		provider: "google",
		url:      vertexPricing,
		checked:  regionalSurchargesChecked,
		percent:  0,
		models:   []string{"gemini-2.5-flash-lite"},
	},
}

const vertexPricing = "https://cloud.google.com/vertex-ai/generative-ai/pricing"

func TestEveryRegionalSurchargeNamesTheProviderPageThatStatesIt(t *testing.T) {
	type key struct{ provider, model string }
	sourced := map[key]regionalSurchargeSource{}
	for _, s := range regionalSurchargeSources {
		if s.url == "" || s.checked != regionalSurchargesChecked {
			t.Fatalf("%s row needs a url and checked date %s", s.provider, regionalSurchargesChecked)
		}
		for _, model := range s.models {
			if _, ok := Find(s.provider, model); !ok {
				t.Fatalf("sourced model %s %q is not in the catalog", s.provider, model)
			}
			if _, dup := sourced[key{s.provider, model}]; dup {
				t.Fatalf("%s is sourced twice", model)
			}
			sourced[key{s.provider, model}] = s
		}
	}
	for _, provider := range Providers() {
		for _, e := range Entries(provider) {
			regional, ok := e.PricingIn("us")
			s, want := sourced[key{provider, e.Model}]
			if ok != want {
				t.Fatalf("%s %s: regional price known = %t, sourced = %t", provider, e.Model, ok, want)
			}
			if !ok {
				continue
			}
			if regional.Reference != s.url {
				t.Fatalf("%s reference = %q, want %q", e.Model, regional.Reference, s.url)
			}
			base, raised := allRates(*e.Pricing), allRates(regional)
			if len(base) < 4 || len(base) != len(raised) {
				t.Fatalf("%s has %d rates, %d regional", e.Model, len(base), len(raised))
			}
			for i := range base {
				if raised[i].Nanos()*100 != base[i].Nanos()*int64(100+s.percent) {
					t.Fatalf("%s regional rate = %s, want exactly %s plus %d%%",
						e.Model, raised[i], base[i], s.percent)
				}
			}
		}
	}
}

// allRates lists every token rate of a sheet in a fixed order.
func allRates(p llm.Pricing) []money.Amount {
	sets := []llm.Rates{p.Base}
	for _, tier := range p.Tiers {
		sets = append(sets, tier.Rates)
	}
	for _, modality := range slices.Sorted(maps.Keys(p.Modality)) {
		sets = append(sets, p.Modality[modality])
	}
	var all []money.Amount
	for _, r := range sets {
		all = append(all, r.Input, r.Output, r.CacheRead, r.CacheWrite)
		for _, optional := range []*money.Amount{r.CacheWrite1h, r.CacheWrite12h} {
			if optional != nil {
				all = append(all, *optional)
			}
		}
	}
	return all
}

// Expected totals are computed by hand from the published rates.
func TestRegionalEstimates(t *testing.T) {
	for _, tc := range []struct {
		name, provider, model string
		usage                 llm.Usage
		global, us            string
	}{
		{
			// 10,000×0.1 + 100,000×0.01 + 5,000×0.125 + 3,000×0.25 + 2,000×0.5
			name: "cached tokens", provider: "openai", model: "gpt-6-luna",
			usage: llm.Usage{
				InputTokens: 10_000, CacheReadInputTokens: 100_000,
				CacheCreationInputTokens: 8_000, CacheCreation12hInputTokens: 3_000,
				OutputTokens: 2_000,
			},
			global: "0.004375", us: "0.0048125",
		},
		{
			// 200,000×4 + 100,000×0.2 + 10,000×15, above 272K input tokens
			name: "long-context tier", provider: "openai", model: "gpt-6.2-sol",
			usage: llm.Usage{
				InputTokens: 200_000, CacheReadInputTokens: 100_000, OutputTokens: 10_000,
			},
			global: "0.97", us: "1.067",
		},
		{
			// The usage and the U.S. total are from a live call to
			// us.api.grok.com on 2027-01-01, which xAI billed at
			// 10,846,000 ticks.
			name: "xAI's own bill", provider: "grok", model: "grok-4.7",
			usage: llm.Usage{
				InputTokens: 103, CacheReadInputTokens: 1_152, OutputTokens: 34,
			},
			global: "0.000986", us: "0.0010846",
		},
		{
			// 1,000×2 plus two searches at $0.005, which cost the same
			// everywhere
			name: "provider tool fees", provider: "grok", model: "grok-4.7",
			usage: llm.Usage{
				InputTokens: 1_000,
				Requests:    map[string]int{llm.MeterWebSearch: 2},
			},
			global: "0.012", us: "0.0122",
		},
		{
			// 1,000×1.5 + 10,000×0.075 + 100×7.5
			name: "Vertex AI", provider: "google", model: "gemini-helium",
			usage: llm.Usage{
				InputTokens: 1_000, CacheReadInputTokens: 10_000, OutputTokens: 100,
			},
			global: "0.003", us: "0.0033",
		},
		{
			// 6,000×0.25 + 4,000×0.5 + 1,000×1.5
			name: "audio input", provider: "google", model: "gemini-3.1-flash-lite",
			usage: llm.Usage{
				InputTokens: 10_000, OutputTokens: 1_000,
				ModalityTokens: map[string]llm.ModalityTokenUsage{
					"text":  {InputTokens: 6_000},
					"audio": {InputTokens: 4_000},
				},
			},
			global: "0.005", us: "0.0055",
		},
		{
			name: "no OpenAI surcharge", provider: "openai", model: "gpt-5.2",
			usage:  llm.Usage{InputTokens: 1_000},
			global: "0.00175", us: "0.00175",
		},
		{
			name: "no Vertex AI surcharge", provider: "google", model: "gemini-2.5-flash-lite",
			usage: llm.Usage{
				InputTokens:    10_000,
				ModalityTokens: map[string]llm.ModalityTokenUsage{"text": {InputTokens: 10_000}},
			},
			global: "0.001", us: "0.001",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, ok := Find(tc.provider, tc.model)
			if !ok {
				t.Fatalf("%s is missing", tc.model)
			}
			for region, want := range map[string]string{
				"": tc.global, "global": tc.global, "us": tc.us,
			} {
				pricing, ok := e.PricingIn(region)
				if !ok {
					t.Fatalf("no price in %q", region)
				}
				cost, ok := pricing.Estimate(&tc.usage)
				if !ok || cost.Total != money.MustParseAmount(want) {
					t.Errorf("cost in %q = %s, want %s", region, cost, want)
				}
			}
			// The entry's own sheet, which existing callers estimate from,
			// is the global one.
			cost, ok := e.Pricing.Estimate(&tc.usage)
			if !ok || cost.Total != money.MustParseAmount(tc.global) {
				t.Errorf("Entry.Pricing cost = %s, want %s", cost, tc.global)
			}
		})
	}
}

// A model the provider does not document in a region has no price there,
// rather than the global one.
func TestPricingInUnknownRegionalPrice(t *testing.T) {
	for _, tc := range []struct{ provider, model string }{
		{"grok", "grok-4.5"},
		{"google", "gemini-3.1-pro-preview"},
		{"openai", "gpt-6-cyber"},
		{"anthropic", "claude-sonnet-5"},
	} {
		e, ok := Find(tc.provider, tc.model)
		if !ok {
			t.Fatalf("%s is missing", tc.model)
		}
		if _, ok := e.PricingIn(""); !ok {
			t.Errorf("%s lost its global price", tc.model)
		}
		if pricing, ok := e.PricingIn("us"); ok {
			t.Errorf("%s U.S. price = %+v, want none", tc.model, pricing)
		}
	}
}

func TestLookupAtRegionalDestination(t *testing.T) {
	const api, endpoint = "openai.responses", "https://us.api.openai.com/v1/responses"
	regional, ok := Lookup(api, endpoint, "gpt-5.4")
	if !ok {
		t.Fatal("gpt-5.4 is not documented at the U.S. endpoint")
	}
	global, _ := Lookup(api, "https://api.openai.com/v1/responses", "gpt-5.4")
	if regional.Pricing.Base.Input != money.MustParseAmount("2.75") ||
		global.Pricing.Base.Input != money.MustParseAmount("2.5") {
		t.Fatalf("input rates = %s regional, %s global", regional.Pricing.Base.Input, global.Pricing.Base.Input)
	}
	if regional.Evidence.Endpoint != endpoint {
		t.Fatalf("evidence endpoint = %q", regional.Evidence.Endpoint)
	}
	if !reflect.DeepEqual(regional.Capabilities, global.Capabilities) {
		t.Fatal("capabilities differ at the U.S. endpoint")
	}
	if _, ok := Lookup(api, endpoint, "gpt-6-cyber"); ok {
		t.Fatal("found a model OpenAI does not list in the United States")
	}
}

func TestBindPricesTheEndpointsRegion(t *testing.T) {
	const helium = "/v1/projects/p/locations/l/publishers/google/models/gemini-helium:generateContent"
	for _, tc := range []struct {
		name, provider, model, api, endpoint string
		want                                 string // input rate
	}{
		{"Vertex AI global", "google", "gemini-helium", "google.generate_content", "https://aiplatform.googleapis.com" + helium, "1.5"},
		{"Vertex AI multi-region", "google", "gemini-helium", "google.generate_content", "https://aiplatform.us.rep.googleapis.com" + helium, "1.65"},
		{"Vertex AI region", "google", "gemini-helium", "google.generate_content", "https://europe-west4-aiplatform.googleapis.com" + helium, "1.65"},
		{"Vertex AI without a regional price", "google", "gemini-3.1-pro-preview", "google.generate_content", "https://aiplatform.us.rep.googleapis.com/v1/x", "2"},
		{"Vertex AI for a provider without regional prices", "anthropic", "claude-sonnet-5", "anthropic.messages", "https://us-east5-aiplatform.googleapis.com/v1/x", "2"},
		{"Gemini API v1", "google", "gemini-helium", "google.generate_content", "https://generativelanguage.googleapis.com/v1/models/gemini-helium:generateContent", "1.5"},
		{"OpenAI U.S.", "openai", "gpt-5.4", "openai.responses", "https://us.api.openai.com/v1/responses", "2.75"},
		{"OpenAI Europe", "openai", "gpt-5.4", "openai.responses", "https://eu.api.openai.com/v1/responses", "2.75"},
		{"host in another form", "openai", "gpt-5.4", "openai.responses", "https://US.api.openai.com:443/v1/responses", "2.75"},
		{"Mistral Europe", "mistral", "mistral-large-4", "openai.completions", "https://api.eu.mistral.ai/v1/chat/completions", "0.77"},
		{"Mistral global", "mistral", "mistral-large-4", "openai.completions", "https://api.mistral.ai/v1/chat/completions", "0.7"},
		{"xAI U.S.", "grok", "grok-4.7", "openai.responses", "https://us.api.grok.com/v1/responses", "2.2"},
		{"another API on a regional host", "openai", "gpt-5.4", "openai.completions", "https://us.api.openai.com/v1/chat/completions", "2.75"},
		{"proxy", "openai", "gpt-5.4", "openai.responses", "https://proxy.example.test/v1/responses", "2.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, ok := Find(tc.provider, tc.model)
			if !ok {
				t.Fatalf("%s is missing", tc.model)
			}
			info, err := e.Bind(tc.api, tc.endpoint)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Pricing.Base.Input.String(); got != tc.want {
				t.Fatalf("input rate = %q, want %q", got, tc.want)
			}
		})
	}
}

// An application can replace an entry's price, such as with a negotiated one.
// The surcharge then applies to that price.
func TestRegionalPriceFollowsTheEntrysPrice(t *testing.T) {
	e, _ := Find("google", "gemini-helium")
	e.Pricing.Base.Input = money.MustParseAmount("0.9")
	// 0.000000001 plus 10% has no exact amount, so it rounds up.
	e.Pricing.Base.CacheRead = money.MustParseAmount("0.000000001")
	pricing, ok := e.PricingIn("us")
	if !ok || pricing.Base.Input != money.MustParseAmount("0.99") ||
		pricing.Base.CacheRead != money.MustParseAmount("0.000000002") {
		t.Fatalf("U.S. rates = %+v", pricing.Base)
	}
	info, err := e.Bind("google.interactions",
		"https://aiplatform.us.rep.googleapis.com/v1/projects/p/locations/us/interactions")
	if err != nil {
		t.Fatal(err)
	}
	if info.Pricing.Base.Input != money.MustParseAmount("0.99") {
		t.Fatalf("bound input rate = %s", info.Pricing.Base.Input)
	}
	e.Pricing = nil
	if _, ok := e.PricingIn("us"); ok {
		t.Fatal("an entry without a price has a regional price")
	}
}

// TestSurchargeRaisesEveryRate fills every field of llm.Rates, so a rate
// added to that type cannot be left without the surcharge.
func TestSurchargeRaisesEveryRate(t *testing.T) {
	fill := func(amount string) llm.Rates {
		var rates llm.Rates
		v := reflect.ValueOf(&rates).Elem()
		for i := range v.NumField() {
			value := money.MustParseAmount(amount)
			if f := v.Field(i); f.Kind() == reflect.Pointer {
				f.Set(reflect.ValueOf(&value))
			} else {
				f.Set(reflect.ValueOf(value))
			}
		}
		return rates
	}
	sheet := func(base, tier, audio string) llm.Pricing {
		return llm.Pricing{
			Currency:  "USD",
			UpdatedAt: "2027-01-01",
			Base:      fill(base),
			Tiers:     []llm.PriceTier{{MinInputTokens: 10, Rates: fill(tier)}},
			Modality:  map[string]llm.Rates{"audio": fill(audio)},
			Requests:  map[string]money.Amount{llm.MeterWebSearch: money.MustParseAmount("0.01")},
		}
	}
	original := sheet("1", "2", "0.05")
	got := surcharge{percent: 10, reference: "https://example.test/regions"}.addTo(original)
	want := sheet("1.1", "2.2", "0.055")
	want.Reference = "https://example.test/regions"
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sheet = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(original, sheet("1", "2", "0.05")) {
		t.Fatal("the surcharge changed the original sheet")
	}
}

func TestPricingInReturnsIndependentCopies(t *testing.T) {
	e, _ := Find("openai", "gpt-6.2-sol")
	for _, region := range []string{"", "us"} {
		first, _ := e.PricingIn(region)
		first.Tiers[0].Rates.Input = 0
		clear(first.Requests)
		if again, _ := e.PricingIn(region); again.Tiers[0].Rates.Input == 0 || len(again.Requests) == 0 {
			t.Fatalf("PricingIn(%q) shares its sheet with callers", region)
		}
	}
}

func TestParseRejectsInvalidRegionalSurcharge(t *testing.T) {
	const reference = `"regional_surcharge_reference":"https://example.test/regions",`
	const pricing = `,"pricing":{"currency":"USD","updated_at":"2026-09-27",` +
		`"base":{"input":"1","output":"2","cache_read":"0.1","cache_write":"1"}}`
	for name, tc := range map[string]struct {
		reference, surcharge, pricing, want string
	}{
		"no price":      {reference, "10", "", "regional_surcharge_percent"},
		"no reference":  {"", "10", pricing, "regional_surcharge_percent"},
		"negative":      {reference, "-10", pricing, "regional_surcharge_percent"},
		"multiplier":    {reference, "1.1", pricing, "cannot unmarshal"},
		"valid control": {reference, "10", pricing, ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse([]byte(`{"provider":"p","source":"https://example.test/models",` +
				tc.reference + `"default":"m","destinations":[{"api":"a","endpoint":"https://example.test/v1"}],` +
				`"models":[{"model":"m","apis":["a"],"qualified_at":"2026-09-27","capabilities":{},` +
				`"regional_surcharge_percent":` + tc.surcharge + tc.pricing + `}]}`))
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// Clients get catalog facts at exactly these regional endpoints, and each
// comes after the provider's default endpoint for the API.
func TestRegionalDestinations(t *testing.T) {
	got := map[string]string{}
	for _, provider := range Providers() {
		hasDefault := map[string]bool{}
		for _, d := range Destinations(provider) {
			region := endpointRegion(d.Endpoint)
			if region == "" {
				hasDefault[d.API] = true
				continue
			}
			if !hasDefault[d.API] {
				t.Fatalf("%s comes before the default endpoint", d.Endpoint)
			}
			got[d.Endpoint] = provider + " " + d.API + " " + region
		}
	}
	want := map[string]string{
		"https://us.api.openai.com/v1/responses": "openai openai.responses us",
		"https://us.api.grok.com/v1/responses":   "grok openai.responses us",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("regional destinations = %v, want %v", slices.Collect(maps.Keys(got)), want)
	}
}
