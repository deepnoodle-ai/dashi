package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/money"
)

func TestEmbeddedFilesParseAndValidate(t *testing.T) {
	c, err := parseAll()
	if err != nil {
		t.Fatalf("embedded catalog is invalid: %v", err)
	}
	want := []string{
		"anthropic",
		"bedrock",
		"google",
		"grok",
		"meta",
		"mistral",
		"openai",
	}
	if got := Providers(); !slices.Equal(got, want) {
		t.Fatalf("providers = %v, want %v", got, want)
	}
	for _, p := range c {
		if len(p.entries) == 0 {
			t.Fatalf("%s has no entries", p.name)
		}
	}
}

func TestEveryEntryBindsToEachDocumentedAPI(t *testing.T) {
	for _, name := range Providers() {
		for _, d := range Destinations(name) {
			for _, e := range Entries(name) {
				if !slices.Contains(e.APIs, d.API) {
					continue
				}
				endpoint := d.resolve(e.Model)
				info, ok := Lookup(d.API, endpoint, e.Model)
				if _, priced := e.PricingIn("us"); endpointRegion(endpoint) != "" && !priced {
					if ok {
						t.Fatalf("%s %s: undocumented at %s", name, e.Model, endpoint)
					}
					continue
				}
				if !ok {
					t.Fatalf(
						"%s %s: no lookup at %s",
						name,
						e.Model,
						endpoint,
					)
				}
				if err := info.Validate(); err != nil {
					t.Fatalf(
						"%s %s: %v",
						name,
						e.Model,
						err,
					)
				}
			}
		}
	}
}

func TestEntriesDateEveryClaim(t *testing.T) {
	// A date after today is a typo. The day of slack covers an entry dated
	// in a time zone that is already a day ahead of UTC.
	today := time.Now().UTC().Add(24 * time.Hour)
	for _, name := range Providers() {
		for _, e := range Entries(name) {
			if e.QualifiedAt.After(today) {
				t.Fatalf(
					"%s %s is qualified in the future",
					name,
					e.Model,
				)
			}
			if e.Pricing == nil {
				continue
			}
			updated, _ := time.Parse(
				time.DateOnly,
				e.Pricing.UpdatedAt,
			)
			if updated.After(today) {
				t.Fatalf(
					"%s %s price is dated in the future",
					name,
					e.Model,
				)
			}
			if e.Pricing.Currency != "USD" ||
				e.Pricing.Reference == "" {
				t.Fatalf(
					"%s %s price lacks a reference",
					name,
					e.Model,
				)
			}
		}
	}
}

func TestEntriesNeverClaimLiveProbes(t *testing.T) {
	for _, name := range Providers() {
		d := Destinations(name)[0]
		for _, e := range Entries(name) {
			if !slices.Contains(e.APIs, d.API) {
				continue
			}
			info, err := e.Bind(d.API, d.resolve(e.Model))
			if err != nil {
				t.Fatal(err)
			}
			if info.Evidence.Method != llm.EvidenceDocumentation {
				t.Fatalf(
					"%s %s method = %q",
					name,
					e.Model,
					info.Evidence.Method,
				)
			}
			if info.Evidence.Owner != Owner {
				t.Fatalf(
					"%s %s owner = %q",
					name,
					e.Model,
					info.Evidence.Owner,
				)
			}
		}
	}
}

func TestDefaultModelIsCurrentEntry(t *testing.T) {
	for _, name := range Providers() {
		model, ok := Default(name)
		if !ok {
			t.Fatalf("%s has no default", name)
		}
		e, ok := Find(name, model)
		if !ok {
			t.Fatalf("%s default %q is not an entry", name, model)
		}
		if e.Lifecycle == LifecycleDeprecated {
			t.Fatalf("%s default %q is deprecated", name, model)
		}
	}
}

func TestSmallModelIsCurrentEntry(t *testing.T) {
	for _, name := range []string{"anthropic", "bedrock", "google", "grok", "meta", "mistral", "openai"} {
		model, ok := Small(name)
		if !ok {
			t.Fatalf("%s has no small model", name)
		}
		e, ok := Find(name, model)
		if !ok || e.Lifecycle == LifecycleDeprecated {
			t.Fatalf("%s small %q is not a current entry", name, model)
		}
		// Small exists to be inexpensive, so it must not cost more to send
		// than the default.
		def, _ := Default(name)
		d, _ := Find(name, def)
		if e.Pricing == nil || d.Pricing == nil {
			t.Fatalf("%s small %q or default %q has no price", name, model, def)
		}
		if e.Pricing.Base.Input.Nanos() > d.Pricing.Base.Input.Nanos() {
			t.Errorf(
				"%s small %q input %s costs more than default %q input %s",
				name, model, e.Pricing.Base.Input, def, d.Pricing.Base.Input,
			)
		}
	}
	if _, ok := Small("no-such-provider"); ok {
		t.Fatal("unknown provider has a small model")
	}
}

func TestAnthropicCacheWriteRates(t *testing.T) {
	// Anthropic bills 5-minute writes at 1.25x input and one-hour writes at
	// 2x input, in every price tier; see design/model-catalog.md.
	for _, e := range Entries("anthropic") {
		if e.Pricing == nil {
			t.Fatalf("%s has no price", e.Model)
		}
		rates := []llm.Rates{e.Pricing.Base}
		for _, tier := range e.Pricing.Tiers {
			// A tier above the context window is one the Messages client
			// cannot reach, such as a 1M-context beta price.
			if tier.MinInputTokens > e.Capabilities.ContextWindow {
				t.Fatalf(
					"%s has a tier the Messages client cannot reach",
					e.Model,
				)
			}
			rates = append(rates, tier.Rates)
		}
		for _, r := range rates {
			// Exact nanos make 1.25x an integer identity: 4w == 5i.
			if r.CacheWrite*4 != r.Input*5 {
				t.Fatalf(
					"%s cache write %s is not 1.25x input %s",
					e.Model,
					r.CacheWrite,
					r.Input,
				)
			}
			if r.CacheWrite1h == nil || *r.CacheWrite1h != r.Input*2 {
				t.Fatalf(
					"%s one-hour cache write %v is not 2x input %s",
					e.Model,
					r.CacheWrite1h,
					r.Input,
				)
			}
		}
	}
}

func TestMissingCacheRatesAreStatedAtInputRate(t *testing.T) {
	// gpt-5.5-pro publishes no cached-input rate. Dive recorded zero, which
	// meant free; the catalog states the input rate instead.
	e, ok := Find("openai", "gpt-5.5-pro")
	if !ok {
		t.Fatal("gpt-5.5-pro is missing")
	}
	base := e.Pricing.Base
	if base.CacheRead != base.Input || base.CacheWrite != base.Input {
		t.Fatalf("pro cache rates = %+v, want the input rate", base)
	}
	tier := e.Pricing.Tiers[0].Rates
	if tier.CacheRead != tier.Input || tier.CacheWrite != tier.Input {
		t.Fatalf("pro long-context cache rates = %+v", tier)
	}
}

func TestOpenAIReasoningModelPricesMatchPricingPage(t *testing.T) {
	// Standard-tier rows of https://developers.openai.com/api/docs/pricing
	// as of 2026-10-13; gpt-5.3-codex is in the Specialized models table.
	// A "-" cached-input cell is stated at the input rate.
	for _, tc := range []struct {
		model, input, cacheRead, output string
	}{
		{"gpt-5.3-codex", "1.75", "0.175", "14"},
	} {
		e, ok := Find("openai", tc.model)
		if !ok || e.Pricing == nil {
			t.Fatalf("%s has no price", tc.model)
		}
		want := llm.Rates{
			Input:      money.MustParseAmount(tc.input),
			Output:     money.MustParseAmount(tc.output),
			CacheRead:  money.MustParseAmount(tc.cacheRead),
			CacheWrite: money.MustParseAmount(tc.input),
		}
		if e.Pricing.Base != want || len(e.Pricing.Tiers) != 0 {
			t.Fatalf("%s pricing = %+v, want base %+v", tc.model, e.Pricing, want)
		}
	}
	if e, _ := Find("openai", "gpt-5-codex-mini"); e.Pricing != nil {
		t.Fatal("gpt-5-codex-mini is priced, but the pricing page lists no rate")
	}
}

func TestLongContextTierReplacesEveryRate(t *testing.T) {
	e, ok := Find("google", "gemini-3.1-pro-preview")
	if !ok {
		t.Fatal("gemini-3.1-pro-preview is missing")
	}
	usage := &llm.Usage{InputTokens: 200_001, OutputTokens: 1_000_000}
	cost, ok := e.Pricing.Estimate(usage)
	if !ok {
		t.Fatal("estimate was unavailable")
	}
	// 200,001 input tokens at $4/M plus 1M output tokens at $18/M.
	want := money.MustParseAmount("18.800004")
	if cost.Total != want {
		t.Fatalf("total = %s, want %s", cost.Total, want)
	}
}

func TestLookupIgnoresUndocumentedDestinations(t *testing.T) {
	cases := []struct {
		name, api, endpoint, model string
	}{
		{
			name:     "proxy endpoint",
			api:      "anthropic.messages",
			endpoint: "https://proxy.example.test/v1/messages",
			model:    "claude-sonnet-5",
		},
		{
			name:     "API the model lacks",
			api:      "openai.completions",
			endpoint: "https://api.openai.com/v1/chat/completions",
			model:    "gpt-6-astra",
		},
		{
			name:     "unknown model",
			api:      "anthropic.messages",
			endpoint: "https://api.anthropic.com/v1/messages",
			model:    "claude-opus-4-9",
		},
		{
			name:     "prefix of a known model",
			api:      "openai.responses",
			endpoint: "https://api.openai.com/v1/responses",
			model:    "gpt-5.7",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := Lookup(
				tc.api,
				tc.endpoint,
				tc.model,
			); ok {
				t.Fatal("lookup matched an undocumented destination")
			}
		})
	}
}

func TestLookupResolvesModelInEndpointTemplate(t *testing.T) {
	endpoint := "https://generativelanguage.googleapis.com/v1beta/models/" +
		"gemini-3.8-flash:generateContent"
	info, ok := Lookup(
		"google.generate_content",
		endpoint,
		"gemini-3.8-flash",
	)
	if !ok {
		t.Fatal("templated endpoint did not match")
	}
	if info.Evidence.Endpoint != endpoint {
		t.Fatalf("evidence endpoint = %q", info.Evidence.Endpoint)
	}
}

func TestBindScopesEntryToCallerEndpoint(t *testing.T) {
	e, ok := Find("anthropic", "claude-sonnet-5")
	if !ok {
		t.Fatal("claude-sonnet-5 is missing")
	}
	proxy := "https://proxy.example.test/v1/messages"
	info, err := e.Bind("anthropic.messages", proxy)
	if err != nil {
		t.Fatal(err)
	}
	if info.Evidence.Endpoint != proxy || info.Evidence.Model != e.Model {
		t.Fatalf("evidence = %+v", info.Evidence)
	}
	if _, err := e.Bind("openai.responses", proxy); err == nil {
		t.Fatal("bound an entry to an API that does not serve it")
	}
}

func TestToolSearchHoldsOnlyWhereToolsDefer(t *testing.T) {
	e, ok := Find("openai", "gpt-5.4")
	if !ok || e.Capabilities.Features[llm.FeatureToolSearch] != llm.SupportSupported {
		t.Fatal("gpt-5.4 should claim tool search")
	}
	for _, tc := range []struct {
		api, endpoint string
		want          llm.Support
	}{
		{"openai.responses", "https://api.openai.com/v1/responses", llm.SupportSupported},
		{"openai.completions", "https://api.openai.com/v1/chat/completions", llm.SupportUnsupported},
	} {
		info, ok := Lookup(tc.api, tc.endpoint, e.Model)
		if !ok || info.Capabilities.Features[llm.FeatureToolSearch] != tc.want {
			t.Fatalf("Lookup %s: %v %q", tc.api, ok, info.Capabilities.Features[llm.FeatureToolSearch])
		}
		bound, err := e.Bind(tc.api, "https://proxy.example.test")
		if err != nil || bound.Capabilities.Features[llm.FeatureToolSearch] != tc.want {
			t.Fatalf("Bind %s: %v %q", tc.api, err, bound.Capabilities.Features[llm.FeatureToolSearch])
		}
	}
	// Binding leaves the entry's own claim alone.
	if e.Capabilities.Features[llm.FeatureToolSearch] != llm.SupportSupported {
		t.Fatal("Bind changed the entry")
	}
	// Gemini runs its tool search on Interactions only.
	for _, tc := range []struct {
		api, endpoint string
		want          llm.Support
	}{
		{"google.interactions", "https://generativelanguage.googleapis.com/v1beta/interactions", llm.SupportSupported},
		{"google.generate_content", "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.8-flash:generateContent", llm.SupportUnsupported},
	} {
		info, ok := Lookup(tc.api, tc.endpoint, "gemini-3.8-flash")
		if !ok || info.Capabilities.Features[llm.FeatureToolSearch] != tc.want {
			t.Fatalf("Lookup %s: %v %q", tc.api, ok, info.Capabilities.Features[llm.FeatureToolSearch])
		}
	}
}

func TestEntriesAreIndependentCopies(t *testing.T) {
	e, _ := Find("anthropic", "claude-sonnet-5")
	e.APIs[0] = "changed"
	e.Capabilities.Features[llm.FeatureText] = llm.SupportUnsupported
	e.Capabilities.ReasoningEfforts[0] = "changed"
	e.Pricing.Base.Input = 0
	again, _ := Find("anthropic", "claude-sonnet-5")
	if again.APIs[0] != "anthropic.messages" {
		t.Fatal("APIs were shared with the catalog")
	}
	if again.Capabilities.Features[llm.FeatureText] != llm.SupportSupported {
		t.Fatal("features were shared with the catalog")
	}
	if again.Capabilities.ReasoningEfforts[0] == "changed" {
		t.Fatal("effort levels were shared with the catalog")
	}
	if again.Pricing.Base.Input == 0 {
		t.Fatal("pricing was shared with the catalog")
	}
}

func TestServesAcceptsDocumentedSnapshot(t *testing.T) {
	e, ok := Find("anthropic", "claude-haiku-4-5")
	if !ok {
		t.Fatal("claude-haiku-4-5 is missing")
	}
	if !e.Serves("claude-haiku-4-5") {
		t.Fatal("entry does not serve its own ID")
	}
	if !e.Serves("claude-haiku-4-5-20251001") {
		t.Fatal("entry does not serve its documented snapshot")
	}
	if e.Serves("claude-haiku-4-5-20260101") {
		t.Fatal("entry served an undocumented snapshot")
	}
}

func TestParseRejectsInvalidFiles(t *testing.T) {
	valid := `{"provider":"p","source":"https://example.test/models",` +
		`"default":"m","destinations":[{"api":"a",` +
		`"endpoint":"https://example.test/v1"}],"models":[%s]}`
	entry := `{"model":"m","apis":["a"],"qualified_at":"2026-09-27",` +
		`"capabilities":{%s}%s}`
	cases := []struct {
		name, data, want string
	}{
		{
			name: "unknown field",
			data: strings.Replace(
				fmt.Sprintf(valid, fmt.Sprintf(entry, "", "")),
				`"source"`,
				`"extra":1,"source"`,
				1,
			),
			want: "unknown field",
		},
		{
			name: "unknown feature",
			data: fmt.Sprintf(
				valid,
				fmt.Sprintf(
					entry,
					`"features":{"x":"supported"}`,
					"",
				),
			),
			want: "invalid capability",
		},
		{
			name: "free rate by omission",
			data: fmt.Sprintf(
				valid,
				fmt.Sprintf(
					entry,
					"",
					`,"pricing":{"currency":"USD","updated_at":"2026-09-27",`+
						`"base":{"input":1,"output":2,"cache_read":0.1}}`,
				),
			),
			want: "explicit cache_write",
		},
		{
			name: "undocumented API",
			data: fmt.Sprintf(
				valid,
				strings.Replace(
					fmt.Sprintf(
						entry,
						"",
						"",
					),
					`["a"]`,
					`["b"]`,
					1,
				),
			),
			want: "undocumented API",
		},
		{
			name: "missing default",
			data: strings.Replace(
				fmt.Sprintf(
					valid,
					fmt.Sprintf(
						entry,
						"",
						"",
					),
				),
				`"default":"m"`,
				`"default":"n"`,
				1,
			),
			want: "default",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parse([]byte(tc.data))
			if err == nil || !strings.Contains(
				err.Error(),
				tc.want,
			) {
				t.Fatalf(
					"error = %v, want %q",
					err,
					tc.want,
				)
			}
		})
	}
}

func TestSummaryFactsStayAtQualifiedDestinations(t *testing.T) {
	for _, test := range []struct {
		api, endpoint, model string
		want                 llm.Support
	}{
		{"openai.responses", "https://api.openai.com/v1/responses", "gpt-6-astra", llm.SupportSupported},
		{"openai.responses", "https://proxy.test/responses", "gpt-6-astra", llm.SupportUnknown},
		{"openai.responses", "https://api.openai.com/v1/responses", "gpt-6-luna", llm.SupportUnknown},
		{"google.generate_content", "https://generativelanguage.googleapis.com/v1beta/models/gemini-3.8-flash:generateContent", "gemini-3.8-flash", llm.SupportSupported},
		{"google.generate_content", "https://proxy.test/v1beta/models/gemini-3.8-flash:generateContent", "gemini-3.8-flash", llm.SupportUnknown},
		{"anthropic.messages", "https://api.anthropic.com/v1/messages", "claude-opus-4-6", llm.SupportSupported},
	} {
		info, _ := Lookup(test.api, test.endpoint, test.model)
		if got := info.Capabilities.Features[llm.FeatureReasoningSummary]; got != test.want {
			t.Fatalf("%s %s %s = %s, want %s", test.api, test.endpoint, test.model, got, test.want)
		}
	}
}
