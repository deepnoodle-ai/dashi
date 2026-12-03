package gemini_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/catalog"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

// The Interactions client runs Dashi's tool search for a model without
// Google's: the request holds the tools that are not deferred and
// dashi_search_tools, and no deferred tool. A loaded-tools message in
// history never reaches Google.
func TestInteractionsRunsDashiToolSearch(t *testing.T) {
	server, client := newInteractionsServer(t, 200, "text.json")
	noop := func(context.Context, tool.Call, struct {
		ID string `json:"id"`
	}) (tool.Outcome, error) {
		return tool.Succeeded("ok"), nil
	}
	lookup, _ := tool.Func("lookup", "Look up an account.", noop)
	refund, _ := tool.Func("refund", "Refund an order. Only on request.", noop)
	runner := dashi.Runner{Client: client, Tools: tool.Join(tool.List{lookup}, tool.DeferLoading(tool.List{refund}))}
	out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "gemini-3.1-flash-lite"},
		Input: []llm.Message{llm.UserMessage(llm.Text("hello"))},
	})
	if err != nil || out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop=%+v err=%v", out.Stop, err)
	}
	body := string(server.body)
	for _, want := range []string{`"lookup"`, `"` + dashi.SearchToolsTool + `"`, "refund: Refund an order."} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %s: %s", want, body)
		}
	}
	if strings.Contains(body, `"refund"`) || strings.Contains(body, "defer_loading") {
		t.Errorf("body sends a deferred tool: %s", body)
	}

	request, err := client.Prepare(t.Context(), llm.Input{
		Model: "gemini-3.1-flash-lite",
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("hello")),
			llm.AssistantMessage(llm.Text("hi")),
			llm.LoadedToolsMessage([]string{"refund"}),
			llm.UserMessage(llm.Text("thanks")),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent := string(request.Body()); strings.Contains(sent, "refund") || strings.Contains(sent, "loaded") || !strings.Contains(sent, "thanks") || strings.Contains(sent, `"content":[]`) {
		t.Fatalf("loaded-tools message reached the request: %s", sent)
	}
}

// A model without Google's tool search gets a direct caller's deferred
// tool in full, and the request names it.
func TestInteractionsSendsDeferredToolsInFull(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "text.json")
	request, err := client.Prepare(t.Context(), llm.Input{
		Model:    "gemini-3.1-flash-lite",
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
		Tools:    []tool.Definition{deferredRefund},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := string(request.Body())
	if got := request.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"refund"}) ||
		!strings.Contains(body, `"refund"`) || strings.Contains(body, "defer") || strings.Contains(body, "tool_search") {
		t.Fatalf("ignored %v body %s", got, body)
	}
}

var deferredRefund = tool.Definition{
	Name:         "refund",
	Description:  "Refund an order. Use only when the customer asks for their money back.",
	Schema:       json.RawMessage(`{"type":"object"}`),
	DeferLoading: true,
}

// A model the catalog marks defers function tools behind Google's
// tool_search, sent last, with Dashi's short description where it is
// shorter. A provider tool cannot be deferred and goes in full.
func TestInteractionsDefersToolsBehindToolSearch(t *testing.T) {
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{Provider: "google", APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	info, _ := client.ModelInfo("gemini-3.8-flash")
	if info.Capabilities.Features[llm.FeatureToolSearch] != llm.SupportSupported {
		t.Fatal("gemini-3.8-flash should have tool search on Interactions")
	}
	short := deferredRefund
	short.Name, short.Description = "lookup", "Look up an account."
	google := gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{}).Definition
	google.DeferLoading = true
	request, err := client.Prepare(t.Context(), llm.Input{
		Model:    "gemini-3.8-flash",
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
		Tools:    []tool.Definition{weatherTool, deferredRefund, short, google},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(request.Body(), &body); err != nil || len(body.Tools) != 5 {
		t.Fatalf("body %s", request.Body())
	}
	weather, refund, lookup, last := body.Tools[0], body.Tools[1], body.Tools[2], body.Tools[4]
	if _, ok := weather["defer_loading"]; ok || refund["defer_loading"] != true ||
		refund["short_description"] != "Refund an order." || lookup["defer_loading"] != true ||
		lookup["short_description"] != nil || last["type"] != "tool_search" || len(last) != 1 {
		t.Fatalf("tools %v", body.Tools)
	}
	if got := request.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"google_search"}) {
		t.Fatalf("ignored %v", got)
	}
}

// Google documents its tool search for the Gemini API only, so on Vertex
// a configured claim is reported unsupported and deferred tools go in
// full.
func TestInteractionsVertexHasNoToolSearch(t *testing.T) {
	const endpoint = "https://aiplatform.googleapis.com/v1/projects/proj/locations/global/interactions"
	vertex, err := gemini.NewInteractions(gemini.InteractionsConfig{
		Vertex: true, Project: "proj", Location: "global",
		Models: map[string]llm.ModelInfo{"gemini-3.8-flash": catalogModel(t, endpoint)},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := vertex.ModelInfo("gemini-3.8-flash")
	if s := got.Capabilities.Features[llm.FeatureToolSearch]; s != llm.SupportUnsupported {
		t.Fatalf("tool search = %q, want unsupported", s)
	}
	request, err := vertex.Prepare(t.Context(), llm.Input{
		Model:    "gemini-3.8-flash",
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
		Tools:    []tool.Definition{deferredRefund},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := string(request.Body())
	if ignored := request.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(ignored, []string{"refund"}) ||
		!strings.Contains(body, `"refund"`) || strings.Contains(body, "defer") || strings.Contains(body, "tool_search") {
		t.Fatalf("ignored %v body %s", ignored, body)
	}

	// A catalog model on Vertex, with no configured knowledge, agrees.
	plain, err := gemini.NewInteractions(gemini.InteractionsConfig{Vertex: true, Project: "proj", Location: "global"})
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := plain.ModelInfo("gemini-3.8-flash"); info.Capabilities.Features[llm.FeatureToolSearch] == llm.SupportSupported {
		t.Fatal("catalog model on Vertex reports tool search")
	}
}

// catalogModel is the catalog's gemini-3.8-flash bound to endpoint, with
// its tool search claim.
func catalogModel(t *testing.T, endpoint string) llm.ModelInfo {
	t.Helper()
	entry, ok := catalog.Find("google", "gemini-3.8-flash")
	if !ok {
		t.Fatal("no catalog entry for gemini-3.8-flash")
	}
	info, err := entry.Bind(gemini.InteractionsAPI, endpoint)
	if err != nil || info.Capabilities.Features[llm.FeatureToolSearch] != llm.SupportSupported {
		t.Fatalf("bind: %v %v", err, info.Capabilities.Features)
	}
	return info
}

// searchTools offers get_time in full and four tools deferred, as in the
// recorded fixtures; ran collects the tools that ran.
func searchTools(t *testing.T, ran *[]string) tool.Toolset {
	t.Helper()
	newTool := func(name string) tool.Tool {
		f, err := tool.Func(name, name+" tool.", func(_ context.Context, call tool.Call, _ struct {
			City string `json:"city"`
		}) (tool.Outcome, error) {
			*ran = append(*ran, call.Name)
			return tool.Succeeded(`{"temp_c": 18}`), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	var deferred tool.List
	for _, name := range []string{"get_weather", "get_forecast", "refund_order", "convert_currency"} {
		deferred = append(deferred, newTool(name))
	}
	return tool.Join(tool.List{newTool("get_time")}, tool.DeferLoading(deferred))
}

// sequenceServer answers each request with the next response and records
// every request body.
func sequenceServer(t *testing.T, responses ...string) (string, *[]string) {
	t.Helper()
	var sent []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		next := responses[min(len(sent), len(responses))-1]
		if strings.HasSuffix(next, ".txt") {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		_, _ = w.Write(readFixture(t, next))
	}))
	t.Cleanup(server.Close)
	return server.URL, &sent
}

func modelStarts(turn dashi.Turn) []*dashi.ModelFact {
	var starts []*dashi.ModelFact
	for _, s := range turn.Steps {
		if s.Kind == dashi.StepModelCallStarted {
			starts = append(starts, s.Model)
		}
	}
	return starts
}

func omissions(turn dashi.Turn) int {
	n := 0
	for _, start := range modelStarts(turn) {
		for _, c := range start.ContentChanges {
			if c.Action == llm.ContentChangeOmitProviderToolActivity {
				n++
			}
		}
	}
	return n
}

// testModel is model knowledge for a fixture model with provider tool
// search on api.
func testModel(api, endpoint string) llm.ModelInfo {
	return llm.ModelInfo{
		Capabilities: llm.Capabilities{Features: map[llm.Feature]llm.Support{
			llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
			llm.FeatureMaxTokens: llm.SupportSupported, llm.FeatureToolSearch: llm.SupportSupported,
		}},
		Evidence: llm.ModelEvidence{
			Model: "fixture", API: api, Endpoint: endpoint, Owner: "test",
			Source: "tool search fixture", Method: llm.EvidenceFixture,
			QualifiedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		},
	}
}

// Gemini runs tool search itself: the recorded search (testdata,
// gemini-3.8-flash, 2026-12-02) loads get_weather, which runs; the next
// call replays the search steps unchanged with their signatures, and the
// search's prompt counts as input. A later Turn on Anthropic or OpenAI
// drops the search and keeps get_weather deferred, since the history
// calls it.
func TestInteractionsToolSearchRunsAndHandsOff(t *testing.T) {
	{
		const fixture = "tool-search.json"
		url, sent := sequenceServer(t, fixture, "text.json")
		client, err := gemini.NewInteractions(gemini.InteractionsConfig{
			Provider: "google", APIKey: "test", Endpoint: url + "/v1beta/interactions",
			Models: map[string]llm.ModelInfo{"fixture": testModel(gemini.InteractionsAPI, url+"/v1beta/interactions")},
		})
		if err != nil {
			t.Fatal(err)
		}
		var ran []string
		tools := searchTools(t, &ran)
		out, err := (&dashi.Runner{Client: client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent: dashi.Agent{Model: "fixture"},
			Input: []llm.Message{llm.UserMessage(llm.Text("What's the weather in Paris right now? Use a tool."))},
		})
		if err != nil || out.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("stop=%+v err=%v", out.Stop, err)
		}
		const loaded = "get_weather"
		starts := modelStarts(out.Turn)
		if len(starts) != 2 || starts[0].ToolSearch != dashi.ToolSearchModeProvider ||
			!slices.Equal(starts[1].LoadedTools, []string{loaded}) || !slices.Equal(ran, []string{loaded}) {
			t.Fatalf("starts=%d ran=%v loaded=%v", len(starts), ran, starts[len(starts)-1].LoadedTools)
		}
		first, second := (*sent)[0], (*sent)[1]
		for _, want := range []string{`"defer_loading":true`, `{"type":"tool_search"}`} {
			if !strings.Contains(first, want) {
				t.Fatalf("first request lacks %s: %s", want, first)
			}
		}
		// The search steps go back as Google sent them, signatures intact.
		var resp struct {
			Steps []json.RawMessage `json:"steps"`
		}
		var req struct {
			Input []json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal([]byte(second), &req); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(readFixture(t, fixture), &resp)
		for i := range 2 {
			if !bytes.Equal(req.Input[i+1], resp.Steps[i]) {
				t.Fatalf("replayed step %d = %s\nwant %s", i, req.Input[i+1], resp.Steps[i])
			}
		}
		if !strings.Contains(second, `"defer_loading":true`) || !strings.Contains(second, `{"type":"tool_search"}`) {
			t.Fatalf("second request dropped the search tool: %s", second)
		}
		// 261 prompt tokens plus 452 for the search's own prompt.
		finished := out.Turn.Steps[slices.IndexFunc(out.Turn.Steps, func(s dashi.Step) bool {
			return s.Kind == dashi.StepModelCallFinished
		})]
		if usage := finished.Model.Result.Usage; usage == nil || usage.InputTokens != 713 || usage.ToolUseInputTokens != 452 {
			t.Fatalf("usage %+v", usage)
		}

		history, err := dashi.TurnMessages(out.Turn)
		if err != nil {
			t.Fatal(err)
		}
		next, nextSent := sequenceServer(t, `{"type":"message","id":"m","model":"served","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}]}`)
		claude, err := messages.New(messages.Config{
			Provider: "anthropic", APIKey: "test", Endpoint: next + "/v1/messages",
			Models: map[string]llm.ModelInfo{"fixture": testModel(messages.API, next+"/v1/messages")},
		})
		if err != nil {
			t.Fatal(err)
		}
		gptURL, gptSent := sequenceServer(t, `{"object":"response","id":"r","model":"served","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`)
		gpt, err := responses.New(responses.Config{
			Provider: "openai", APIKey: "test", Endpoint: gptURL + "/v1/responses",
			Models: map[string]llm.ModelInfo{"fixture": testModel(responses.API, gptURL+"/v1/responses")},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range []struct {
			name   string
			client llm.Client
			sent   *[]string
		}{{"anthropic", claude, nextSent}, {"openai", gpt, gptSent}} {
			result, err := (&dashi.Runner{Client: target.client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
				Agent:   dashi.Agent{Model: "fixture"},
				History: history,
				Input:   []llm.Message{llm.UserMessage(llm.Text("and in Rome?"))},
			})
			if err != nil || result.Stop.Kind != dashi.StopCompleted {
				t.Fatalf("%s: stop=%+v err=%v", target.name, result.Stop, err)
			}
			body := (*target.sent)[len(*target.sent)-1]
			if strings.Contains(body, "tool_search_call") || strings.Contains(body, "CAIS") ||
				!strings.Contains(body, `"defer_loading":true`) {
				t.Fatalf("%s handoff body %s", target.name, body)
			}
			if n := omissions(result.Turn); n != 2 {
				t.Fatalf("%s handoff recorded %d omissions, want the search pair", target.name, n)
			}
			// The history calls the loaded tool, so it stays deferred.
			if !strings.Contains(body, `"defer_loading":true,"description":"`+loaded) {
				t.Fatalf("%s: %s not deferred: %s", target.name, loaded, body)
			}
		}
	}
}

// A Turn whose search ran on Anthropic continues on Gemini: Anthropic's
// search blocks drop, the loaded tool stays deferred (the history calls
// it) with the rest behind Google's tool_search, and Anthropic's tool
// call carries Google's skip signature.
func TestInteractionsToolSearchFromAnthropic(t *testing.T) {
	claudeURL, _ := sequenceServer(t,
		`{"type":"message","id":"m1","model":"served","stop_reason":"tool_use","content":[
			{"type":"server_tool_use","id":"srvtoolu_1","name":"tool_search_tool_bm25","input":{"query":"weather"}},
			{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"get_weather"}]}},
			{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Paris"}}]}`,
		`{"type":"message","id":"m2","model":"served","stop_reason":"end_turn","content":[{"type":"text","text":"18 C."}]}`)
	claude, err := messages.New(messages.Config{
		Provider: "anthropic", APIKey: "test", Endpoint: claudeURL + "/v1/messages",
		Models: map[string]llm.ModelInfo{"fixture": testModel(messages.API, claudeURL+"/v1/messages")},
	})
	if err != nil {
		t.Fatal(err)
	}
	var ran []string
	tools := searchTools(t, &ran)
	out, err := (&dashi.Runner{Client: claude, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "fixture"},
		Input: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
	})
	if err != nil || out.Stop.Kind != dashi.StopCompleted || !slices.Equal(ran, []string{"get_weather"}) {
		t.Fatalf("stop=%+v err=%v ran=%v", out.Stop, err, ran)
	}
	history, err := dashi.TurnMessages(out.Turn)
	if err != nil {
		t.Fatal(err)
	}
	url, sent := sequenceServer(t, "text.json")
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{
		Provider: "google", APIKey: "test", Endpoint: url + "/v1beta/interactions",
		Models: map[string]llm.ModelInfo{"gemini-3.8-flash": catalogModel(t, url+"/v1beta/interactions")},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := (&dashi.Runner{Client: client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent:   dashi.Agent{Model: "gemini-3.8-flash"},
		History: history,
		Input:   []llm.Message{llm.UserMessage(llm.Text("and in Rome?"))},
	})
	if err != nil || result.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop=%+v err=%v", result.Stop, err)
	}
	body := (*sent)[0]
	for _, want := range []string{`{"type":"tool_search"}`, `"defer_loading":true`, `"signature":"skip_thought_signature_validator"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %s: %s", want, body)
		}
	}
	if strings.Contains(body, "srvtoolu") || omissions(result.Turn) != 2 {
		t.Fatalf("omissions %d body %s", omissions(result.Turn), body)
	}
	var req struct {
		Tools []map[string]any `json:"tools"`
	}
	_ = json.Unmarshal([]byte(body), &req)
	for _, f := range req.Tools {
		if f["name"] == "get_weather" && f["defer_loading"] != true {
			t.Fatalf("get_weather not deferred: %v", f)
		}
	}
}

// A streamed search assembles the same steps: the recorded stream
// (gemini-3.8-flash, 2026-12-02) loads refund_order and calls it.
func TestInteractionsStreamToolSearch(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "tool-search-stream.txt")
	input := hello("gemini-3.8-flash", true)
	input.Tools = []tool.Definition{{
		Name: "refund_order", Description: "Refund an order by ID.",
		Schema: json.RawMessage(`{"type":"object"}`), DeferLoading: true,
	}}
	result, _, err := interactionsCall(t, client, input)
	if err != nil {
		t.Fatal(err)
	}
	parts := result.Message.Content
	if len(parts) != 4 || parts[0].ProviderToolUse == nil || parts[0].ProviderToolUse.Name != "tool_search" ||
		parts[1].ProviderToolResult == nil || !slices.Equal(parts[1].ProviderToolResult.LoadedTools, []string{"refund_order"}) ||
		parts[3].ToolCall == nil || parts[3].ToolCall.Name != "refund_order" {
		t.Fatalf("content %+v", parts)
	}
	if !strings.Contains(string(parts[1].Replay.Raw), `"signature":"CAIS`) || len(result.Usage.Requests) != 0 {
		t.Fatalf("replay %s requests %v", parts[1].Replay.Raw, result.Usage.Requests)
	}
}
