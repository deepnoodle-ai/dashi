package responses

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// The namespace fixture (testdata/tool-search-namespace.json, a raw
// gpt-6-luna response captured 2026-12-02) searched namespace "weather",
// loaded get_weather and get_forecast, and called get_weather with
// namespace "weather".
var namespaceGroups = []struct {
	name, description string
	tools             []string
}{
	{"weather", "Weather forecasts and conditions for cities.", []string{"get_weather", "get_forecast", "get_uv_index"}},
	{"orders", "", []string{"get_order", "refund_order"}},
}

// namespaceTools returns shop_hours (not deferred) and the deferred,
// namespaced tools of namespaceGroups.
func namespaceTools() []tool.Definition {
	schema := json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}}}`)
	defs := []tool.Definition{{Name: "shop_hours", Description: "Opening hours.", Schema: schema}}
	for _, g := range namespaceGroups {
		for _, name := range g.tools {
			defs = append(defs, tool.Definition{
				Name: name, Description: "Returns the " + strings.ReplaceAll(name, "_", " ") + ".", Schema: schema,
				DeferLoading: true, Namespace: tool.Namespace{Name: g.name, Description: g.description},
			})
		}
	}
	return defs
}

type wireNamespace struct {
	Type        string     `json:"type"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Tools       []wireTool `json:"tools"`
	Defer       bool       `json:"defer_loading"`
}

func prepareNamespaces(t *testing.T, input llm.Input) (llm.Request, []wireNamespace, []json.RawMessage) {
	t.Helper()
	req, _, items := prepareSearch(t, searchClient(t, llm.SupportSupported, llm.CapabilityAdjust), input)
	var body struct {
		Tools []wireNamespace `json:"tools"`
	}
	if err := json.Unmarshal(req.Body(), &body); err != nil {
		t.Fatal(err)
	}
	return req, body.Tools, items
}

func namespaceShape(tools []wireNamespace) string {
	var parts []string
	for _, ns := range tools {
		if ns.Type != "namespace" {
			parts = append(parts, wireNames([]wireTool{{Type: ns.Type, Name: ns.Name, DeferLoading: ns.Defer}}))
			continue
		}
		parts = append(parts, ns.Name+"["+wireNames(ns.Tools)+"]")
	}
	return strings.Join(parts, " ")
}

func TestNamespacesGroupDeferredTools(t *testing.T) {
	_, tools, _ := prepareNamespaces(t, llm.Input{Tools: namespaceTools()})
	want := "shop_hours weather[get_weather(deferred),get_forecast(deferred),get_uv_index(deferred)] " +
		"orders[get_order(deferred),refund_order(deferred)] tool_search"
	if got := namespaceShape(tools); got != want {
		t.Fatalf("tools %s, want %s", got, want)
	}
	if tools[1].Description != namespaceGroups[0].description {
		t.Fatalf("description %q", tools[1].Description)
	}
	// A direct caller gets the automatic description for an empty one.
	if got := tools[2].Description; got != "get_order: Returns the get order; refund_order: Returns the refund order." {
		t.Fatalf("automatic description %q", got)
	}

	// A tool that is not deferred goes flat even with a namespace, and
	// a deferred tool without one goes flat and deferred.
	defs := namespaceTools()
	defs[0].Namespace = tool.Namespace{Name: "weather"}
	defs[3].Namespace = tool.Namespace{}
	_, tools, _ = prepareNamespaces(t, llm.Input{Tools: defs})
	want = "shop_hours weather[get_weather(deferred),get_forecast(deferred)] get_uv_index(deferred) " +
		"orders[get_order(deferred),refund_order(deferred)] tool_search"
	if got := namespaceShape(tools); got != want {
		t.Fatalf("mixed: tools %s, want %s", got, want)
	}

	// Forced tool choice: the runner clears every flag, so nothing groups.
	defs = namespaceTools()
	for i := range defs {
		defs[i].DeferLoading = false
	}
	_, tools, _ = prepareNamespaces(t, llm.Input{Tools: defs, Settings: llm.Settings{ToolChoice: &llm.ToolChoice{Mode: llm.ToolChoiceAny}}})
	if got := namespaceShape(tools); strings.Contains(got, "[") || strings.Contains(got, "tool_search") {
		t.Fatalf("forced choice: tools %s", got)
	}
}

// namespaceHistory is the recorded namespaced search turn with its call
// answered.
func namespaceHistory(t *testing.T) []llm.Message {
	t.Helper()
	raw, err := os.ReadFile("testdata/tool-search-namespace.json")
	if err != nil {
		t.Fatal(err)
	}
	client := searchClient(t, llm.SupportSupported, llm.CapabilityAdjust)
	result, err := codec{origin: client.client.Origin("fixture")}.decode(raw, llm.ModelRef{Provider: "openai", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	var call *tool.Call
	for _, c := range result.Message.Content {
		if c.ToolCall != nil {
			call = c.ToolCall
		}
		if r := c.ProviderToolResult; r != nil && !slices.Equal(r.LoadedTools, []string{"get_weather", "get_forecast"}) {
			t.Fatalf("loaded %v", r.LoadedTools)
		}
	}
	if call == nil || call.Name != "get_weather" {
		t.Fatalf("call %+v", call)
	}
	return []llm.Message{
		llm.UserMessage(llm.Text("What is the weather in Paris? Use a tool.")),
		result.Message,
		llm.UserMessage(llm.Content{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResult{CallID: call.ID, Output: tool.TextOutput("Sunny.")},
		}),
	}
}

func itemField(t *testing.T, items []json.RawMessage, typ, field string) []string {
	t.Helper()
	var out []string
	for _, item := range items {
		var v map[string]any
		_ = json.Unmarshal(item, &v)
		if v["type"] == typ {
			s, _ := v[field].(string)
			out = append(out, s)
		}
	}
	return out
}

func TestNamespaceReplay(t *testing.T) {
	omit := llm.ContentPolicy{ForeignProviderToolActivity: llm.ProviderToolOmit}
	history := namespaceHistory(t)
	loaded := []string{"get_weather", "get_forecast"}

	// Same namespaces: the search items replay, the loaded tools stay
	// deferred inside their namespace, and the call keeps its namespace.
	req, tools, items := prepareNamespaces(t, llm.Input{
		Messages: history, Tools: namespaceTools(), OfferedLoadedTools: loaded, ContentPolicy: omit,
	})
	if n := len(req.Snapshot().ContentChanges); n != 0 || len(itemField(t, items, "tool_search_output", "type")) != 1 {
		t.Fatalf("changes %d items %d", n, len(items))
	}
	if got := itemField(t, items, "function_call", "namespace"); !slices.Equal(got, []string{"weather"}) {
		t.Fatalf("call namespace %v", got)
	}
	if got := namespaceShape(tools); !strings.HasPrefix(got, "shop_hours weather[get_weather(deferred),") {
		t.Fatalf("tools %s", got)
	}

	// Renamed group: the pair drops, and the loaded tools go in full,
	// inside the new namespace after its deferred tools, in load order,
	// except get_weather, which the history calls: it stays deferred.
	renamed := namespaceTools()
	for i := range renamed {
		if renamed[i].Namespace.Name == "weather" {
			renamed[i].Namespace.Name = "forecasts"
		}
	}
	req, tools, items = prepareNamespaces(t, llm.Input{
		Messages: history, Tools: renamed, OfferedLoadedTools: loaded, ContentPolicy: omit,
	})
	if n := len(req.Snapshot().ContentChanges); n != 2 || len(itemField(t, items, "tool_search_output", "type")) != 0 {
		t.Fatalf("renamed: changes %d items %s", n, items)
	}
	if got, want := namespaceShape(tools),
		"shop_hours forecasts[get_weather(deferred),get_uv_index(deferred),get_forecast] orders[get_order(deferred),refund_order(deferred)] tool_search"; got != want {
		t.Fatalf("renamed: tools %s, want %s", got, want)
	}
}

// A call Dashi builds (no replay data, as after handoff) names the
// namespace its tool is sent in; a tool outside any namespace gets none.
func TestBuiltCallNamesItsNamespace(t *testing.T) {
	call := func(id, name string) llm.Message {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.Content{{
			Kind: llm.ContentToolCall, ToolCall: &tool.Call{ID: id, Name: name, Args: json.RawMessage(`{}`)},
		}}}
	}
	result := func(id string) llm.Message {
		return llm.UserMessage(llm.Content{
			Kind: llm.ContentToolResult, ToolResult: &llm.ToolResult{CallID: id, Output: tool.TextOutput("ok")},
		})
	}
	history := []llm.Message{
		llm.UserMessage(llm.Text("hi")),
		call("call_1", "get_weather"), result("call_1"),
		call("call_2", "shop_hours"), result("call_2"),
	}
	_, _, items := prepareNamespaces(t, llm.Input{
		Messages: history, Tools: namespaceTools(), OfferedLoadedTools: []string{"get_weather"},
	})
	if got := itemField(t, items, "function_call", "namespace"); !slices.Equal(got, []string{"weather", ""}) {
		t.Fatalf("namespaces %q", got)
	}
}

// A built call to a flat deferred tool names the tool as its namespace,
// as OpenAI's own call does (testdata/tool-search.json), whether the tool
// is still deferred or loaded and sent in full; a tool never deferred gets
// none. Meta's own calls carry no namespace, so Meta's built calls get none.
func TestBuiltCallToFlatDeferredTool(t *testing.T) {
	call := func(id, name string) llm.Message {
		return llm.Message{Role: llm.RoleAssistant, Content: []llm.Content{{
			Kind: llm.ContentToolCall, ToolCall: &tool.Call{ID: id, Name: name, Args: json.RawMessage(`{}`)},
		}}}
	}
	result := func(id string) llm.Message {
		return llm.UserMessage(llm.Content{
			Kind: llm.ContentToolResult, ToolResult: &llm.ToolResult{CallID: id, Output: tool.TextOutput("ok")},
		})
	}
	input := llm.Input{
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("hi")),
			call("call_1", "get_weather"), result("call_1"),
			call("call_2", "get_rate"), result("call_2"),
			call("call_3", "shop_hours"), result("call_3"),
		},
		Tools:              searchTools(searchFixture...),
		OfferedLoadedTools: []string{"get_weather"},
	}
	for _, tt := range []struct {
		provider string
		want     []string
	}{
		{"openai", []string{"get_weather", "get_rate", ""}},
		{"meta", []string{"", "", ""}},
	} {
		client := providerSearchClient(t, tt.provider, llm.SupportSupported, llm.CapabilityAdjust)
		_, tools, items := prepareSearch(t, client, input)
		if got := itemField(t, items, "function_call", "namespace"); !slices.Equal(got, tt.want) {
			t.Fatalf("%s: namespaces %q, want %q (tools %s)", tt.provider, got, tt.want, wireNames(tools))
		}
	}
}

// Namespaces go only to OpenAI until a live namespace call passes on Meta,
// which shares this adapter: a Meta request sends the same tools flat.
func TestNamespacesOnlyForOpenAI(t *testing.T) {
	client := providerSearchClient(t, "meta", llm.SupportSupported, llm.CapabilityAdjust)
	req, _, _ := prepareSearch(t, client, llm.Input{Tools: namespaceTools()})
	var body struct {
		Tools []wireNamespace `json:"tools"`
	}
	if err := json.Unmarshal(req.Body(), &body); err != nil {
		t.Fatal(err)
	}
	want := "shop_hours get_weather(deferred) get_forecast(deferred) get_uv_index(deferred) " +
		"get_order(deferred) refund_order(deferred) tool_search"
	if got := namespaceShape(body.Tools); got != want {
		t.Fatalf("tools %s, want %s", got, want)
	}
	if strings.Contains(string(req.Body()), `"namespace"`) {
		t.Fatalf("Meta body names a namespace: %s", req.Body())
	}
}
