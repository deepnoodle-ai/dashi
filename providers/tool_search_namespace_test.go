package providers_test

import (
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
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/tool"
)

// namespacedTools offers shop_hours in full and two namespaces of the
// namespace fixture's tools: weather (described) and orders (automatic
// description).
func namespacedTools(t *testing.T, ran *[]string) tool.Toolset {
	type args struct {
		Value string `json:"value"`
	}
	mk := func(names ...string) tool.List {
		var out tool.List
		for _, name := range names {
			f, err := tool.Func(name, "Returns the "+strings.ReplaceAll(name, "_", " ")+".",
				func(_ context.Context, call tool.Call, _ args) (tool.Outcome, error) {
					*ran = append(*ran, call.Name)
					return tool.Succeeded("Sunny."), nil
				})
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, f)
		}
		return out
	}
	hours, _ := tool.Func("shop_hours", "Opening hours.", func(context.Context, tool.Call, args) (tool.Outcome, error) {
		return tool.Succeeded("9 to 5."), nil
	})
	return tool.Join(
		tool.List{hours},
		tool.DeferLoading(mk("get_weather", "get_forecast", "get_uv_index"),
			tool.WithNamespace("weather", "Weather forecasts and conditions for cities.")),
		tool.DeferLoading(mk("get_order", "refund_order"), tool.WithNamespace("orders", "")),
	)
}

func anthropicSearchClient(t *testing.T, endpoint string) *messages.Client {
	return newMessages(t, messages.Config{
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
}

// functionCalls returns the namespace of each function_call item in a
// Responses request body, by tool name.
func functionCalls(t *testing.T, body string) map[string]string {
	t.Helper()
	var v struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, item := range v.Input {
		if item["type"] == "function_call" {
			ns, _ := item["namespace"].(string)
			out[item["name"].(string)] = ns
		}
	}
	return out
}

// OpenAI with namespaces (UC-6): the request groups deferred tools, the
// recorded search (gpt-6-luna, 2026-12-02) loads two weather tools and
// the model calls get_weather with namespace "weather", which Dashi binds
// by name. A later Turn on Anthropic sends no namespace and calls
// get_forecast; back on OpenAI, the call item Dashi builds for it names
// its namespace.
func TestOpenAINamespacesRunAndHandOff(t *testing.T) {
	fixture, err := os.ReadFile("openai/responses/testdata/tool-search-namespace.json")
	if err != nil {
		t.Fatal(err)
	}
	const forecast = `{"type":"message","id":"m1","model":"served","stop_reason":"tool_use","content":[` +
		`{"type":"tool_use","id":"toolu_1","name":"get_forecast","input":{"value":"Rome"}}]}`
	var sent []string
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
		switch {
		case strings.Contains(r.URL.Path, "messages") && strings.Contains(string(body), "toolu_1"):
			io.WriteString(w, messagesOK)
		case strings.Contains(r.URL.Path, "messages"):
			io.WriteString(w, forecast)
		case len(sent) == 1:
			w.Write(fixture)
		default:
			io.WriteString(w, responsesOK)
		}
	})
	var ran []string
	tools := namespacedTools(t, &ran)
	gpt := openAISearchClient(t, server.URL+"/v1/responses")
	run := func(client llm.Client, history []llm.Message, text string) dashi.RunResult {
		t.Helper()
		out, err := (&dashi.Runner{Client: client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent:   dashi.Agent{Model: "fixture"},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text(text))},
		})
		if err != nil || out.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("stop=%+v err=%v", out.Stop, err)
		}
		return out
	}
	out := run(gpt, nil, "What is the weather in Paris? Use a tool.")
	starts := modelStartsOf(out.Turn)
	if len(starts) != 2 || !slices.Equal(starts[1].LoadedTools, []string{"get_weather", "get_forecast"}) ||
		!slices.Equal(ran, []string{"get_weather"}) {
		t.Fatalf("starts=%d loaded=%v ran=%v", len(starts), starts[len(starts)-1].LoadedTools, ran)
	}
	for _, want := range []string{
		`{"description":"Weather forecasts and conditions for cities.","name":"weather","tools":[`,
		`"description":"get_order: Returns the get order; refund_order: Returns the refund order.","name":"orders"`,
	} {
		if !strings.Contains(sent[0], want) {
			t.Fatalf("first request lacks %s: %s", want, sent[0])
		}
	}
	if got := functionCalls(t, sent[1]); got["get_weather"] != "weather" || !strings.Contains(sent[1], `"tool_search_output"`) {
		t.Fatalf("second request calls %v: %s", got, sent[1])
	}

	history, _ := dashi.TurnMessages(out.Turn)
	claude := anthropicSearchClient(t, server.URL+"/v1/messages")
	next := run(claude, history, "and in Rome?")
	for _, body := range sent[2:] {
		if strings.Contains(body, "namespace") || strings.Contains(body, "tool_search_output") {
			t.Fatalf("Anthropic body names a namespace or keeps the OpenAI search: %s", body)
		}
	}
	if !slices.Contains(ran, "get_forecast") {
		t.Fatalf("ran %v", ran)
	}

	more, _ := dashi.TurnMessages(next.Turn)
	history = append(history, more...)
	before := len(sent)
	run(gpt, history, "thanks")
	got := functionCalls(t, sent[before])
	if got["get_weather"] != "weather" || got["get_forecast"] != "weather" {
		t.Fatalf("back on OpenAI, calls %v: %s", got, sent[before])
	}
}

func modelStartsOf(turn dashi.Turn) []*dashi.ModelFact {
	var out []*dashi.ModelFact
	for _, s := range turn.Steps {
		if s.Kind == dashi.StepModelCallStarted {
			out = append(out, s.Model)
		}
	}
	return out
}

// Anthropic sends the same request whether or not deferred tools have a
// namespace.
func TestAnthropicIgnoresNamespaces(t *testing.T) {
	claude := anthropicSearchClient(t, "https://fixture.test/v1/messages")
	prepare := func(ns tool.Namespace) string {
		req, err := claude.Prepare(t.Context(), llm.Input{
			Model:    "fixture",
			Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
			Tools: []tool.Definition{
				{Name: "lookup", Description: "Look up.", Schema: json.RawMessage(`{"type":"object"}`)},
				{Name: "refund", Description: "Refund.", Schema: json.RawMessage(`{"type":"object"}`), DeferLoading: true, Namespace: ns},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(req.Body())
	}
	flat, grouped := prepare(tool.Namespace{}), prepare(tool.Namespace{Name: "crm", Description: "Customer records."})
	if flat != grouped || !strings.Contains(flat, `"defer_loading":true`) {
		t.Fatalf("flat %s\ngrouped %s", flat, grouped)
	}
}

// One namespace name with two descriptions gives a namespace_merged
// warning only on OpenAI, the one destination that sends namespaces; Meta
// sends them flat and Anthropic ignores them.
func TestNamespaceMergedOnlyWhereSent(t *testing.T) {
	server := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "messages") {
			io.WriteString(w, messagesOK)
		} else {
			io.WriteString(w, responsesOK)
		}
	})
	var ran []string
	tools := tool.Join(
		namespacedTools(t, &ran),
		tool.DeferLoading(tool.List{tool.MustFunc("get_rain", "Chance of rain.",
			func(context.Context, tool.Call, struct{}) (tool.Outcome, error) { return tool.Succeeded("ok"), nil },
		)}, tool.WithNamespace("weather", "Rain alerts.")),
	)
	for _, tt := range []struct {
		name   string
		client llm.Client
		want   int
	}{
		{"openai", openAISearchClient(t, server.URL+"/v1/responses"), 1},
		{"meta", responsesSearchClient(t, "meta", server.URL+"/v1/responses"), 0},
		{"anthropic", anthropicSearchClient(t, server.URL+"/v1/messages"), 0},
	} {
		out, err := (&dashi.Runner{Client: tt.client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent: dashi.Agent{Model: "fixture"},
			Input: []llm.Message{llm.UserMessage(llm.Text("hi"))},
		})
		if err != nil || out.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("%s: stop=%+v err=%v", tt.name, out.Stop, err)
		}
		var got int
		for _, s := range out.Turn.Steps {
			for _, w := range s.Warnings {
				if w.Code == dashi.WarningNamespaceMerged {
					got++
					if s.Kind != dashi.StepModelCallStarted || !strings.HasSuffix(w.Message, ": weather") {
						t.Fatalf("%s: warning on %s: %q", tt.name, s.Kind, w.Message)
					}
				}
			}
		}
		if got != tt.want {
			t.Fatalf("%s: %d namespace_merged warnings, want %d", tt.name, got, tt.want)
		}
	}
}
