package gemini_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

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

// The MCP tool is never deferred behind Google's tool search: a deferred
// copy goes in full and is reported (tool search R-5).
func TestInteractionsMCPToolIsNotDeferred(t *testing.T) {
	client := newInteractionsClient(t, gemini.InteractionsConfig{APIKey: "test"})
	server := weatherServer(t, gemini.MCPToolOptions{})
	server.DeferLoading = true
	input := hello("gemini-3.8-flash", false)
	input.Tools = []tool.Definition{weatherTool, server}
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(request.Body()), "defer_loading") || strings.Contains(string(request.Body()), `"tool_search"`) {
		t.Fatalf("body = %s", request.Body())
	}
	if got := request.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"mcp:weather_service"}) {
		t.Fatalf("ignored = %v", got)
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
