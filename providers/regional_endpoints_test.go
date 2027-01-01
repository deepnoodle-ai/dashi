package providers_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/money"
	"github.com/deepnoodle-ai/dashi/providers/grok"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
)

// regionalCase is one provider with a U.S. endpoint.
type regionalCase struct {
	name, usEndpoint, keyVariable, model string
	// globalInput and regionalInput are the model's input rates.
	globalInput, regionalInput string
	// unlisted is a catalog model the provider does not serve in the U.S.
	unlisted string
	// newClient returns a client for endpoint; empty is the default one.
	newClient func(endpoint string, custom *http.Client) (llm.Client, error)
}

type regionalTransport func(*http.Request) (*http.Response, error)

func (f regionalTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func regionalCases() []regionalCase {
	return []regionalCase{
		{
			name: "openai", usEndpoint: responses.USEndpoint, keyVariable: "OPENAI_API_KEY",
			model: "gpt-6-luna", globalInput: "0.1", regionalInput: "0.11",
			unlisted: "gpt-6-cyber",
			newClient: func(endpoint string, custom *http.Client) (llm.Client, error) {
				return responses.New(responses.Config{Endpoint: endpoint, Client: custom, Retries: noRetries})
			},
		},
		{
			name: "grok", usEndpoint: grok.USEndpoint, keyVariable: "XAI_API_KEY",
			model: "grok-4.7", globalInput: "2", regionalInput: "2.2",
			unlisted: "grok-4.5",
			newClient: func(endpoint string, custom *http.Client) (llm.Client, error) {
				return grok.New(grok.Config{Endpoint: endpoint, Client: custom, Retries: noRetries})
			},
		},
	}
}

func TestUSEndpointNeedsOnlyTheEndpoint(t *testing.T) {
	for _, tc := range regionalCases() {
		t.Run(tc.name, func(t *testing.T) {
			for _, v := range keyVariables {
				t.Setenv(v, "")
			}
			client, err := tc.newClient(tc.usEndpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			if client.Provider() != tc.name {
				t.Fatalf("provider = %q", client.Provider())
			}
			input := llm.Input{
				Model:    tc.model,
				Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
			}
			request, err := client.Prepare(t.Context(), input)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.Send(t.Context(), llm.Call{Request: request}); !errors.Is(err, llm.ErrNoAPIKey) {
				t.Fatalf("send without a key: %v", err)
			}

			t.Setenv(tc.keyVariable, "secret")
			var sent *http.Request
			client, err = tc.newClient(tc.usEndpoint, &http.Client{Transport: regionalTransport(func(r *http.Request) (*http.Response, error) {
				sent = r
				return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
			})})
			if err != nil {
				t.Fatal(err)
			}
			request, err = client.Prepare(t.Context(), input)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = client.Send(t.Context(), llm.Call{Request: request})
			if sent == nil || sent.URL.String() != tc.usEndpoint ||
				sent.Header.Get("Authorization") != "Bearer secret" {
				t.Fatalf("sent = %+v", sent)
			}
		})
	}
}

// A request to the U.S. endpoint is the one the default endpoint gets, and
// only the price differs. The prepared request carries that price, so budgets
// and Spend use it.
func TestUSEndpointChangesOnlyThePrice(t *testing.T) {
	for _, tc := range regionalCases() {
		t.Run(tc.name, func(t *testing.T) {
			prepare := func(endpoint string, input llm.Input) llm.Request {
				t.Helper()
				client, err := tc.newClient(endpoint, nil)
				if err != nil {
					t.Fatal(err)
				}
				request, err := client.Prepare(t.Context(), input)
				if err != nil {
					t.Fatal(err)
				}
				return request
			}
			input := llm.Input{
				Model:    tc.model,
				System:   "Be brief.",
				Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
				Settings: llm.Settings{
					Reasoning:        &llm.ReasoningSettings{Effort: "high"},
					ReasoningSummary: new(true),
					PromptCache:      llm.PromptCache{Key: "k", TTL: 12 * time.Hour},
				},
			}
			inputs := map[string]llm.Input{"settings": input}
			if tc.name == "openai" {
				schema := input
				schema.OutputSchema = json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"],"additionalProperties":false}`)
				inputs["output schema"] = schema
			}
			for name, in := range inputs {
				global, us := prepare("", in), prepare(tc.usEndpoint, in)
				if !bytes.Equal(global.Body(), us.Body()) {
					t.Fatalf("%s: U.S. body = %s\nwant %s", name, us.Body(), global.Body())
				}
				for _, want := range []struct {
					request llm.Request
					rate    string
				}{{global, tc.globalInput}, {us, tc.regionalInput}} {
					pricing := want.request.Snapshot().ModelInfo.Pricing
					if pricing.Base.Input != money.MustParseAmount(want.rate) {
						t.Fatalf("%s: input rate = %s, want %s", name, pricing.Base.Input, want.rate)
					}
				}
			}
			client, err := tc.newClient(tc.usEndpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := client.ModelInfo(tc.unlisted); ok {
				t.Fatalf("catalog facts for %s, which is not served in the U.S.", tc.unlisted)
			}
		})
	}
}
