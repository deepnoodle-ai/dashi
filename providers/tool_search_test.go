package providers_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi"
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
	// Same origin: the search blocks replay unchanged.
	again, err := claude.Prepare(t.Context(), llm.Input{Model: "requested", Messages: history})
	if err != nil {
		t.Fatal(err)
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
