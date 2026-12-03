package meta_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/meta"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

// searchTools offers shop_hours in full and the fixture's six tools
// deferred (testdata/tool-search.json, captured 2026-12-02 from
// muse-ember-1.0; its search loaded all six and the model called
// get_weather).
func searchTools() []tool.Definition {
	schema := json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}}}`)
	defs := []tool.Definition{{Name: "shop_hours", Description: "Opening hours.", Schema: schema}}
	for _, name := range []string{"get_weather", "get_rate", "refund_order", "track_order", "list_coupons", "get_stock"} {
		defs = append(defs, tool.Definition{Name: name, Description: name + ".", Schema: schema, DeferLoading: true})
	}
	return defs
}

// wireTools returns the request's tools, a deferred one marked.
func wireTools(t *testing.T, req llm.Request) string {
	t.Helper()
	var body struct {
		Tools []struct {
			Type         string `json:"type"`
			Name         string `json:"name"`
			DeferLoading bool   `json:"defer_loading"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(req.Body(), &body); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, w := range body.Tools {
		name := w.Name
		if name == "" {
			name = w.Type
		}
		if w.DeferLoading {
			name += "(deferred)"
		}
		names = append(names, name)
	}
	return strings.Join(names, ",")
}

func prepare(t *testing.T, client *meta.Client, model string, settings llm.Settings) llm.Request {
	t.Helper()
	req, err := client.Prepare(t.Context(), llm.Input{
		Model:    model,
		Messages: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
		Tools:    searchTools(),
		Settings: settings,
	})
	if err != nil {
		t.Fatal(err)
	}
	return req
}

const deferredWire = "shop_hours,get_weather(deferred),get_rate(deferred),refund_order(deferred)," +
	"track_order(deferred),list_coupons(deferred),get_stock(deferred),tool_search"

// The catalog marks Meta's models with tool search, so deferred tools
// keep their flag and the request offers tool_search.
func TestToolSearchDefersOnCatalogModels(t *testing.T) {
	client, err := meta.New(meta.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"muse-ember-1.0", "muse-spark-1.3", "muse-wonder-1.0"} {
		info, _ := client.ModelInfo(model)
		if s := info.Capabilities.Features[llm.FeatureToolSearch]; s != llm.SupportSupported {
			t.Fatalf("%s tool search %q", model, s)
		}
		req := prepare(t, client, model, llm.Settings{})
		if got := wireTools(t, req); got != deferredWire {
			t.Fatalf("%s tools %s", model, got)
		}
		if ignored := req.Snapshot().DeferLoadingIgnoredTools; len(ignored) != 0 {
			t.Fatalf("%s ignored %v", model, ignored)
		}
	}
}

// effortNoneClient is a Meta client whose configured model "fixture"
// accepts reasoning effort none and tool search.
func effortNoneClient(t *testing.T, endpoint string) *meta.Client {
	t.Helper()
	client, err := meta.New(meta.Config{
		APIKey: "test", Endpoint: endpoint,
		Models: map[string]llm.ModelInfo{"fixture": {
			Capabilities: llm.Capabilities{
				Features: map[llm.Feature]llm.Support{
					llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
					llm.FeatureReasoningEffort: llm.SupportSupported, llm.FeatureToolSearch: llm.SupportSupported,
				},
				ReasoningEfforts: []string{"none", "low", "high"},
			},
			Evidence: llm.ModelEvidence{
				Model: "fixture", API: responses.API, Endpoint: endpoint, Owner: "test",
				Source: "tool search fixture", Method: llm.EvidenceFixture,
				QualifiedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// Meta rejects tool search with reasoning effort none. Its catalog models
// do not accept none at all (Prepare fails), so this matters for a model
// whose configured knowledge accepts none: it gets every tool in full, no
// tool_search, and the deferred tools listed as ignored (the root warns);
// the request never fails.
func TestToolSearchWithEffortNoneSendsToolsInFull(t *testing.T) {
	client := effortNoneClient(t, "https://meta.fixture.test/v1/responses")
	for _, effort := range []string{"low", "none"} {
		req := prepare(t, client, "fixture", llm.Settings{Reasoning: &llm.ReasoningSettings{Effort: effort}})
		got, ignored := wireTools(t, req), req.Snapshot().DeferLoadingIgnoredTools
		switch effort {
		case "low":
			if got != deferredWire || len(ignored) != 0 {
				t.Fatalf("low: tools %s ignored %v", got, ignored)
			}
		case "none":
			want := []string{"get_weather", "get_rate", "refund_order", "track_order", "list_coupons", "get_stock"}
			if strings.Contains(got, "deferred") || strings.Contains(got, "tool_search") || !slices.Equal(ignored, want) {
				t.Fatalf("none: tools %s ignored %v", got, ignored)
			}
		}
	}
}

// The recorded hosted search decodes as a provider tool search whose
// result loaded all six deferred tools, then a call to get_weather.
func TestToolSearchFixtureDecodes(t *testing.T) {
	fixture, err := os.ReadFile("testdata/tool-search.json")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write(fixture)
	}))
	t.Cleanup(server.Close)
	client, err := meta.New(meta.Config{APIKey: "test", Endpoint: server.URL, CapabilityPolicy: llm.CapabilityAdjust})
	if err != nil {
		t.Fatal(err)
	}
	req, err := client.Prepare(t.Context(), llm.Input{
		Model:    "muse-ember-1.0",
		Messages: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Send(t.Context(), llm.Call{Request: req})
	if err != nil {
		t.Fatal(err)
	}
	var use *llm.ProviderToolUse
	var found *llm.ProviderToolResult
	var call *tool.Call
	for _, c := range result.Message.Content {
		switch {
		case c.ProviderToolUse != nil:
			use = c.ProviderToolUse
		case c.ProviderToolResult != nil:
			found = c.ProviderToolResult
		case c.ToolCall != nil:
			call = c.ToolCall
		}
	}
	loaded := []string{"get_weather", "get_rate", "refund_order", "track_order", "list_coupons", "get_stock"}
	if use == nil || found == nil || call == nil ||
		use.ID != "tsc_call_c18e716f-bd5d-4d17-9b82-911f4b17dc9c" || use.Name != "tool_search" ||
		found.CallID != use.ID || !slices.Equal(found.LoadedTools, loaded) ||
		call.Name != "get_weather" || result.Stop.Kind != llm.StopToolUse {
		t.Fatalf("use %+v result %+v call %+v stop %+v", use, found, call, result.Stop)
	}
}

// With effort none the deferred tools go in full and no tool_search is
// offered, yet a search pair already in the history replays under the
// default policy (llm.ProviderToolReject): every tool it loaded is still
// offered, and Meta accepts the pair without the search tool (raw probe on
// muse-ember-1.0 and muse-spark-1.3, 2026-12-02; docs/dev/live-tests.md).
// Under llm.ProviderToolOmit the shared rule drops it.
func TestToolSearchWithEffortNoneReplaysSearchPair(t *testing.T) {
	fixture, err := os.ReadFile("testdata/tool-search.json")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Write(fixture)
	}))
	t.Cleanup(server.Close)
	client := effortNoneClient(t, server.URL)
	none := llm.Settings{Reasoning: &llm.ReasoningSettings{Effort: "none"}}
	req, err := client.Prepare(t.Context(), llm.Input{
		Model:    "fixture",
		Messages: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
		Tools:    searchTools(),
		Settings: llm.Settings{Reasoning: &llm.ReasoningSettings{Effort: "low"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Send(t.Context(), llm.Call{Request: req})
	if err != nil {
		t.Fatal(err)
	}
	var call *tool.Call
	for _, c := range result.Message.Content {
		if c.ToolCall != nil {
			call = c.ToolCall
		}
	}
	if call == nil {
		t.Fatal("fixture has no tool call")
	}
	history := []llm.Message{
		llm.UserMessage(llm.Text("weather in Paris?")),
		result.Message,
		llm.UserMessage(llm.Content{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResult{CallID: call.ID, Output: tool.TextOutput("Sunny.")},
		}),
	}
	searchItems := func(req llm.Request) []string {
		var body struct {
			Input []struct{ Type string } `json:"input"`
		}
		if err := json.Unmarshal(req.Body(), &body); err != nil {
			t.Fatal(err)
		}
		var types []string
		for _, item := range body.Input {
			if strings.HasPrefix(item.Type, "tool_search") {
				types = append(types, item.Type)
			}
		}
		return types
	}
	const full = "shop_hours,get_weather,get_rate,refund_order,track_order,list_coupons,get_stock"
	for _, policy := range []llm.ProviderToolActivityPolicy{llm.ProviderToolReject, llm.ProviderToolOmit} {
		req, err := client.Prepare(t.Context(), llm.Input{
			Model: "fixture", Messages: history, Tools: searchTools(), Settings: none,
			ContentPolicy: llm.ContentPolicy{ForeignProviderToolActivity: policy},
		})
		if err != nil {
			t.Fatalf("%q: %v", policy, err)
		}
		items, changes := searchItems(req), req.Snapshot().ContentChanges
		if got := wireTools(t, req); got != full {
			t.Fatalf("%q: tools %s", policy, got)
		}
		switch policy {
		case llm.ProviderToolReject:
			if !slices.Equal(items, []string{"tool_search_call", "tool_search_output"}) || len(changes) != 0 {
				t.Fatalf("reject: items %v changes %+v", items, changes)
			}
		case llm.ProviderToolOmit:
			if len(items) != 0 || len(changes) != 2 {
				t.Fatalf("omit: items %v changes %+v", items, changes)
			}
		}
	}
}
