package gemini

import (
	"testing"

	"github.com/deepnoodle-ai/dashi/catalog"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/money"
)

// An application prices a Vertex AI call by its location, either with
// PricingIn or by binding the catalog entry to the client's endpoint. Both
// must agree for every form of Vertex host.
func TestVertexLocationPrices(t *testing.T) {
	const model = "gemini-helium"
	entry, ok := catalog.Find("google", model)
	if !ok {
		t.Fatalf("%s is missing", model)
	}
	for location, want := range map[string]string{
		"global": "1.5", "us": "1.65", "eu": "1.65", "us-central1": "1.65",
	} {
		t.Run(location, func(t *testing.T) {
			pricing, ok := entry.PricingIn(location)
			if !ok || pricing.Base.Input != money.MustParseAmount(want) {
				t.Fatalf("input rate = %s, want %s", pricing.Base.Input, want)
			}
			info, err := entry.Bind(API, "https://"+vertexHost(location)+
				"/v1/projects/proj/locations/"+location+"/publishers/google/models/"+model+":generateContent")
			if err != nil {
				t.Fatal(err)
			}
			client, err := New(Config{
				Vertex: true, Project: "proj", Location: location,
				Models: map[string]llm.ModelInfo{model: info},
			})
			if err != nil {
				t.Fatal(err)
			}
			bound, ok := client.ModelInfo(model)
			if !ok || bound.Pricing.Base.Input != money.MustParseAmount(want) {
				t.Fatalf("bound price = %+v, want input rate %s", bound.Pricing, want)
			}
		})
	}
}
