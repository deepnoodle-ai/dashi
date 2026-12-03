package messages

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

func toolSearchCodec() codec {
	return codec{origin: content.Origin{
		Provider: "anthropic", API: API, Model: "test-model", Scope: "test-scope",
	}}
}

func TestToolSearchResultDecodesAsProviderResult(t *testing.T) {
	wire := toolSearchCodec()
	part, err := wire.decodeContent(json.RawMessage(`{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1",
		"content":{"type":"tool_search_tool_search_result","tool_references":[
			{"type":"tool_reference","tool_name":"get_weather"},
			{"type":"tool_reference","tool_name":"refund"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	r := part.ProviderToolResult
	if part.Kind != llm.ContentProviderToolResult || r == nil || r.IsError ||
		strings.Join(r.LoadedTools, ",") != "get_weather,refund" ||
		r.CallID != "srvtoolu_1" || part.Replay == nil {
		t.Fatalf("decoded %+v", part)
	}
	part, err = wire.decodeContent(json.RawMessage(`{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_2",
		"content":{"type":"tool_search_tool_result_error","error_code":"invalid_tool_input"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if r := part.ProviderToolResult; r == nil || !r.IsError || len(r.LoadedTools) != 0 {
		t.Fatalf("error result %+v", part)
	}
}

func TestToolSearchStreamDecodesAndReplaysUnchanged(t *testing.T) {
	wire := toolSearchCodec()
	block := `{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"get_weather"}]}}`
	stream := `data: {"type":"message_start","message":{"id":"msg_1","type":"message","model":"test-model","content":[]}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"tool_search_tool_bm25","input":{}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"weather\"}"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":` + block + `}

data: {"type":"content_block_stop","index":1}

data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":"Found it."}}

data: {"type":"content_block_stop","index":2}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}

data: {"type":"message_stop"}

`
	result, err := wire.readStream(
		io.NopCloser(strings.NewReader(stream)),
		llm.Result{Requested: llm.ModelRef{Provider: "anthropic", Model: "test-model"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Message.Content) != 3 ||
		result.Message.Content[0].ProviderToolUse == nil ||
		result.Message.Content[1].ProviderToolResult == nil ||
		result.Message.Content[1].ProviderToolResult.LoadedTools[0] != "get_weather" {
		t.Fatalf("stream content %+v", result.Message.Content)
	}
	if !json.Valid(result.Message.Content[1].Replay.Raw) ||
		!strings.Contains(string(result.Message.Content[1].Replay.Raw), `"tool_name":"get_weather"`) {
		t.Fatalf("replay bytes %s", result.Message.Content[1].Replay.Raw)
	}
}

// searchFixture names the deferred tools of the recorded fixtures
// (testdata/tool-search-*.json, captured 2026-12-02 from claude-haiku-5-5).
var searchFixture = []string{"get_weather", "get_rate", "refund_order", "track_order", "list_coupons", "get_stock"}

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

// searchClient is a Messages client for a fixture endpoint whose model
// "fixture" has the given tool search support ("" leaves it unknown).
func searchClient(t *testing.T, support llm.Support, config Config) *Client {
	t.Helper()
	const endpoint = "https://fixture.test/v1/messages"
	features := map[llm.Feature]llm.Support{
		llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
		llm.FeatureMaxTokens: llm.SupportSupported, llm.FeatureToolChoice: llm.SupportSupported,
		llm.FeaturePromptCache: llm.SupportSupported,
	}
	if support != "" {
		features[llm.FeatureToolSearch] = support
	}
	config.Provider, config.Endpoint = "fixture", endpoint
	config.Models = map[string]llm.ModelInfo{"fixture": {
		Capabilities: llm.Capabilities{Features: features},
		Evidence: llm.ModelEvidence{
			Model: "fixture", API: API, Endpoint: endpoint, Owner: "test",
			Source: "tool search fixture", Method: llm.EvidenceFixture,
			QualifiedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		},
	}}
	client, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type wireTool struct {
	Type          string          `json:"type"`
	Name          string          `json:"name"`
	DeferLoading  bool            `json:"defer_loading"`
	CacheControl  json.RawMessage `json:"cache_control"`
	DefaultConfig json.RawMessage `json:"default_config"`
	MCPServerName string          `json:"mcp_server_name"`
}

func prepareSearch(t *testing.T, client *Client, input llm.Input) (llm.Request, []wireTool) {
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
		Tools []wireTool `json:"tools"`
	}
	if err := json.Unmarshal(req.Body(), &body); err != nil {
		t.Fatal(err)
	}
	return req, body.Tools
}

func wireNames(tools []wireTool) string {
	var names []string
	for _, w := range tools {
		name := w.Name
		if w.MCPServerName != "" {
			name = "mcp:" + w.MCPServerName
		}
		if w.DeferLoading || strings.Contains(string(w.DefaultConfig), `"defer_loading":true`) {
			name += "(deferred)"
		}
		names = append(names, name)
	}
	return strings.Join(names, ",")
}

func TestToolSearchRequestDefersAndAddsSearchTool(t *testing.T) {
	for _, tt := range []struct {
		variant  ToolSearchVariant
		wantType string
		wantName string
	}{
		{"", "tool_search_tool_bm25_20251119", "tool_search_tool_bm25"},
		{ToolSearchVariantRegex, "tool_search_tool_regex_20251119", "tool_search_tool_regex"},
	} {
		client := searchClient(t, llm.SupportSupported, Config{ToolSearchVariant: tt.variant})
		req, tools := prepareSearch(t, client, llm.Input{
			Tools:    searchTools("get_weather", "get_rate"),
			Settings: llm.Settings{PromptCache: llm.PromptCache{TTL: 5 * time.Minute}},
		})
		want := "shop_hours,get_weather(deferred),get_rate(deferred),refund_order,track_order,list_coupons,get_stock," + tt.wantName
		if got := wireNames(tools); got != want {
			t.Fatalf("tools %s, want %s", got, want)
		}
		last := tools[len(tools)-1]
		if last.Type != tt.wantType || len(last.CacheControl) == 0 {
			t.Fatalf("search tool %+v", last)
		}
		for _, w := range tools[:len(tools)-1] {
			if len(w.CacheControl) != 0 {
				t.Fatalf("cache point on %s", w.Name)
			}
		}
		if s := req.Snapshot(); len(s.DeferLoadingIgnoredTools) != 0 || len(s.Unverified) != 0 {
			t.Fatalf("ignored %v unverified %v", s.DeferLoadingIgnoredTools, s.Unverified)
		}
	}
	// No deferred tool: the same bytes as before, no search tool.
	_, tools := prepareSearch(t, searchClient(t, llm.SupportSupported, Config{}), llm.Input{Tools: searchTools()})
	if got := wireNames(tools); strings.Contains(got, "tool_search") || strings.Contains(got, "deferred") {
		t.Fatalf("tools %s", got)
	}
	if _, err := New(Config{ToolSearchVariant: "fuzzy"}); err == nil {
		t.Fatal("unknown variant accepted")
	}
}

func TestToolSearchProviderToolsAndSupport(t *testing.T) {
	mcp, err := NewMCPTool(MCPToolOptions{Provider: "fixture", Name: "crm", URL: "https://crm.test/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	web, err := NewWebSearchTool(WebSearchToolOptions{Provider: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	mcp.Definition.DeferLoading, web.Definition.DeferLoading = true, true
	defs := []tool.Definition{mcp.Definition, web.Definition}
	req, tools := prepareSearch(t, searchClient(t, llm.SupportSupported, Config{}), llm.Input{Tools: defs})
	if got := wireNames(tools); got != "mcp:crm(deferred),web_search,tool_search_tool_bm25" {
		t.Fatalf("tools %s", got)
	}
	if got := req.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"web_search"}) {
		t.Fatalf("ignored %v", got)
	}
	// A model without tool search, or whose support is unknown (under
	// either policy), gets every tool in full, reported.
	for _, tt := range []struct {
		name    string
		support llm.Support
		policy  llm.CapabilityPolicy
	}{
		{"unsupported", llm.SupportUnsupported, llm.CapabilityAdjust},
		{"unknown strict", "", llm.CapabilityStrict},
		{"unknown adjust", "", llm.CapabilityAdjust},
	} {
		client := searchClient(t, tt.support, Config{CapabilityPolicy: tt.policy})
		req, tools := prepareSearch(t, client, llm.Input{
			Tools:    searchTools("get_weather"),
			Settings: llm.Settings{MaxTokens: 100},
		})
		s := req.Snapshot()
		got := wireNames(tools)
		if strings.Contains(got, "deferred") || strings.Contains(got, "tool_search") ||
			!slices.Equal(s.DeferLoadingIgnoredTools, []string{"get_weather"}) {
			t.Fatalf("%s: tools %s ignored %v", tt.name, got, s.DeferLoadingIgnoredTools)
		}
	}
}

func TestToolSearchConfigUnsupportedTurnsItOff(t *testing.T) {
	// A gateway that does not implement tool search lists it in
	// Config.Unsupported: ModelInfo reports it unsupported, so a runner
	// picks Dashi mode, and Prepare sends every tool in full, reported.
	client := searchClient(t, llm.SupportSupported, Config{Unsupported: []llm.Feature{llm.FeatureToolSearch}})
	info, ok := client.ModelInfo("fixture")
	if !ok || info.Capabilities.Features[llm.FeatureToolSearch] != llm.SupportUnsupported {
		t.Fatalf("model info %+v", info.Capabilities.Features)
	}
	req, tools := prepareSearch(t, client, llm.Input{Tools: searchTools("get_weather")})
	got := wireNames(tools)
	if strings.Contains(got, "deferred") || strings.Contains(got, "tool_search") ||
		!slices.Equal(req.Snapshot().DeferLoadingIgnoredTools, []string{"get_weather"}) {
		t.Fatalf("tools %s ignored %v", got, req.Snapshot().DeferLoadingIgnoredTools)
	}
}

// searchHistory decodes a recorded search turn and answers its tool call.
func searchHistory(t *testing.T, client *Client, fixture string) []llm.Message {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + fixture)
	if err != nil {
		t.Fatal(err)
	}
	result, err := codec{origin: client.client.Origin("fixture")}.decode(raw, llm.ModelRef{Provider: "fixture", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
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

func TestToolSearchReplayKeepsOrDropsSearchBlocks(t *testing.T) {
	omit := llm.ContentPolicy{ForeignProviderToolActivity: llm.ProviderToolOmit}
	raw, _ := os.ReadFile("testdata/tool-search-bm25.json")
	var fixture struct {
		Content []json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	loaded := []string{"get_weather", "refund_order", "list_coupons", "get_stock", "track_order"}
	client := searchClient(t, llm.SupportSupported, Config{})
	history := searchHistory(t, client, "tool-search-bm25.json")

	// Same destination, search offered, every loaded tool offered: the
	// recorded blocks go back byte for byte.
	req, tools := prepareSearch(t, client, llm.Input{
		Messages: history, Tools: searchTools(searchFixture...),
		OfferedLoadedTools: loaded, ContentPolicy: omit,
	})
	// The recorded blocks go back unchanged (as JSON values; the encoder
	// orders object keys).
	var body struct {
		Messages []struct {
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(req.Body(), &body); err != nil {
		t.Fatal(err)
	}
	for i, block := range fixture.Content[1:3] {
		var want, got any
		_ = json.Unmarshal(block, &want)
		_ = json.Unmarshal(body.Messages[1].Content[i+1], &got)
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("block %d sent as %s, recorded %s", i+1, body.Messages[1].Content[i+1], block)
		}
	}
	if n := len(req.Snapshot().ContentChanges); n != 0 || !strings.HasSuffix(wireNames(tools), "tool_search_tool_bm25") {
		t.Fatalf("changes %d tools %s", n, wireNames(tools))
	}

	dropped := func(name string, input llm.Input, variant ToolSearchVariant) (string, string) {
		t.Helper()
		input.Messages, input.ContentPolicy = history, omit
		req, tools := prepareSearch(t, searchClient(t, llm.SupportSupported, Config{ToolSearchVariant: variant}), input)
		n := 0
		for _, c := range req.Snapshot().ContentChanges {
			if c.Action == llm.ContentChangeOmitProviderToolActivity {
				n++
			}
		}
		if n != 2 || bytes.Contains(req.Body(), []byte("srvtoolu_")) {
			t.Fatalf("%s: omitted %d body %s", name, n, req.Body())
		}
		return wireNames(tools), string(req.Body())
	}
	// A loaded tool is no longer offered (hidden): the pair drops, and the
	// other loaded tools go in full after the rest, in load order, except
	// get_weather, which the history calls: it stays deferred in place.
	hidden := slices.DeleteFunc(searchTools(searchFixture...), func(d tool.Definition) bool { return d.Name == "refund_order" })
	got, _ := dropped("hidden", llm.Input{Tools: hidden, OfferedLoadedTools: []string{"get_weather", "list_coupons", "get_stock", "track_order"}}, "")
	if want := "shop_hours,get_weather(deferred),get_rate(deferred),list_coupons,get_stock,track_order,tool_search_tool_bm25"; got != want {
		t.Fatalf("hidden: tools %s, want %s", got, want)
	}
	// No deferred tool, so no search tool: the pair drops.
	got, _ = dropped("no search", llm.Input{Tools: searchTools()}, "")
	if strings.Contains(got, "tool_search") {
		t.Fatalf("no search: tools %s", got)
	}
	// The client now offers the regex variant: a BM25 search drops.
	dropped("variant", llm.Input{Tools: searchTools(searchFixture...), OfferedLoadedTools: loaded}, ToolSearchVariantRegex)
	// Every deferred tool is loaded and none is covered by a kept search:
	// all go in full except get_weather, which the history calls.
	got, _ = dropped("all loaded", llm.Input{Tools: searchTools(loaded...), OfferedLoadedTools: loaded}, ToolSearchVariantRegex)
	if want := "shop_hours,get_weather(deferred),get_rate,refund_order,list_coupons,get_stock,track_order,tool_search_tool_regex"; got != want {
		t.Fatalf("all loaded: tools %s, want %s", got, want)
	}
	// With no call in the history either, all go in full, so no search
	// tool is offered.
	req, tools = prepareSearch(t, searchClient(t, llm.SupportSupported, Config{}), llm.Input{
		Tools: searchTools(loaded...), OfferedLoadedTools: loaded, ContentPolicy: omit,
	})
	if got := wireNames(tools); strings.Contains(got, "deferred") || strings.Contains(got, "tool_search") {
		t.Fatalf("all loaded, no call: tools %s", got)
	}

	// Without the omission policy the blocks are sent as they are while
	// every loaded tool is offered.
	req, _ = prepareSearch(t, client, llm.Input{Messages: history, Tools: searchTools()})
	if !bytes.Contains(req.Body(), []byte("srvtoolu_")) {
		t.Fatal("blocks dropped without the omission policy")
	}
	// A loaded tool is not offered: the provider would reject the search,
	// so Prepare fails first and names the fix.
	_, err := client.Prepare(t.Context(), llm.Input{
		Model: "fixture", Messages: history, Tools: hidden,
	})
	if err == nil || !strings.Contains(err.Error(), "loaded refund_order") ||
		!strings.Contains(err.Error(), "ProviderToolOmit") {
		t.Fatalf("missing loaded tool without omit: %v", err)
	}
}

func TestToolSearchRegexFixtureDecodes(t *testing.T) {
	client := searchClient(t, llm.SupportSupported, Config{ToolSearchVariant: ToolSearchVariantRegex})
	history := searchHistory(t, client, "tool-search-regex.json")
	var use *llm.ProviderToolUse
	var result *llm.ProviderToolResult
	for _, c := range history[1].Content {
		if c.ProviderToolUse != nil {
			use = c.ProviderToolUse
		}
		if c.ProviderToolResult != nil {
			result = c.ProviderToolResult
		}
	}
	if use == nil || use.Name != "tool_search_tool_regex" || result == nil || !slices.Contains(result.LoadedTools, "get_rate") {
		t.Fatalf("use %+v result %+v", use, result)
	}
	req, _ := prepareSearch(t, client, llm.Input{
		Messages: history, Tools: searchTools(searchFixture...),
		OfferedLoadedTools: result.LoadedTools,
		ContentPolicy:      llm.ContentPolicy{ForeignProviderToolActivity: llm.ProviderToolOmit},
	})
	if len(req.Snapshot().ContentChanges) != 0 {
		t.Fatalf("changes %+v", req.Snapshot().ContentChanges)
	}
}

// connectorHistory is a two-Turn history: turn 1 runs a provider search
// that loads loaded and, when server is set, a call to the first loaded
// tool that server's MCP connector ran; a loaded-tools message naming
// record ends turn 1 when record is set; turn 2 asks again.
func connectorHistory(t *testing.T, client *Client, server string, record []string, loaded ...string) []llm.Message {
	t.Helper()
	var refs []string
	for _, name := range loaded {
		refs = append(refs, `{"type":"tool_reference","tool_name":"`+name+`"}`)
	}
	blocks := []string{
		`{"type":"server_tool_use","id":"srvtoolu_1","name":"tool_search_tool_bm25","input":{"query":"x"}}`,
		`{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[` +
			strings.Join(refs, ",") + `]}}`,
	}
	if server != "" {
		blocks = append(blocks,
			`{"type":"mcp_tool_use","id":"mcptoolu_1","name":"`+loaded[0]+`","server_name":"`+server+`","input":{}}`,
			`{"type":"mcp_tool_result","tool_use_id":"mcptoolu_1","is_error":false,"content":[{"type":"text","text":"ok"}]}`,
		)
	}
	blocks = append(blocks, `{"type":"text","text":"Done."}`)
	raw := `{"id":"msg_1","type":"message","role":"assistant","model":"fixture","stop_reason":"end_turn","content":[` +
		strings.Join(blocks, ",") + `],"usage":{"input_tokens":1,"output_tokens":1}}`
	result, err := codec{origin: client.client.Origin("fixture")}.decode([]byte(raw), llm.ModelRef{Provider: "fixture", Model: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	history := []llm.Message{llm.UserMessage(llm.Text("first")), result.Message}
	if record != nil {
		history = append(history, llm.LoadedToolsMessage(record))
	}
	return append(history, llm.UserMessage(llm.Text("second")))
}

func TestToolSearchReplayBesideDeferredConnector(t *testing.T) {
	omit := llm.ContentPolicy{ForeignProviderToolActivity: llm.ProviderToolOmit}
	client := searchClient(t, llm.SupportSupported, Config{})
	mcp, err := NewMCPTool(MCPToolOptions{Provider: "fixture", Name: "crm", URL: "https://crm.test/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	mcp.Definition.DeferLoading = true
	tools := append(searchTools("get_weather"), mcp.Definition)
	omitted := func(req llm.Request) int {
		n := 0
		for _, c := range req.Snapshot().ContentChanges {
			if c.Action == llm.ContentChangeOmitProviderToolActivity {
				n++
			}
		}
		return n
	}
	kept := func(name string, input llm.Input) {
		t.Helper()
		req, _ := prepareSearch(t, client, input)
		if n := omitted(req); n != 0 || !bytes.Contains(req.Body(), []byte("srvtoolu_")) {
			t.Fatalf("%s: omitted %d body %s", name, n, req.Body())
		}
	}

	// Turn 1 loaded the function tool send_email, which Dashi's loaded set
	// records; turn 2 offers a deferred connector and no send_email. The
	// connector cannot hold a known function tool, so the pair drops.
	req, _ := prepareSearch(t, client, llm.Input{
		Messages: connectorHistory(t, client, "", []string{"send_email"}, "send_email"),
		Tools:    tools, ContentPolicy: omit,
	})
	if n := omitted(req); n != 2 || bytes.Contains(req.Body(), []byte("srvtoolu_")) {
		t.Fatalf("function tool: omitted %d body %s", n, req.Body())
	}
	// Without the omission policy, Prepare fails on it.
	_, err = client.Prepare(t.Context(), llm.Input{
		Model: "fixture", Tools: tools,
		Messages: connectorHistory(t, client, "", []string{"send_email"}, "send_email"),
	})
	if err == nil || !strings.Contains(err.Error(), "send_email") {
		t.Fatalf("function tool, zero policy: %v", err)
	}

	// The search loaded two connector tools and the model called one.
	// Dashi's loaded set holds no connector tool, so both count as the
	// connector's: an agent turn keeps the pair, and a direct caller
	// without the omission policy prepares without error.
	history := connectorHistory(t, client, "crm", []string{"get_weather"}, "crm_lookup", "crm_note")
	kept("agent turn", llm.Input{Messages: history, Tools: tools, ContentPolicy: omit})
	kept("zero policy", llm.Input{Messages: history, Tools: tools})

	// A direct caller with no loaded-tools message: an unlisted name is
	// the connector's, so the pair is kept.
	kept("no record", llm.Input{
		Messages: connectorHistory(t, client, "", nil, "crm_lookup"), Tools: tools, ContentPolicy: omit,
	})
}

// TestToolSearchDirectCallerNamesLoadedFunctionTools pins the documented
// rule for a direct llm caller beside a deferred MCP connector: without a
// loaded-tools message, an unlisted loaded name counts as the connector's
// and the pair is kept (a known limit). A caller that adds
// llm.LoadedToolsMessage naming its loaded function tools gets the same
// result as an agent turn: Prepare fails under the zero policy, and the
// pair drops under ProviderToolOmit.
func TestToolSearchDirectCallerNamesLoadedFunctionTools(t *testing.T) {
	client := searchClient(t, llm.SupportSupported, Config{})
	mcp, err := NewMCPTool(MCPToolOptions{Provider: "fixture", Name: "crm", URL: "https://crm.test/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	mcp.Definition.DeferLoading = true
	// The search loaded send_email (a function tool) and crm_lookup (a
	// connector tool); the next request no longer offers send_email.
	tools := append(searchTools("get_weather"), mcp.Definition)
	without := connectorHistory(t, client, "", nil, "send_email", "crm_lookup")
	with := connectorHistory(t, client, "", []string{"send_email"}, "send_email", "crm_lookup")

	// No loaded-tools message: the pair is kept (the known limit).
	req, _ := prepareSearch(t, client, llm.Input{Messages: without, Tools: tools})
	if !bytes.Contains(req.Body(), []byte("srvtoolu_")) {
		t.Fatalf("no message: pair dropped: %s", req.Body())
	}

	// Loaded-tools message, zero policy: Prepare names the missing tool.
	_, err = client.Prepare(t.Context(), llm.Input{Model: "fixture", Messages: with, Tools: tools})
	if err == nil || !strings.Contains(err.Error(), "send_email") {
		t.Fatalf("message, zero policy: %v", err)
	}

	// Loaded-tools message, ProviderToolOmit: the pair drops.
	req, _ = prepareSearch(t, client, llm.Input{
		Messages: with, Tools: tools,
		ContentPolicy: llm.ContentPolicy{ForeignProviderToolActivity: llm.ProviderToolOmit},
	})
	if bytes.Contains(req.Body(), []byte("srvtoolu_")) {
		t.Fatalf("message, omit: pair kept: %s", req.Body())
	}
}

// TestToolSearchDirectCallKeepsToolsBytes pins the cache rule: the model
// calls a deferred tool without a search, so the next request lists it in
// OfferedLoadedTools; the call in the history keeps it deferred in place,
// and the tools array is byte for byte the one sent before the call.
func TestToolSearchDirectCallKeepsToolsBytes(t *testing.T) {
	client := searchClient(t, llm.SupportSupported, Config{})
	settings := llm.Settings{PromptCache: llm.PromptCache{TTL: 5 * time.Minute}}
	toolsJSON := func(input llm.Input) string {
		t.Helper()
		req, _ := prepareSearch(t, client, input)
		var body struct {
			Tools json.RawMessage `json:"tools"`
		}
		if err := json.Unmarshal(req.Body(), &body); err != nil {
			t.Fatal(err)
		}
		return string(body.Tools)
	}
	before := toolsJSON(llm.Input{Tools: searchTools(searchFixture...), Settings: settings})
	call := &tool.Call{ID: "toolu_1", Name: "get_weather", Args: json.RawMessage(`{"value":"Paris"}`)}
	after := toolsJSON(llm.Input{
		Tools: searchTools(searchFixture...), Settings: settings,
		OfferedLoadedTools: []string{"get_weather"},
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("weather in Paris?")),
			llm.AssistantMessage(llm.Content{Kind: llm.ContentToolCall, ToolCall: call}),
			llm.UserMessage(llm.Content{
				Kind:       llm.ContentToolResult,
				ToolResult: &llm.ToolResult{CallID: "toolu_1", Output: tool.TextOutput("Sunny.")},
			}),
		},
	})
	if before != after {
		t.Fatalf("tools changed after a direct call:\nbefore %s\nafter  %s", before, after)
	}
}
