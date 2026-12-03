package gemini_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// The Interactions client runs Dashi's tool search like every other client:
// the request holds the tools that are not deferred and dashi_search_tools,
// and no deferred tool. A loaded-tools message in history never reaches
// Google.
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

// The Interactions API has no tool search of its own: a direct caller's
// deferred tool goes out in full, and the request names it.
func TestInteractionsSendsDeferredToolsInFull(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "text.json")
	request, err := client.Prepare(t.Context(), llm.Input{
		Model:    "gemini-3.1-flash-lite",
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
		Tools: []tool.Definition{{
			Name:         "refund",
			Description:  "Refund an order.",
			Schema:       json.RawMessage(`{"type":"object"}`),
			DeferLoading: true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := string(request.Body())
	if got := request.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"refund"}) ||
		!strings.Contains(body, `"refund"`) || strings.Contains(body, "defer") {
		t.Fatalf("ignored %v body %s", got, body)
	}
}
