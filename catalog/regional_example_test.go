package catalog_test

import (
	"fmt"

	"github.com/deepnoodle-ai/dashi/catalog"
	"github.com/deepnoodle-ai/dashi/llm"
)

// The same call costs more at a regional endpoint for a model with a regional
// surcharge, and the same for a model without one. Region is the Location of
// a Vertex AI client, or "us" for OpenAI's and xAI's U.S. endpoints.
func ExampleEntry_PricingIn() {
	usage := &llm.Usage{
		InputTokens:          20_000,
		CacheReadInputTokens: 100_000,
		OutputTokens:         2_000,
	}
	for _, m := range []struct{ provider, model string }{
		{"google", "gemini-helium"},
		{"openai", "gpt-6.2-sol"},
		{"openai", "gpt-5.2"},
		{"grok", "grok-4.5"},
	} {
		entry, _ := catalog.Find(m.provider, m.model)
		for _, region := range []string{"global", "us"} {
			pricing, ok := entry.PricingIn(region)
			if !ok {
				fmt.Printf("%s %s: no price\n", m.model, region)
				continue
			}
			cost, _ := pricing.Estimate(usage)
			fmt.Printf("%s %s: $%s\n", m.model, region, cost.Total)
		}
	}
	// Output:
	// gemini-helium global: $0.0525
	// gemini-helium us: $0.05775
	// gpt-6.2-sol global: $0.07
	// gpt-6.2-sol us: $0.077
	// gpt-5.2 global: $0.0805
	// gpt-5.2 us: $0.0805
	// grok-4.5 global: $0.082
	// grok-4.5 us: no price
}
