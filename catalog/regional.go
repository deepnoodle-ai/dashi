package catalog

import (
	"net/url"
	"strings"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/money"
)

// defaultRegion is Vertex AI's name for its endpoint without a region.
const defaultRegion = "global"

// PricingIn returns the list-price sheet for calls to the provider's endpoint
// in region: "us" for responses.USEndpoint and grok.USEndpoint, or the
// Location of a Vertex AI client. An empty region or "global" means the
// default endpoint and returns Pricing.
//
// A regional sheet is Pricing with the provider's surcharge, which may be
// zero, on every token rate. Provider tool prices stay the same, since no
// provider adds the surcharge to those. False means the catalog knows no price
// for the model in a region; the default price may then be too low. The catalog
// has regional prices for OpenAI, xAI, and Mistral models and for Gemini on
// Vertex AI. These providers use one surcharge for all their regions, so
// PricingIn does not check that the provider has an endpoint in region or
// serves the model there.
func (e Entry) PricingIn(region string) (llm.Pricing, bool) {
	if e.Pricing == nil {
		return llm.Pricing{}, false
	}
	if region == "" || region == defaultRegion {
		return e.Pricing.Clone(), true
	}
	if e.regionalSurcharge == nil {
		return llm.Pricing{}, false
	}
	return e.regionalSurcharge.addTo(*e.Pricing), true
}

// endpointRegion returns the region whose prices apply at endpoint: a regional
// host of OpenAI, xAI, Mistral, or Vertex AI names it. It returns "" for a
// provider's default endpoint, a proxy, and any other host.
func endpointRegion(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	for _, around := range []struct{ prefix, suffix string }{
		{"", ".api.openai.com"},
		{"", ".api.grok.com"},
		{"api.", ".mistral.ai"},
		{"", "-aiplatform.googleapis.com"},
		// Vertex AI's multi-regions, "us" and "eu".
		{"aiplatform.", ".rep.googleapis.com"},
	} {
		rest, ok := strings.CutPrefix(host, around.prefix)
		if !ok {
			continue
		}
		if region, ok := strings.CutSuffix(rest, around.suffix); ok {
			return region
		}
	}
	return ""
}

// surcharge is what a provider adds to a model's token rates at its regional
// endpoints, and the page that states it.
type surcharge struct {
	percent   int
	reference string
}

// addTo returns pricing with the surcharge on every token rate. Each rate
// rounds up to the nano, so an application's own rate is never understated;
// catalog rates need no rounding.
func (s surcharge) addTo(pricing llm.Pricing) llm.Pricing {
	pricing = pricing.Clone()
	pricing.Reference = s.reference
	s.raise(&pricing.Base)
	for i := range pricing.Tiers {
		s.raise(&pricing.Tiers[i].Rates)
	}
	for modality, rates := range pricing.Modality {
		s.raise(&rates)
		pricing.Modality[modality] = rates
	}
	return pricing
}

func (s surcharge) raise(rates *llm.Rates) {
	for _, rate := range []*money.Amount{
		&rates.Input,
		&rates.Output,
		&rates.CacheRead,
		&rates.CacheWrite,
		rates.CacheWrite1h,
		rates.CacheWrite12h,
	} {
		if rate != nil {
			extra := (rate.Nanos()*int64(s.percent) + 99) / 100
			*rate = money.AmountFromNanos(rate.Nanos() + extra)
		}
	}
}
