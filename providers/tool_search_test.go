package providers_test

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/catalog"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/deepinfra"
	"github.com/deepnoodle-ai/dashi/providers/grok"
	"github.com/deepnoodle-ai/dashi/providers/meta"
	"github.com/deepnoodle-ai/dashi/providers/mistral"
	"github.com/deepnoodle-ai/dashi/providers/ollama"
	"github.com/deepnoodle-ai/dashi/providers/openai/completions"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/providers/openrouter"
	"github.com/deepnoodle-ai/dashi/tool"
)

const (
	completionsOK = `{"model":"served","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
	responsesOK   = `{"object":"response","id":"r","model":"served","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`
	messagesOK    = `{"type":"message","id":"m","model":"served","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}]}`
)

// Every provider without its own tool search in the catalog runs Dashi's:
// the request holds the tools that are not deferred and
// dashi_search_tools, and no deferred tool or defer flag.
func TestEveryProviderRunsDashiSearch(t *testing.T) {
	adjust := llm.CapabilityAdjust
	tests := []struct {
		name, response string
		new            func(url string) (llm.Client, error)
	}{
		{"anthropic", messagesOK, func(url string) (llm.Client, error) {
			return messages.New(messages.Config{Provider: "anthropic", APIKey: "test", Endpoint: url, CapabilityPolicy: adjust})
		}},
		{"openai-responses", responsesOK, func(url string) (llm.Client, error) {
			return responses.New(responses.Config{Provider: "openai", APIKey: "test", Endpoint: url, CapabilityPolicy: adjust})
		}},
		{"openai-completions", completionsOK, func(url string) (llm.Client, error) {
			return completions.New(completions.Config{Provider: "openai", APIKey: "test", Endpoint: url, CapabilityPolicy: adjust})
		}},
		{"deepinfra", completionsOK, func(url string) (llm.Client, error) {
			return deepinfra.New(deepinfra.Config{Endpoint: url, APIKey: "test", CapabilityPolicy: adjust})
		}},
		{"mistral", completionsOK, func(url string) (llm.Client, error) {
			return mistral.New(mistral.Config{Endpoint: url, APIKey: "test", CapabilityPolicy: adjust})
		}},
		{"openrouter", completionsOK, func(url string) (llm.Client, error) {
			return openrouter.New(openrouter.Config{Endpoint: url, APIKey: "test", CapabilityPolicy: adjust})
		}},
		{"ollama", messagesOK, func(url string) (llm.Client, error) {
			return ollama.New(ollama.Config{Endpoint: url, CapabilityPolicy: adjust})
		}},
		{"grok", responsesOK, func(url string) (llm.Client, error) {
			return grok.New(grok.Config{Endpoint: url, APIKey: "test", CapabilityPolicy: adjust})
		}},
		{"meta", responsesOK, func(url string) (llm.Client, error) {
			return meta.New(meta.Config{Endpoint: url, APIKey: "test", CapabilityPolicy: adjust})
		}},
	}
	noop := func(context.Context, tool.Call, struct {
		ID string `json:"id"`
	}) (tool.Outcome, error) {
		return tool.Succeeded("ok"), nil
	}
	lookup, _ := tool.Func("lookup", "Look up an account.", noop)
	refund, _ := tool.Func("refund", "Refund an order. Only on request.", noop)
	weather, _ := tool.Func("get_weather", "Current weather for a city.", noop)
	tools := tool.Join(tool.List{lookup}, tool.DeferLoading(tool.List{refund, weather}))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sent []byte
			server := serve(t, func(w http.ResponseWriter, r *http.Request) {
				sent, _ = io.ReadAll(r.Body)
				io.WriteString(w, tt.response)
			})
			client, err := tt.new(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			runner := dashi.Runner{Client: client, Tools: tools}
			out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
				Agent: dashi.Agent{Model: "requested"},
				Input: []llm.Message{llm.UserMessage(llm.Text("hello"))},
			})
			if err != nil || out.Stop.Kind != dashi.StopCompleted {
				t.Fatalf("stop=%+v err=%v", out.Stop, err)
			}
			body := string(sent)
			for _, want := range []string{`"lookup"`, `"` + dashi.SearchToolsTool + `"`, "refund: Refund an order."} {
				if !strings.Contains(body, want) {
					t.Errorf("body lacks %s: %s", want, body)
				}
			}
			if strings.Contains(body, `"refund"`) || strings.Contains(body, "defer_loading") {
				t.Errorf("body sends a deferred tool: %s", body)
			}
			for _, s := range out.Turn.Steps {
				if s.Kind == dashi.StepModelCallStarted && s.Model.ToolSearch != dashi.ToolSearchModeDashi {
					t.Errorf("mode %q", s.Model.ToolSearch)
				}
			}
		})
	}
}

// An Anthropic tool search result is provider tool activity, not unknown
// content, so a history that holds one moves to another provider with the
// search omitted and recorded.
func TestAnthropicToolSearchHistoryHandsOff(t *testing.T) {
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"type":"message","id":"m","model":"served","stop_reason":"end_turn","content":[
			{"type":"server_tool_use","id":"srvtoolu_1","name":"tool_search_tool_bm25","input":{"query":"weather"}},
			{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"get_weather"}]}},
			{"type":"text","text":"Sunny."}]}`)
	})
	claude := newMessages(t, messages.Config{Provider: "anthropic", APIKey: "test", Endpoint: server.URL, CapabilityPolicy: llm.CapabilityAdjust})
	req, err := claude.Prepare(t.Context(), modelInput())
	if err != nil {
		t.Fatal(err)
	}
	result, err := claude.Send(t.Context(), llm.Call{Request: req})
	if err != nil {
		t.Fatal(err)
	}
	if result.Message.Content[1].ProviderToolResult == nil ||
		!slices.Equal(result.Message.Content[1].ProviderToolResult.LoadedTools, []string{"get_weather"}) {
		t.Fatalf("decoded %+v", result.Message.Content[1])
	}
	history := []llm.Message{
		llm.UserMessage(llm.Text("weather?")),
		result.Message,
		llm.UserMessage(llm.Text("thanks")),
	}
	// Same origin, the loaded tool offered: the search blocks replay
	// unchanged.
	weather := []tool.Definition{{Name: "get_weather", Description: "Weather.", Schema: json.RawMessage(`{"type":"object"}`)}}
	again, err := claude.Prepare(t.Context(), llm.Input{Model: "requested", Messages: history, Tools: weather})
	if err != nil {
		t.Fatal(err)
	}
	// Without it, Anthropic would reject the search's reference, so Prepare
	// fails first.
	if _, err := claude.Prepare(t.Context(), llm.Input{Model: "requested", Messages: history}); err == nil {
		t.Fatal("same-origin replay accepted a search for a tool not offered")
	}
	if !strings.Contains(string(again.Body()), `"tool_search_tool_result"`) {
		t.Fatalf("same-origin replay dropped the search: %s", again.Body())
	}
	gpt := newResponses(t, responses.Config{Provider: "openai", APIKey: "test", Endpoint: server.URL, CapabilityPolicy: llm.CapabilityAdjust})
	moved, err := gpt.Prepare(t.Context(), llm.Input{
		Model:         "requested",
		Messages:      history,
		ContentPolicy: llm.ContentPolicy{ForeignProviderToolActivity: llm.ProviderToolOmit},
	})
	if err != nil {
		t.Fatal(err)
	}
	omitted := 0
	for _, c := range moved.Snapshot().ContentChanges {
		if c.Action == llm.ContentChangeOmitProviderToolActivity {
			omitted++
		}
	}
	var body map[string]json.RawMessage
	_ = json.Unmarshal(moved.Body(), &body)
	if omitted != 2 || strings.Contains(string(body["input"]), "tool_search") {
		t.Fatalf("omitted=%d body=%s", omitted, moved.Body())
	}
}

// Anthropic runs tool search itself for a model the catalog marks: the
// request defers tools and offers the search tool, the recorded search
// (testdata, claude-haiku-5-5, 2026-12-02) loads tools and calls one, the
// next call replays the search, and a later Turn on OpenAI Responses keeps
// the loaded tools in full and drops the search.
func TestAnthropicProviderToolSearchRunsAndHandsOff(t *testing.T) {
	fixture, err := os.ReadFile("anthropic/messages/testdata/tool-search-bm25.json")
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		switch {
		case strings.Contains(r.URL.Path, "responses"):
			io.WriteString(w, responsesOK)
		case len(sent) == 1:
			w.Write(fixture)
		default:
			io.WriteString(w, messagesOK)
		}
	})
	endpoint := server.URL + "/v1/messages"
	claude := newMessages(t, messages.Config{
		Provider: "anthropic", APIKey: "test", Endpoint: endpoint,
		Models: map[string]llm.ModelInfo{"fixture": {
			Capabilities: llm.Capabilities{Features: map[llm.Feature]llm.Support{
				llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
				llm.FeatureMaxTokens: llm.SupportSupported, llm.FeatureToolSearch: llm.SupportSupported,
			}},
			Evidence: llm.ModelEvidence{
				Model: "fixture", API: messages.API, Endpoint: endpoint, Owner: "test",
				Source: "tool search fixture", Method: llm.EvidenceFixture,
				QualifiedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			},
		}},
	})
	type args struct {
		Value string `json:"value"`
	}
	var ran []string
	var deferred tool.List
	for _, name := range []string{"get_weather", "get_rate", "refund_order", "track_order", "list_coupons", "get_stock"} {
		f, err := tool.Func(name, name+" tool.", func(_ context.Context, call tool.Call, _ args) (tool.Outcome, error) {
			ran = append(ran, call.Name)
			return tool.Succeeded("Sunny."), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		deferred = append(deferred, f)
	}
	hours, _ := tool.Func("shop_hours", "Opening hours.", func(context.Context, tool.Call, args) (tool.Outcome, error) {
		return tool.Succeeded("9 to 5."), nil
	})
	tools := tool.Join(tool.List{hours}, tool.DeferLoading(deferred))
	out, err := (&dashi.Runner{Client: claude, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "fixture"},
		Input: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
	})
	if err != nil || out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop=%+v err=%v", out.Stop, err)
	}
	loaded := []string{"get_weather", "refund_order", "list_coupons", "get_stock", "track_order"}
	var starts []*dashi.ModelFact
	for _, s := range out.Turn.Steps {
		if s.Kind == dashi.StepModelCallStarted {
			starts = append(starts, s.Model)
		}
	}
	if len(starts) != 2 || starts[0].ToolSearch != dashi.ToolSearchModeProvider ||
		!slices.Equal(starts[1].LoadedTools, loaded) || !slices.Equal(ran, []string{"get_weather"}) {
		t.Fatalf("starts=%d ran=%v", len(starts), ran)
	}
	for _, want := range []string{`"defer_loading":true`, `"tool_search_tool_bm25_20251119"`} {
		if !strings.Contains(sent[0], want) {
			t.Fatalf("first request lacks %s: %s", want, sent[0])
		}
	}
	if !strings.Contains(sent[1], `"srvtoolu_01TGjMKAUh99CDZGQ496Tye3"`) {
		t.Fatalf("second request dropped the search: %s", sent[1])
	}

	history, err := dashi.TurnMessages(out.Turn)
	if err != nil {
		t.Fatal(err)
	}
	gpt := newResponses(t, responses.Config{Provider: "openai", APIKey: "test", Endpoint: server.URL + "/v1/responses", CapabilityPolicy: llm.CapabilityAdjust})
	next, err := (&dashi.Runner{Client: gpt, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent:   dashi.Agent{Model: "requested"},
		History: history,
		Input:   []llm.Message{llm.UserMessage(llm.Text("and in Rome?"))},
	})
	if err != nil || next.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("handoff stop=%+v err=%v", next.Stop, err)
	}
	body := sent[len(sent)-1]
	if strings.Contains(body, "srvtoolu_") || strings.Contains(body, "defer_loading") ||
		!strings.Contains(body, `"name":"get_weather"`) || !strings.Contains(body, dashi.SearchToolsTool) {
		t.Fatalf("handoff body %s", body)
	}
	var omitted int
	for _, s := range next.Turn.Steps {
		if s.Kind == dashi.StepModelCallStarted && s.Model.LoadedTools != nil &&
			!slices.Equal(s.Model.LoadedTools, loaded) {
			t.Fatalf("handoff loaded %v", s.Model.LoadedTools)
		}
		if s.Kind == dashi.StepModelCallStarted {
			for _, c := range s.Model.ContentChanges {
				if c.Action == llm.ContentChangeOmitProviderToolActivity {
					omitted++
				}
			}
		}
	}
	if omitted != 2 {
		t.Fatalf("handoff recorded %d omissions, want the search pair", omitted)
	}
}

// A direct caller's deferred tools reach a destination without tool
// search in full, and the request names them.
func TestDeferLoadingIgnoredForDirectCallers(t *testing.T) {
	client, err := completions.New(completions.Config{Provider: "openai", APIKey: "test", Endpoint: "https://fixture.test/v1/chat/completions", CapabilityPolicy: llm.CapabilityAdjust})
	if err != nil {
		t.Fatal(err)
	}
	input := modelInput()
	input.Tools = []tool.Definition{{Name: "refund", Description: "Refund.", Schema: json.RawMessage(`{"type":"object"}`), DeferLoading: true}}
	req, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if got := req.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"refund"}) ||
		strings.Contains(string(req.Body()), "defer_loading") {
		t.Fatalf("ignored %v body %s", got, req.Body())
	}
}

// openAISearchClient is a Responses client at endpoint whose model
// "fixture" has OpenAI's tool search.
func openAISearchClient(t *testing.T, endpoint string) *responses.Client {
	return responsesSearchClient(t, "openai", endpoint)
}

// responsesSearchClient is a Responses client for provider whose model
// "fixture" supports provider tool search.
func responsesSearchClient(t *testing.T, provider, endpoint string) *responses.Client {
	return newResponses(t, responses.Config{
		Provider: provider, APIKey: "test", Endpoint: endpoint,
		Models: map[string]llm.ModelInfo{"fixture": {
			Capabilities: llm.Capabilities{Features: map[llm.Feature]llm.Support{
				llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
				llm.FeatureMaxTokens: llm.SupportSupported, llm.FeatureToolSearch: llm.SupportSupported,
			}},
			Evidence: llm.ModelEvidence{
				Model: "fixture", API: responses.API, Endpoint: endpoint, Owner: "test",
				Source: "tool search fixture", Method: llm.EvidenceFixture,
				QualifiedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			},
		}},
	})
}

// fixtureSearchTools offers shop_hours in full and the fixtures' six
// tools deferred; ran collects the tools that ran.
func fixtureSearchTools(t *testing.T, ran *[]string) tool.Toolset {
	type args struct {
		Value string `json:"value"`
	}
	var deferred tool.List
	for _, name := range []string{"get_weather", "get_rate", "refund_order", "track_order", "list_coupons", "get_stock"} {
		f, err := tool.Func(name, name+" tool.", func(_ context.Context, call tool.Call, _ args) (tool.Outcome, error) {
			*ran = append(*ran, call.Name)
			return tool.Succeeded("Sunny."), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		deferred = append(deferred, f)
	}
	hours, _ := tool.Func("shop_hours", "Opening hours.", func(context.Context, tool.Call, args) (tool.Outcome, error) {
		return tool.Succeeded("9 to 5."), nil
	})
	return tool.Join(tool.List{hours}, tool.DeferLoading(deferred))
}

// omissions counts the provider tool activity the Turn's model calls
// dropped.
func omissions(turn dashi.Turn) int {
	n := 0
	for _, s := range turn.Steps {
		if s.Kind == dashi.StepModelCallStarted {
			for _, c := range s.Model.ContentChanges {
				if c.Action == llm.ContentChangeOmitProviderToolActivity {
					n++
				}
			}
		}
	}
	return n
}

// OpenAI runs tool search itself for a model marked with it: the request
// defers tools and offers tool_search, the recorded search (testdata,
// gpt-6-luna, 2026-12-02) loads get_weather, which runs, the next call
// replays the search items, and a later Turn on Anthropic (Dashi search)
// keeps get_weather in full and drops the search.
func TestOpenAIProviderToolSearchRunsAndHandsOff(t *testing.T) {
	fixture, err := os.ReadFile("openai/responses/testdata/tool-search.json")
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		switch {
		case strings.Contains(r.URL.Path, "messages"):
			io.WriteString(w, messagesOK)
		case len(sent) == 1:
			w.Write(fixture)
		default:
			io.WriteString(w, responsesOK)
		}
	})
	var ran []string
	tools := fixtureSearchTools(t, &ran)
	gpt := openAISearchClient(t, server.URL+"/v1/responses")
	out, err := (&dashi.Runner{Client: gpt, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "fixture"},
		Input: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
	})
	if err != nil || out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop=%+v err=%v", out.Stop, err)
	}
	var starts []*dashi.ModelFact
	for _, s := range out.Turn.Steps {
		if s.Kind == dashi.StepModelCallStarted {
			starts = append(starts, s.Model)
		}
	}
	loaded := []string{"get_weather"}
	if len(starts) != 2 || starts[0].ToolSearch != dashi.ToolSearchModeProvider ||
		!slices.Equal(starts[1].LoadedTools, loaded) || !slices.Equal(ran, loaded) {
		t.Fatalf("starts=%d ran=%v", len(starts), ran)
	}
	for _, want := range []string{`"defer_loading":true`, `{"type":"tool_search"}`} {
		if !strings.Contains(sent[0], want) {
			t.Fatalf("first request lacks %s: %s", want, sent[0])
		}
	}
	for _, want := range []string{`"tsc_03480815957c2514016b10a2a0646887d29583151d998711bf"`, `"tool_search_output"`} {
		if !strings.Contains(sent[1], want) {
			t.Fatalf("second request dropped the search (%s): %s", want, sent[1])
		}
	}

	history, err := dashi.TurnMessages(out.Turn)
	if err != nil {
		t.Fatal(err)
	}
	claude := newMessages(t, messages.Config{Provider: "anthropic", APIKey: "test", Endpoint: server.URL + "/v1/messages", CapabilityPolicy: llm.CapabilityAdjust})
	next, err := (&dashi.Runner{Client: claude, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent:   dashi.Agent{Model: "requested"},
		History: history,
		Input:   []llm.Message{llm.UserMessage(llm.Text("and in Rome?"))},
	})
	if err != nil || next.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("handoff stop=%+v err=%v", next.Stop, err)
	}
	body := sent[len(sent)-1]
	if strings.Contains(body, "tsc_") || strings.Contains(body, "tool_search") ||
		strings.Contains(body, "defer_loading") || !strings.Contains(body, `"name":"get_weather"`) ||
		!strings.Contains(body, dashi.SearchToolsTool) {
		t.Fatalf("handoff body %s", body)
	}
	if n := omissions(next.Turn); n != 2 {
		t.Fatalf("handoff recorded %d omissions, want the search pair", n)
	}
}

// A Turn whose Anthropic search loaded tools continues on OpenAI with its
// own tool search: the Anthropic blocks drop, the tools they loaded go in
// full, and the rest stay deferred behind tool_search.
func TestAnthropicToolSearchHandsOffToOpenAIToolSearch(t *testing.T) {
	fixture, err := os.ReadFile("anthropic/messages/testdata/tool-search-bm25.json")
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		switch {
		case strings.Contains(r.URL.Path, "responses"):
			io.WriteString(w, responsesOK)
		case len(sent) == 1:
			w.Write(fixture)
		default:
			io.WriteString(w, messagesOK)
		}
	})
	endpoint := server.URL + "/v1/messages"
	claude := newMessages(t, messages.Config{
		Provider: "anthropic", APIKey: "test", Endpoint: endpoint,
		Models: map[string]llm.ModelInfo{"fixture": {
			Capabilities: llm.Capabilities{Features: map[llm.Feature]llm.Support{
				llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
				llm.FeatureMaxTokens: llm.SupportSupported, llm.FeatureToolSearch: llm.SupportSupported,
			}},
			Evidence: llm.ModelEvidence{
				Model: "fixture", API: messages.API, Endpoint: endpoint, Owner: "test",
				Source: "tool search fixture", Method: llm.EvidenceFixture,
				QualifiedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			},
		}},
	})
	var ran []string
	tools := fixtureSearchTools(t, &ran)
	out, err := (&dashi.Runner{Client: claude, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "fixture"},
		Input: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
	})
	if err != nil || out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop=%+v err=%v", out.Stop, err)
	}
	history, err := dashi.TurnMessages(out.Turn)
	if err != nil {
		t.Fatal(err)
	}
	gpt := openAISearchClient(t, server.URL+"/v1/responses")
	next, err := (&dashi.Runner{Client: gpt, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent:   dashi.Agent{Model: "fixture"},
		History: history,
		Input:   []llm.Message{llm.UserMessage(llm.Text("and in Rome?"))},
	})
	if err != nil || next.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("handoff stop=%+v err=%v", next.Stop, err)
	}
	var body struct {
		Tools []struct {
			Type         string `json:"type"`
			Name         string `json:"name"`
			DeferLoading bool   `json:"defer_loading"`
		} `json:"tools"`
	}
	raw := sent[len(sent)-1]
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, w := range body.Tools {
		name := cmp.Or(w.Name, w.Type)
		if w.DeferLoading {
			name += "(deferred)"
		}
		names = append(names, name)
	}
	// The Anthropic search loaded five tools; get_rate was not loaded.
	// get_weather, which the history calls, stays deferred in place.
	want := "shop_hours,get_weather(deferred),get_rate(deferred),refund_order,list_coupons,get_stock,track_order,tool_search"
	if got := strings.Join(names, ","); got != want || strings.Contains(raw, "srvtoolu_") {
		t.Fatalf("handoff tools %s, want %s; body %s", got, want, raw)
	}
	if n := omissions(next.Turn); n != 2 {
		t.Fatalf("handoff recorded %d omissions, want the search pair", n)
	}
}

// Only OpenAI Responses runs OpenAI's tool search; the same model on Chat
// Completions runs Dashi's. Meta runs its own; Grok runs Dashi's.
func TestToolSearchSupportByAPI(t *testing.T) {
	support := func(c llm.Client, model string) llm.Support {
		info, ok := c.ModelInfo(model)
		if !ok {
			t.Fatalf("%s %s unknown", c.Provider(), model)
		}
		return info.Capabilities.Features[llm.FeatureToolSearch]
	}
	gpt := newResponses(t, responses.Config{APIKey: "test"})
	chat, err := completions.New(completions.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if s := support(gpt, "gpt-5.4"); s != llm.SupportSupported {
		t.Fatalf("responses gpt-5.4: %q", s)
	}
	if s := support(chat, "gpt-5.4"); s != llm.SupportUnsupported {
		t.Fatalf("completions gpt-5.4: %q", s)
	}
	// Configured knowledge cannot claim it on Chat Completions either.
	const proxy = "https://proxy.example.test/v1/chat/completions"
	entry, _ := catalog.Find("openai", "gpt-5.4")
	bound, err := entry.Bind(responses.API, proxy)
	if err != nil {
		t.Fatal(err)
	}
	bound.Evidence.API = completions.API
	proxied, err := completions.New(completions.Config{
		Provider: "proxy", APIKey: "test", Endpoint: proxy,
		Models: map[string]llm.ModelInfo{"gpt-5.4": bound},
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := support(proxied, "gpt-5.4"); s != llm.SupportUnsupported {
		t.Fatalf("configured completions gpt-5.4: %q", s)
	}
	xai, err := grok.New(grok.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	muse, err := meta.New(meta.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	// xAI's tool search is for alpha users only (403, 2026-12-02).
	if s := support(xai, "grok-4.7"); s == llm.SupportSupported {
		t.Fatalf("grok: %q", s)
	}
	if s := support(muse, "muse-spark-1.3"); s != llm.SupportSupported {
		t.Fatalf("meta: %q", s)
	}
}

// Grok shares the Responses adapter, but xAI's tool search is for alpha
// users only (403), so even configured model knowledge that claims tool
// search gets Dashi's: no deferred tool or defer flag on the wire.
func TestGrokIgnoresConfiguredToolSearch(t *testing.T) {
	var sent []byte
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		io.WriteString(w, responsesOK)
	})
	endpoint := server.URL + "/v1/responses"
	claimed := responsesSearchClient(t, "openai", endpoint)
	info, _ := claimed.ModelInfo("fixture")
	client, err := grok.New(grok.Config{
		APIKey: "test", Endpoint: endpoint, CapabilityPolicy: llm.CapabilityAdjust,
		Models: map[string]llm.ModelInfo{"fixture": info},
	})
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := client.ModelInfo("fixture"); info.Capabilities.Features[llm.FeatureToolSearch] != llm.SupportUnsupported {
		t.Fatalf("grok tool search %q", info.Capabilities.Features[llm.FeatureToolSearch])
	}
	var ran []string
	out, err := (&dashi.Runner{Client: client, Tools: fixtureSearchTools(t, &ran)}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "fixture"},
		Input: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
	})
	if err != nil || out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop=%+v err=%v", out.Stop, err)
	}
	body := string(sent)
	if !strings.Contains(body, `"`+dashi.SearchToolsTool+`"`) ||
		strings.Contains(body, "defer_loading") || strings.Contains(body, `"tool_search"`) {
		t.Fatalf("grok body %s", body)
	}
	for _, s := range out.Turn.Steps {
		if s.Kind == dashi.StepModelCallStarted && s.Model.ToolSearch != dashi.ToolSearchModeDashi {
			t.Errorf("mode %q", s.Model.ToolSearch)
		}
	}
}

// A Responses client for an xAI endpoint under another provider name is
// still Grok: configured tool search is ignored and deferred tools go in
// full.
func TestXAIEndpointIgnoresConfiguredToolSearch(t *testing.T) {
	for _, endpoint := range []string{grok.DefaultEndpoint, grok.USEndpoint} {
		t.Run(endpoint, func(t *testing.T) {
			testXAIIgnoresToolSearch(t, endpoint)
		})
	}
}

func testXAIIgnoresToolSearch(t *testing.T, endpoint string) {
	t.Helper()
	claimed := responsesSearchClient(t, "openai", endpoint)
	info, _ := claimed.ModelInfo("fixture")
	client := newResponses(t, responses.Config{
		Provider: "xai-proxy", APIKey: "test", Endpoint: endpoint, CapabilityPolicy: llm.CapabilityAdjust,
		Models: map[string]llm.ModelInfo{"fixture": info},
	})
	input := modelInput()
	input.Model = "fixture"
	input.Tools = []tool.Definition{{Name: "refund", Description: "Refund.", Schema: json.RawMessage(`{"type":"object"}`), DeferLoading: true}}
	req, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if got := req.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"refund"}) ||
		strings.Contains(string(req.Body()), "defer_loading") {
		t.Fatalf("ignored %v body %s", got, req.Body())
	}
}

// metaSearchClient is a Meta client at endpoint whose model "fixture" has
// Meta's tool search.
func metaSearchClient(t *testing.T, endpoint string) *meta.Client {
	t.Helper()
	client, err := meta.New(meta.Config{
		APIKey: "test", Endpoint: endpoint,
		Models: map[string]llm.ModelInfo{"fixture": {
			Capabilities: llm.Capabilities{Features: map[llm.Feature]llm.Support{
				llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
				llm.FeatureMaxTokens: llm.SupportSupported, llm.FeatureToolSearch: llm.SupportSupported,
			}},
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

// Meta runs tool search itself: the request defers tools and offers
// tool_search, the recorded search (testdata, muse-ember-1.0, 2026-12-02)
// loads all six deferred tools, get_weather runs, and the next call
// replays the search items. A later Turn on Anthropic (Dashi search) or
// on OpenAI (its own search) drops Meta's search and sends the loaded
// tools in full, except get_weather, which the history calls.
func TestMetaProviderToolSearchRunsAndHandsOff(t *testing.T) {
	fixture, err := os.ReadFile("meta/testdata/tool-search.json")
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		switch {
		case strings.Contains(r.URL.Path, "messages"):
			io.WriteString(w, messagesOK)
		case len(sent) == 1:
			w.Write(fixture)
		default:
			io.WriteString(w, responsesOK)
		}
	})
	var ran []string
	tools := fixtureSearchTools(t, &ran)
	muse := metaSearchClient(t, server.URL+"/meta/v1/responses")
	out, err := (&dashi.Runner{Client: muse, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "fixture"},
		Input: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
	})
	if err != nil || out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop=%+v err=%v", out.Stop, err)
	}
	var starts []*dashi.ModelFact
	for _, s := range out.Turn.Steps {
		if s.Kind == dashi.StepModelCallStarted {
			starts = append(starts, s.Model)
		}
	}
	loaded := []string{"get_weather", "get_rate", "refund_order", "track_order", "list_coupons", "get_stock"}
	if len(starts) != 2 || starts[0].ToolSearch != dashi.ToolSearchModeProvider ||
		!slices.Equal(starts[1].LoadedTools, loaded) || !slices.Equal(ran, []string{"get_weather"}) {
		t.Fatalf("starts=%d ran=%v", len(starts), ran)
	}
	for _, want := range []string{`"defer_loading":true`, `{"type":"tool_search"}`} {
		if !strings.Contains(sent[0], want) {
			t.Fatalf("first request lacks %s: %s", want, sent[0])
		}
	}
	for _, want := range []string{`"tsc_call_c18e716f-bd5d-4d17-9b82-911f4b17dc9c"`, `"tool_search_output"`} {
		if !strings.Contains(sent[1], want) {
			t.Fatalf("second request dropped the search (%s): %s", want, sent[1])
		}
	}
	history, err := dashi.TurnMessages(out.Turn)
	if err != nil {
		t.Fatal(err)
	}
	claude := newMessages(t, messages.Config{Provider: "anthropic", APIKey: "test", Endpoint: server.URL + "/v1/messages", CapabilityPolicy: llm.CapabilityAdjust})
	gpt := openAISearchClient(t, server.URL+"/openai/v1/responses")
	for _, next := range []struct {
		name   string
		client llm.Client
		model  string
	}{{"anthropic", claude, "requested"}, {"openai", gpt, "fixture"}} {
		result, err := (&dashi.Runner{Client: next.client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent:   dashi.Agent{Model: next.model},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text("and in Rome?"))},
		})
		if err != nil || result.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("%s: stop=%+v err=%v", next.name, result.Stop, err)
		}
		body := sent[len(sent)-1]
		// Every deferred tool was loaded, so all go in full but
		// get_weather: OpenAI keeps it deferred (the history calls it) and
		// offers its search; Anthropic's model here runs Dashi search.
		deferred := 0
		if next.name == "openai" {
			deferred = 1
		}
		if strings.Contains(body, "tsc_") || strings.Count(body, `"defer_loading":true`) != deferred ||
			(deferred == 1) != strings.Contains(body, `{"type":"tool_search"}`) ||
			(deferred == 1) != strings.Contains(body, `"defer_loading":true,"description":"get_weather tool."`) ||
			!strings.Contains(body, `"name":"get_stock"`) {
			t.Fatalf("%s handoff body %s", next.name, body)
		}
		if n := omissions(result.Turn); n != 2 {
			t.Fatalf("%s handoff recorded %d omissions, want the search pair", next.name, n)
		}
	}
}
