package gemini_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/tool"
)

func weatherServer(t *testing.T, options gemini.MCPToolOptions) tool.Definition {
	t.Helper()
	options.Name = "weather_service"
	options.URL = "https://gemini-api-demos.uc.r.appspot.com/mcp"
	server, err := gemini.NewMCPTool(options)
	if err != nil {
		t.Fatal(err)
	}
	return server.Definition
}

func TestNewMCPToolDefinition(t *testing.T) {
	d := weatherServer(t, gemini.MCPToolOptions{})
	if d.Name != "mcp:weather_service" || d.Kind != tool.KindProviderTool ||
		d.ProviderTool.Type != "mcp_server" || d.ProviderTool.API != gemini.InteractionsAPI ||
		d.ProviderTool.Provider != "google" {
		t.Fatalf("definition = %+v %+v", d, d.ProviderTool)
	}
	for _, bad := range []gemini.MCPToolOptions{
		{Name: "weather-service", URL: "https://example.com/mcp"},
		{Name: "Weather", URL: "https://example.com/mcp"},
		{Name: "", URL: "https://example.com/mcp"},
		{Name: "weather", URL: "http://example.com/mcp"},
		{Name: "weather", URL: "https://example.com/mcp?token=x"},
		{Name: "weather", URL: "https://user:pass@example.com/mcp"},
		{Name: "weather", URL: "https://example.com/mcp", AllowedTools: []string{""}},
	} {
		if _, err := gemini.NewMCPTool(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestInteractionsMCPToolRequest(t *testing.T) {
	server, client := newInteractionsServer(t, 200, "mcp-server.json")
	input := hello("gemini-4-hydrogen", false)
	input.Tools = []tool.Definition{weatherServer(t, gemini.MCPToolOptions{AllowedTools: []string{"get_weather"}}), weatherTool}
	if _, _, err := interactionsCall(t, client, input); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(server.body, &body); err != nil || len(body.Tools) != 2 {
		t.Fatalf("body = %s", server.body)
	}
	want := `{"allowed_tools":[{"mode":"auto","tools":["get_weather"]}],"name":"weather_service","type":"mcp_server","url":"https://gemini-api-demos.uc.r.appspot.com/mcp"}`
	if string(body.Tools[0]) != want {
		t.Fatalf("mcp tool = %s", body.Tools[0])
	}
}

func TestGenerateContentRefusesMCPTool(t *testing.T) {
	input := hello("gemini-4-hydrogen", false)
	input.Tools = []tool.Definition{weatherServer(t, gemini.MCPToolOptions{})}
	_, err := newGenerateClient(t).Prepare(t.Context(), input)
	failure, ok := errors.AsType[*llm.Error](err)
	if !ok || failure.Category != llm.ErrorUnsupported || !strings.Contains(err.Error(), "NewInteractions") {
		t.Fatalf("err = %v", err)
	}
}

// Vertex AI answers mcp_server with a 400, so a Vertex client refuses the
// tool before sending, whatever destination it is bound to.
func TestInteractionsMCPToolRefusedOnVertex(t *testing.T) {
	client := newInteractionsClient(t, gemini.InteractionsConfig{Vertex: true, Project: "p"})
	for _, provider := range []string{"", "google-vertex"} {
		input := hello("gemini-4-hydrogen", false)
		input.Tools = []tool.Definition{weatherServer(t, gemini.MCPToolOptions{Provider: provider})}
		_, err := client.Prepare(t.Context(), input)
		failure, ok := errors.AsType[*llm.Error](err)
		if !ok || failure.Category != llm.ErrorUnsupported || !strings.Contains(err.Error(), "Gemini API only") {
			t.Fatalf("provider %q: err = %v", provider, err)
		}
	}
}

// The fixtures are live gemini-4-hydrogen responses against Google's demo
// server, captured 2026-12-03 in two separate calls. The demo's forecasts
// fail, so every result is an error.
func TestInteractionsMCPActivity(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		stream  bool
	}{
		{"mcp-server.json", false},
		{"mcp-server-stream.txt", true},
	} {
		_, client := newInteractionsServer(t, 200, tc.fixture)
		input := hello("gemini-4-hydrogen", tc.stream)
		input.Tools = []tool.Definition{weatherServer(t, gemini.MCPToolOptions{})}
		result, _, err := interactionsCall(t, client, input)
		if err != nil {
			t.Fatalf("%s: %v", tc.fixture, err)
		}
		var uses, outcomes int
		for _, part := range result.Message.Content {
			switch {
			case part.ProviderToolUse != nil:
				uses++
				u := part.ProviderToolUse
				if u.Name != "get_weather" || u.ServerName != "weather_service" || u.Type != "mcp_server_tool_call" || len(u.Input) == 0 {
					t.Fatalf("%s: use = %+v", tc.fixture, u)
				}
			case part.ProviderToolResult != nil:
				outcomes++
				r := part.ProviderToolResult
				if !r.IsError || len(r.Output) != 1 || r.Output[0].Text.Text == "" {
					t.Fatalf("%s: result = %+v %q", tc.fixture, r, r.Output[0].Text.Text)
				}
			}
		}
		if result.Usage == nil || len(result.Usage.Requests) != 0 {
			t.Fatalf("%s: usage = %+v, want no meters", tc.fixture, result.Usage)
		}
		if uses == 0 || uses != outcomes || result.Message.Text() == "" {
			t.Fatalf("%s: uses=%d results=%d text=%q", tc.fixture, uses, outcomes, result.Message.Text())
		}
	}
}

// Replay sends Google's MCP steps unchanged, except a structured_content
// holding a "$ref", which Google refuses (python-genai#3313).
func TestInteractionsMCPReplay(t *testing.T) {
	server, client := newInteractionsServer(t, 200, "mcp-server.json")
	input := hello("gemini-4-hydrogen", false)
	input.Tools = []tool.Definition{weatherServer(t, gemini.MCPToolOptions{})}
	first, _, err := interactionsCall(t, client, input)
	if err != nil {
		t.Fatal(err)
	}
	// Give one result a structured_content with a $ref, as an image tool
	// from a FastMCP server returns.
	refStep := `{"type":"mcp_server_tool_result","call_id":"c9","signature":"c2ln","name":"weather_service:get_image","server_name":"weather_service","result":{"call_tool_result_json":"{}","structured_content":{"result":[{"$ref":"structured_content.result[0]"}]}}}`
	message := first.Message.Clone()
	for i, part := range message.Content {
		if part.ProviderToolResult != nil {
			replay := *part.Replay
			replay.Raw = json.RawMessage(refStep)
			message.Content[i].Replay = &replay
			break
		}
	}
	input.Messages = append(input.Messages, message, llm.UserMessage(llm.Text("And Paris?")))
	if _, _, err := interactionsCall(t, client, input); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Input []map[string]json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(server.body, &body); err != nil {
		t.Fatal(err)
	}
	var mcpSteps []string
	for _, step := range body.Input {
		var kind string
		_ = json.Unmarshal(step["type"], &kind)
		if strings.HasPrefix(kind, "mcp_server_") {
			mcpSteps = append(mcpSteps, kind)
		}
		if kind == "mcp_server_tool_result" && strings.Contains(string(step["result"]), "$ref") {
			t.Fatalf("$ref was replayed: %s", step["result"])
		}
	}
	if len(mcpSteps) == 0 || !slices.Contains(mcpSteps, "mcp_server_tool_call") {
		t.Fatalf("mcp steps not replayed: %s", server.body)
	}
	if !strings.Contains(string(server.body), `"call_id":"c9"`) || !strings.Contains(string(server.body), `"call_tool_result_json":"{}"`) {
		t.Fatalf("stripped step lost its other fields: %s", server.body)
	}
}

// A deferred MCP tool goes behind Google's tool search with defer_loading
// on its mcp_server entry, alone or beside deferred function tools, and
// is not reported as ignored. A model without Google's tool search sends
// it in full.
func TestInteractionsDefersMCPTool(t *testing.T) {
	client := newInteractionsClient(t, gemini.InteractionsConfig{APIKey: "test"})
	server := weatherServer(t, gemini.MCPToolOptions{AllowedTools: []string{"get_weather"}})
	server.DeferLoading = true
	for _, tc := range []struct {
		name  string
		tools []tool.Definition
		want  []string
	}{
		{"alone", []tool.Definition{server}, []string{
			`{"allowed_tools":[{"mode":"auto","tools":["get_weather"]}],"defer_loading":true,"name":"weather_service","type":"mcp_server","url":"https://gemini-api-demos.uc.r.appspot.com/mcp"}`,
			`{"type":"tool_search"}`,
		}},
		{"with functions", []tool.Definition{weatherTool, server, deferredRefund}, []string{
			"", `{"allowed_tools":[{"mode":"auto","tools":["get_weather"]}],"defer_loading":true,"name":"weather_service","type":"mcp_server","url":"https://gemini-api-demos.uc.r.appspot.com/mcp"}`,
			"", `{"type":"tool_search"}`,
		}},
	} {
		input := hello("gemini-3.8-flash", false)
		input.Tools = tc.tools
		request, err := client.Prepare(t.Context(), input)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var body struct {
			Tools []json.RawMessage `json:"tools"`
		}
		if err := json.Unmarshal(request.Body(), &body); err != nil || len(body.Tools) != len(tc.want) {
			t.Fatalf("%s: body = %s", tc.name, request.Body())
		}
		for i, want := range tc.want {
			if want != "" && string(body.Tools[i]) != want {
				t.Fatalf("%s: tool %d = %s, want %s", tc.name, i, body.Tools[i], want)
			}
		}
		if tc.name == "with functions" && !strings.Contains(string(body.Tools[2]), `"defer_loading":true`) {
			t.Fatalf("%s: refund not deferred: %s", tc.name, body.Tools[2])
		}
		if got := request.Snapshot().DeferLoadingIgnoredTools; len(got) != 0 {
			t.Fatalf("%s: ignored = %v", tc.name, got)
		}
	}

	input := hello("gemini-4-hydrogen-unknown", false)
	input.Tools = []tool.Definition{server}
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(request.Body()), "defer_loading") || strings.Contains(string(request.Body()), `"tool_search"`) {
		t.Fatalf("no tool search: body = %s", request.Body())
	}
	if got := request.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"mcp:weather_service"}) {
		t.Fatalf("no tool search: ignored = %v", got)
	}
}

// mcpSearchFixture has the shape of a live response (gemini-3.8-flash,
// 2026-12-03): Google's search loads a deferred server's tool under its
// server-prefixed name, and the model calls it on the server.
const mcpSearchFixture = `{"status":"completed","object":"interaction","model":"m","steps":[` +
	`{"type":"tool_search_call","id":"ts1","signature":"c2lnMQ==","arguments":{"function_names":["deepwiki:ask_wiki_question"]}},` +
	`{"type":"tool_search_result","call_id":"ts1","signature":"c2lnMg==","result":[{"type":"function","name":"deepwiki:ask_wiki_question","description":"Ask about a repository.","parameters":{"type":"object"}}]},` +
	`{"type":"mcp_server_tool_call","id":"c1","signature":"c2lnMw==","name":"deepwiki:ask_wiki_question","server_name":"deepwiki","arguments":{"repoName":"golang/go","question":"What is it?"}},` +
	`{"type":"mcp_server_tool_result","call_id":"c1","signature":"c2lnNA==","name":"deepwiki:ask_wiki_question","server_name":"deepwiki","result":{"call_tool_result_json":"{\"content\":[{\"type\":\"text\",\"text\":\"The Go repository.\"}]}"}},` +
	`{"type":"model_output","content":[{"type":"text","text":"It is the Go repository."}]}]}`

// A deferred MCP server holds the names Google's search loads from it, so
// a later Turn replays the search and MCP steps unchanged, alone or beside
// deferred function tools. The runner's loaded set stays empty: it names
// only function tools.
func TestInteractionsReplaysDeferredMCPSearch(t *testing.T) {
	deepwiki, err := gemini.NewMCPTool(gemini.MCPToolOptions{Name: "deepwiki", URL: "https://mcp.deepwiki.com/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		tools tool.Toolset
	}{
		{"alone", tool.DeferLoading(tool.List{deepwiki})},
		{"with functions", tool.Join(tool.DeferLoading(tool.List{deepwiki}), searchTools(t, new([]string)))},
	} {
		url, sent := sequenceServer(t, mcpSearchFixture, "text.json")
		endpoint := url + "/v1beta/interactions"
		client, err := gemini.NewInteractions(gemini.InteractionsConfig{
			Provider: "google", APIKey: "test", Endpoint: endpoint,
			Models: map[string]llm.ModelInfo{"fixture": testModel(gemini.InteractionsAPI, endpoint)},
		})
		if err != nil {
			t.Fatal(err)
		}
		runner := &dashi.Runner{Client: client, Tools: tc.tools}
		first, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent: dashi.Agent{Model: "fixture"},
			Input: []llm.Message{llm.UserMessage(llm.Text("What is golang/go?"))},
		})
		if err != nil || first.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("%s: stop=%+v err=%v", tc.name, first.Stop, err)
		}
		if strings.Count((*sent)[0], `"defer_loading":true`) == 0 || !strings.Contains((*sent)[0], `{"type":"tool_search"}`) {
			t.Fatalf("%s: first request %s", tc.name, (*sent)[0])
		}
		history, err := dashi.TurnMessages(first.Turn)
		if err != nil {
			t.Fatal(err)
		}
		second, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent:   dashi.Agent{Model: "fixture"},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text("And golang/tools?"))},
		})
		if err != nil || second.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("%s: stop=%+v err=%v", tc.name, second.Stop, err)
		}
		if n := omissions(second.Turn); n != 0 {
			t.Fatalf("%s: %d omissions", tc.name, n)
		}
		start := modelStarts(second.Turn)[0]
		if start.ToolSearch != dashi.ToolSearchModeProvider || len(start.LoadedTools) != 0 {
			t.Fatalf("%s: mode %q loaded %v", tc.name, start.ToolSearch, start.LoadedTools)
		}
		var req struct {
			Input []json.RawMessage `json:"input"`
			Tools []json.RawMessage `json:"tools"`
		}
		if err := json.Unmarshal([]byte((*sent)[1]), &req); err != nil {
			t.Fatal(err)
		}
		var resp struct {
			Steps []json.RawMessage `json:"steps"`
		}
		_ = json.Unmarshal([]byte(mcpSearchFixture), &resp)
		for i := range 2 {
			if !bytes.Equal(req.Input[i+1], resp.Steps[i]) {
				t.Fatalf("%s: replayed step %d = %s\nwant %s", tc.name, i, req.Input[i+1], resp.Steps[i])
			}
		}
		if !strings.Contains(string(req.Tools[0]), `"defer_loading":true`) ||
			string(req.Tools[len(req.Tools)-1]) != `{"type":"tool_search"}` {
			t.Fatalf("%s: tools %s", tc.name, req.Tools)
		}
	}
}

// A search that loaded deepwiki's tool drops when the next request keeps
// another deferred server but not deepwiki: Google would get a search
// result for a server it was not given. Without ProviderToolOmit,
// Prepare fails instead. With both servers, the pair is kept.
func TestInteractionsDropsSearchForRemovedMCPServer(t *testing.T) {
	url, _ := sequenceServer(t, mcpSearchFixture)
	endpoint := url + "/v1beta/interactions"
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{
		Provider: "google", APIKey: "test", Endpoint: endpoint,
		Models: map[string]llm.ModelInfo{"fixture": testModel(gemini.InteractionsAPI, endpoint)},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := func(name string) tool.Definition {
		s, err := gemini.NewMCPTool(gemini.MCPToolOptions{Name: name, URL: "https://example.com/" + name})
		if err != nil {
			t.Fatal(err)
		}
		s.Definition.DeferLoading = true
		return s.Definition
	}
	deepwiki, other := server("deepwiki"), server("other")
	ask := llm.UserMessage(llm.Text("What is golang/go?"))
	first, _, err := interactionsCall(t, client, llm.Input{
		Model: "fixture", Messages: []llm.Message{ask}, Tools: []tool.Definition{deepwiki, other},
	})
	if err != nil {
		t.Fatal(err)
	}
	next := func(policy llm.ProviderToolActivityPolicy, tools ...tool.Definition) (llm.Request, error) {
		return client.Prepare(t.Context(), llm.Input{
			Model:         "fixture",
			Tools:         tools,
			ContentPolicy: llm.ContentPolicy{ForeignProviderToolActivity: policy},
			Messages:      []llm.Message{ask, first.Message, llm.UserMessage(llm.Text("And golang/tools?"))},
		})
	}
	searchOmissions := func(request llm.Request) int {
		n := 0
		for _, c := range request.Snapshot().ContentChanges {
			if c.Action == llm.ContentChangeOmitProviderToolActivity {
				n++
			}
		}
		return n
	}

	kept, err := next(llm.ProviderToolOmit, deepwiki, other)
	if err != nil {
		t.Fatal(err)
	}
	if n := searchOmissions(kept); n != 0 || !strings.Contains(string(kept.Body()), `"tool_search_result"`) {
		t.Fatalf("both servers: %d omissions, body %s", n, kept.Body())
	}
	dropped, err := next(llm.ProviderToolOmit, other)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(dropped.Body()), `"tool_search_result"`) || searchOmissions(dropped) < 2 {
		t.Fatalf("deepwiki removed: %d omissions, body %s", searchOmissions(dropped), dropped.Body())
	}
	if _, err := next("", other); err == nil || !strings.Contains(err.Error(), "deepwiki:ask_wiki_question") {
		t.Fatalf("deepwiki removed, no omit policy: err = %v", err)
	}
}

// A tool that returns structured content leaves result without text; the
// text comes from call_tool_result_json.
func TestInteractionsMCPResultTextFromCallToolResult(t *testing.T) {
	fixture := `{"status":"completed","object":"interaction","model":"m","steps":[` +
		`{"type":"mcp_server_tool_call","id":"c1","name":"weather_service:get_weather","server_name":"weather_service","arguments":{"city":"Paris"}},` +
		`{"type":"mcp_server_tool_result","call_id":"c1","name":"weather_service:get_weather","server_name":"weather_service","result":{"call_tool_result_json":"{\"content\":[{\"type\":\"text\",\"text\":\"18 C\"}],\"structuredContent\":{\"temp_c\":18}}","structured_content":{"temp_c":18}}},` +
		`{"type":"model_output","content":[{"type":"text","text":"It is 18 C."}]}]}`
	_, client := newInteractionsServer(t, 200, fixture)
	input := hello("gemini-4-hydrogen", false)
	input.Tools = []tool.Definition{weatherServer(t, gemini.MCPToolOptions{})}
	result, _, err := interactionsCall(t, client, input)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range result.Message.Content {
		if r := part.ProviderToolResult; r != nil {
			if r.IsError || len(r.Output) != 1 || r.Output[0].Text.Text != "18 C" {
				t.Fatalf("result = %+v", r)
			}
			return
		}
	}
	t.Fatal("no provider tool result")
}

// A Vertex gemini.New client also names NewInteractions.
func TestGenerateContentVertexRefusesMCPTool(t *testing.T) {
	client, err := gemini.New(gemini.Config{Vertex: true, Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	input := hello("gemini-4-hydrogen", false)
	input.Tools = []tool.Definition{weatherServer(t, gemini.MCPToolOptions{})}
	if _, err := client.Prepare(t.Context(), input); err == nil || !strings.Contains(err.Error(), "NewInteractions") {
		t.Fatalf("err = %v", err)
	}
}
