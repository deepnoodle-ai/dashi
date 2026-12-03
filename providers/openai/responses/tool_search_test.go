package responses

import (
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// searchFixture names the deferred tools of the recorded fixture
// (testdata/tool-search.json, captured 2026-12-02 from gpt-6-luna). Its
// search loaded get_weather, which the model then called.
var searchFixture = []string{"get_weather", "get_rate", "refund_order", "track_order", "list_coupons", "get_stock"}

const fixtureSearchCall = "tsc_03480815957c2514016b10a2a0646887d29583151d998711bf"

func searchTools(deferred ...string) []tool.Definition {
	schema := json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}}}`)
	defs := []tool.Definition{{Name: "shop_hours", Description: "Opening hours.", Schema: schema}}
	for _, name := range searchFixture {
		defs = append(defs, tool.Definition{
			Name: name, Description: name + ".", Schema: schema,
			DeferLoading: slices.Contains(deferred, name),
		})
	}
	return defs
}

// searchClient is a Responses client for a fixture endpoint whose model
// "fixture" has the given tool search support ("" leaves it unknown).
func searchClient(t *testing.T, support llm.Support, policy llm.CapabilityPolicy) *Client {
	t.Helper()
	return providerSearchClient(t, "openai", support, policy)
}

// providerSearchClient is searchClient for another provider that shares
// this adapter, such as "meta".
func providerSearchClient(t *testing.T, provider string, support llm.Support, policy llm.CapabilityPolicy) *Client {
	t.Helper()
	const endpoint = "https://fixture.test/v1/responses"
	features := map[llm.Feature]llm.Support{
		llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
		llm.FeatureMaxTokens: llm.SupportSupported, llm.FeatureToolChoice: llm.SupportSupported,
		llm.ProviderToolFeature("web_search"): llm.SupportSupported,
	}
	if support != "" {
		features[llm.FeatureToolSearch] = support
	}
	client, err := New(Config{
		Provider: provider, APIKey: "test", Endpoint: endpoint, CapabilityPolicy: policy,
		Models: map[string]llm.ModelInfo{"fixture": {
			Capabilities: llm.Capabilities{Features: features},
			Evidence: llm.ModelEvidence{
				Model: "fixture", API: API, Endpoint: endpoint, Owner: "test",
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

type wireTool struct {
	Type         string `json:"type"`
	Name         string `json:"name"`
	DeferLoading bool   `json:"defer_loading"`
}

func prepareSearch(t *testing.T, client *Client, input llm.Input) (llm.Request, []wireTool, []json.RawMessage) {
	t.Helper()
	if input.Model == "" {
		input.Model = "fixture"
	}
	if len(input.Messages) == 0 {
		input.Messages = []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))}
	}
	req, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Tools []wireTool        `json:"tools"`
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(req.Body(), &body); err != nil {
		t.Fatal(err)
	}
	return req, body.Tools, body.Input
}

func wireNames(tools []wireTool) string {
	var names []string
	for _, w := range tools {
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

func TestToolSearchRequestDefersAndAddsSearchTool(t *testing.T) {
	client := searchClient(t, llm.SupportSupported, llm.CapabilityStrict)
	req, tools, _ := prepareSearch(t, client, llm.Input{Tools: searchTools("get_weather", "get_rate")})
	want := "shop_hours,get_weather(deferred),get_rate(deferred),refund_order,track_order,list_coupons,get_stock,tool_search"
	if got := wireNames(tools); got != want {
		t.Fatalf("tools %s, want %s", got, want)
	}
	if s := req.Snapshot(); len(s.DeferLoadingIgnoredTools) != 0 || len(s.Unverified) != 0 {
		t.Fatalf("ignored %v unverified %v", s.DeferLoadingIgnoredTools, s.Unverified)
	}
	// No deferred tool: no search tool and no flag.
	_, tools, _ = prepareSearch(t, client, llm.Input{Tools: searchTools()})
	if got := wireNames(tools); strings.Contains(got, "tool_search") || strings.Contains(got, "deferred") {
		t.Fatalf("tools %s", got)
	}
}

func TestToolSearchProviderToolsAndSupport(t *testing.T) {
	web, err := NewWebSearchTool(WebSearchToolOptions{})
	if err != nil {
		t.Fatal(err)
	}
	web.Definition.DeferLoading = true
	defs := append(searchTools("get_weather"), web.Definition)
	req, tools, _ := prepareSearch(t, searchClient(t, llm.SupportSupported, llm.CapabilityAdjust), llm.Input{Tools: defs})
	if got := wireNames(tools); !strings.Contains(got, "get_weather(deferred)") ||
		!strings.HasSuffix(got, ",web_search,tool_search") {
		t.Fatalf("tools %s", got)
	}
	if got := req.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"web_search"}) {
		t.Fatalf("ignored %v", got)
	}
	for _, tt := range []struct {
		name    string
		support llm.Support
		policy  llm.CapabilityPolicy
	}{
		{"unsupported", llm.SupportUnsupported, llm.CapabilityAdjust},
		{"unknown strict", "", llm.CapabilityStrict},
		{"unknown adjust", "", llm.CapabilityAdjust},
	} {
		req, tools, _ := prepareSearch(t, searchClient(t, tt.support, tt.policy), llm.Input{
			Tools:    searchTools("get_weather"),
			Settings: llm.Settings{MaxTokens: 100},
		})
		got := wireNames(tools)
		if strings.Contains(got, "deferred") || strings.Contains(got, "tool_search") ||
			!slices.Equal(req.Snapshot().DeferLoadingIgnoredTools, []string{"get_weather"}) {
			t.Fatalf("%s: tools %s ignored %v", tt.name, got, req.Snapshot().DeferLoadingIgnoredTools)
		}
	}
}

// searchResult decodes the recorded search turn.
func searchResult(t *testing.T, client *Client) llm.Result {
	t.Helper()
	raw, err := os.ReadFile("testdata/tool-search.json")
	if err != nil {
		t.Fatal(err)
	}
	result, err := codec{origin: client.client.Origin("fixture")}.decode(raw, llm.ModelRef{Provider: "openai", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestToolSearchFixtureDecodes(t *testing.T) {
	result := searchResult(t, searchClient(t, llm.SupportSupported, llm.CapabilityAdjust))
	var kinds []string
	var use *llm.ProviderToolUse
	var found *llm.ProviderToolResult
	for _, c := range result.Message.Content {
		kinds = append(kinds, string(c.Kind))
		if c.ProviderToolUse != nil {
			use = c.ProviderToolUse
		}
		if c.ProviderToolResult != nil {
			found = c.ProviderToolResult
		}
	}
	if use == nil || found == nil || use.ID != fixtureSearchCall || use.Name != toolSearchTool ||
		found.CallID != use.ID || !slices.Equal(found.LoadedTools, []string{"get_weather"}) ||
		!strings.Contains(string(use.Input), `"paths"`) || result.Stop.Kind != llm.StopToolUse {
		t.Fatalf("content %v use %+v result %+v stop %+v", kinds, use, found, result.Stop)
	}
}

func TestToolSearchItemsPairAndLoad(t *testing.T) {
	wire := codec{origin: searchClient(t, llm.SupportSupported, llm.CapabilityAdjust).client.Origin("fixture")}
	// Client-mode items carry a call_id, which pairs them; a namespace
	// loads its inner functions.
	call, err := wire.decodeItem(json.RawMessage(`{"type":"tool_search_call","id":"tsc_1","call_id":"call_1","execution":"client","status":"completed","arguments":{"goal":"crm"}}`))
	if err != nil || call[0].ProviderToolUse.ID != "call_1" {
		t.Fatalf("call %+v err %v", call, err)
	}
	out, err := wire.decodeItem(json.RawMessage(`{"type":"tool_search_output","id":"tso_1","call_id":"call_1","status":"completed","tools":[
		{"type":"function","name":"a"},{"type":"namespace","name":"crm","tools":[{"type":"function","name":"b"},{"type":"function","name":"a"}]},
		{"type":"mcp","server_label":"docs"}]}`))
	if err != nil || out[0].ProviderToolResult.CallID != "call_1" ||
		!slices.Equal(out[0].ProviderToolResult.LoadedTools, []string{"a", "b"}) {
		t.Fatalf("output %+v err %v", out, err)
	}
	// A hosted output alone pairs with nothing but still decodes.
	out, err = wire.decodeItem(json.RawMessage(`{"type":"tool_search_output","id":"tso_2","call_id":null,"status":"completed","tools":[]}`))
	if err != nil || out[0].ProviderToolResult.CallID != "tso_2" {
		t.Fatalf("lone output %+v err %v", out, err)
	}
}

func TestToolSearchOutputsPairInOrder(t *testing.T) {
	// Two hosted searches before their outputs: each output answers the
	// oldest search call still unanswered.
	wire := codec{origin: searchClient(t, llm.SupportSupported, llm.CapabilityAdjust).client.Origin("fixture")}
	raw := []byte(`{"id":"resp_1","object":"response","model":"fixture","status":"completed","output":[
		{"type":"tool_search_call","id":"tsc_1","call_id":null,"execution":"server","status":"completed","arguments":{"paths":["a"]}},
		{"type":"tool_search_call","id":"tsc_2","call_id":null,"execution":"server","status":"completed","arguments":{"paths":["b"]}},
		{"type":"tool_search_output","id":"tso_1","call_id":null,"execution":"server","status":"completed","tools":[{"type":"function","name":"a"}]},
		{"type":"tool_search_output","id":"tso_2","call_id":null,"execution":"server","status":"completed","tools":[{"type":"function","name":"b"}]}]}`)
	result, err := wire.decode(raw, llm.ModelRef{Provider: "openai", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	var pairs []string
	for _, c := range result.Message.Content {
		if r := c.ProviderToolResult; r != nil {
			pairs = append(pairs, r.CallID+"="+strings.Join(r.LoadedTools, ","))
		}
	}
	if !slices.Equal(pairs, []string{"tsc_1=a", "tsc_2=b"}) {
		t.Fatalf("pairs %v", pairs)
	}
}

// TestToolSearchStreamPairsAndLoads streams a hosted search call and its
// output, which carry no call_id. A completed stream decodes the terminal
// response; an interrupted one rebuilds its output from the items seen. In
// both, the output pairs with the call and loads the named function.
func TestToolSearchStreamPairsAndLoads(t *testing.T) {
	const (
		callAdded = `{"type":"response.output_item.added","output_index":0,"item":{"type":"tool_search_call","id":"tsc_1","call_id":null,"execution":"server","status":"in_progress","arguments":{}}}`
		callDone  = `{"type":"response.output_item.done","output_index":0,"item":{"type":"tool_search_call","id":"tsc_1","call_id":null,"execution":"server","status":"completed","arguments":{"paths":["get_weather"]}}}`
		outAdded  = `{"type":"response.output_item.added","output_index":1,"item":{"type":"tool_search_output","id":"tso_1","call_id":null,"execution":"server","status":"in_progress","tools":[]}}`
		outDone   = `{"type":"response.output_item.done","output_index":1,"item":{"type":"tool_search_output","id":"tso_1","call_id":null,"execution":"server","status":"completed","tools":[{"type":"function","name":"get_weather","defer_loading":true}]}}`
		created   = `{"type":"response.created","response":{"id":"resp_1","object":"response","model":"fixture","status":"in_progress","output":[]}}`
		completed = `{"type":"response.completed","response":{"id":"resp_1","object":"response","model":"fixture","status":"completed","output":[` +
			`{"type":"tool_search_call","id":"tsc_1","call_id":null,"execution":"server","status":"completed","arguments":{"paths":["get_weather"]}},` +
			`{"type":"tool_search_output","id":"tso_1","call_id":null,"execution":"server","status":"completed","tools":[{"type":"function","name":"get_weather","defer_loading":true}]}]}}`
	)
	wire := codec{origin: searchClient(t, llm.SupportSupported, llm.CapabilityAdjust).client.Origin("fixture")}
	read := func(events ...string) (llm.Result, error) {
		stream := "data: " + strings.Join(events, "\n\ndata: ") + "\n\n"
		return wire.readStream(io.NopCloser(strings.NewReader(stream)), llm.Result{}, nil)
	}
	pairs := func(result llm.Result) []string {
		var got []string
		for _, c := range result.Message.Content {
			if u := c.ProviderToolUse; u != nil {
				got = append(got, "use "+u.ID)
			}
			if r := c.ProviderToolResult; r != nil {
				got = append(got, "result "+r.CallID+"="+strings.Join(r.LoadedTools, ","))
			}
		}
		return got
	}
	want := []string{"use tsc_1", "result tsc_1=get_weather"}
	t.Run("completed", func(t *testing.T) {
		result, err := read(created, callAdded, callDone, outAdded, outDone, completed)
		if err != nil {
			t.Fatal(err)
		}
		if got := pairs(result); !slices.Equal(got, want) {
			t.Fatalf("content %v, want %v", got, want)
		}
	})
	t.Run("interrupted after both items", func(t *testing.T) {
		result, err := read(created, callAdded, callDone, outAdded, outDone)
		if err == nil {
			t.Fatal("interrupted stream succeeded")
		}
		if got := pairs(result); !slices.Equal(got, want) {
			t.Fatalf("content %v, want %v", got, want)
		}
	})
	t.Run("interrupted before the output finished", func(t *testing.T) {
		result, err := read(created, callAdded, callDone, outAdded)
		if err == nil {
			t.Fatal("interrupted stream succeeded")
		}
		want := []string{"use tsc_1", "result tsc_1="}
		if got := pairs(result); !slices.Equal(got, want) {
			t.Fatalf("content %v, want %v", got, want)
		}
	})
}

// searchHistory is the recorded turn with its tool call answered.
func searchHistory(t *testing.T, client *Client) []llm.Message {
	t.Helper()
	result := searchResult(t, client)
	var call *tool.Call
	for _, c := range result.Message.Content {
		if c.ToolCall != nil {
			call = c.ToolCall
		}
	}
	return []llm.Message{
		llm.UserMessage(llm.Text("weather in Paris?")),
		result.Message,
		llm.UserMessage(llm.Content{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResult{CallID: call.ID, Output: tool.TextOutput("Sunny.")},
		}),
	}
}

func TestToolSearchReplayKeepsOrDropsSearchItems(t *testing.T) {
	omit := llm.ContentPolicy{ForeignProviderToolActivity: llm.ProviderToolOmit}
	raw, _ := os.ReadFile("testdata/tool-search.json")
	var fixture struct {
		Output []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	client := searchClient(t, llm.SupportSupported, llm.CapabilityAdjust)
	history := searchHistory(t, client)
	loaded := []string{"get_weather"}
	searchItems := func(input []json.RawMessage) []string {
		var types []string
		for _, item := range input {
			var v struct{ Type string }
			_ = json.Unmarshal(item, &v)
			if strings.HasPrefix(v.Type, "tool_search") {
				types = append(types, v.Type)
			}
		}
		return types
	}

	// Same destination, search offered, the loaded tool offered: the
	// recorded items go back unchanged.
	req, tools, input := prepareSearch(t, client, llm.Input{
		Messages: history, Tools: searchTools(searchFixture...),
		OfferedLoadedTools: loaded, ContentPolicy: omit,
	})
	if !strings.HasSuffix(wireNames(tools), ",tool_search") || len(req.Snapshot().ContentChanges) != 0 {
		t.Fatalf("tools %s changes %+v", wireNames(tools), req.Snapshot().ContentChanges)
	}
	for _, i := range []int{0, 1} {
		var want, got any
		_ = json.Unmarshal(fixture.Output[i], &want)
		_ = json.Unmarshal(input[1+i], &got)
		wb, _ := json.Marshal(want)
		gb, _ := json.Marshal(got)
		if string(wb) != string(gb) {
			t.Fatalf("item %d replayed as %s, want %s", i, gb, wb)
		}
	}

	// The loaded tool hidden on this call: the pair drops (two changes),
	// the rest stay deferred behind the search tool.
	hidden := slices.DeleteFunc(searchTools(searchFixture...), func(d tool.Definition) bool { return d.Name == "get_weather" })
	req, tools, input = prepareSearch(t, client, llm.Input{
		Messages: history, Tools: hidden, OfferedLoadedTools: loaded, ContentPolicy: omit,
	})
	if got := searchItems(input); len(got) != 0 || len(req.Snapshot().ContentChanges) != 2 ||
		!strings.HasSuffix(wireNames(tools), ",tool_search") {
		t.Fatalf("hidden: items %v changes %d tools %s", got, len(req.Snapshot().ContentChanges), wireNames(tools))
	}

	// No deferred tool on this call (say, a host turned deferral off): no
	// search tool is offered, so the pair drops and the tools go as given.
	req, tools, input = prepareSearch(t, client, llm.Input{
		Messages: history, Tools: searchTools(), ContentPolicy: omit,
	})
	if got := searchItems(input); len(got) != 0 || len(req.Snapshot().ContentChanges) != 2 ||
		wireNames(tools) != "shop_hours,get_weather,get_rate,refund_order,track_order,list_coupons,get_stock" {
		t.Fatalf("no search: items %v tools %s", got, wireNames(tools))
	}

	// Without the omission policy the items are sent as they are while
	// every loaded tool is offered.
	_, _, input = prepareSearch(t, client, llm.Input{Messages: history, Tools: searchTools()})
	if got := searchItems(input); len(got) != 2 {
		t.Fatalf("items dropped without the omission policy: %v", got)
	}
	// A loaded tool is not offered: OpenAI would reject the replay, so
	// Prepare fails first and names the fix.
	_, err := client.Prepare(t.Context(), llm.Input{Model: "fixture", Messages: history, Tools: hidden})
	if err == nil || !strings.Contains(err.Error(), "loaded get_weather") ||
		!strings.Contains(err.Error(), "ProviderToolOmit") {
		t.Fatalf("missing loaded tool without omit: %v", err)
	}
}
