package dashi

import (
	"context"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// openSearchBesideCall is a reply that calls a provider search beside a
// client tool. The provider stops for the client call before it runs its
// own, so the search has no result in this reply.
func openSearchBesideCall() llm.Result {
	return withLeading(callResult("c1", "memory_recall"), llm.Content{
		Kind: llm.ContentProviderToolUse,
		ProviderToolUse: &llm.ProviderToolUse{
			ID:     "search_1",
			Name:   "web_search",
			Type:   "server_tool_use",
			Origin: fixtureOrigin,
		},
		Replay: fixtureReplay("server_tool_use"),
	})
}

func withLeading(result llm.Result, part llm.Content) llm.Result {
	result.Message.Content = append([]llm.Content{part}, result.Message.Content...)
	return result
}

// searchResultThenCall finishes search_1 at the start of the reply and
// makes another client call.
func searchResultThenCall() llm.Result {
	return withLeading(callResult("c2", "memory_recall"), llm.Content{
		Kind: llm.ContentProviderToolResult,
		ProviderToolResult: &llm.ProviderToolResult{
			CallID: "search_1",
			Type:   "web_search_tool_result",
			Origin: fixtureOrigin,
		},
		Replay: fixtureReplay("web_search_tool_result"),
	})
}

func reminderIndex(messages []llm.Message, text string) int {
	for i, m := range messages {
		for _, part := range m.Content {
			if part.Reminder != nil && strings.Contains(part.Reminder.Content, text) {
				return i
			}
		}
	}
	return -1
}

// An AfterTool item added while a reply left a provider tool call open waits
// for the reply that finishes the call, then follows its results. Placed
// right after the open call's batch, it made providers reject the request:
// Mobius saw "unfinished provider tool call requires a paused or mixed-tool
// tail" whenever an empty memory recall added guidance beside a tool search.
func TestContextAddedBesideAnOpenProviderToolCallWaitsForItsEnd(t *testing.T) {
	guidance := ResultHook{Name: "memory-guidance", Func: func(
		_ context.Context, _ ResultPlan) (ResultDecision, error) {
		return ResultDecision{AddMessages: []ContextItem{
			note("memory-guidance", "The recall found nothing."),
		}}, nil
	}}
	client := adaptingClient{newUrgentClient(
		urgentCall{result: openSearchBesideCall()},
		urgentCall{result: searchResultThenCall()},
		urgentCall{result: final("done")},
	)}
	agent := testAgent()
	agent.Limits.ModelCalls = 4
	out, err := (Runner{
		Client: client,
		Tools:  tool.List{searchTool(), outTool("memory_recall", `{"entries":[]}`)},
		Hooks:  guidance.Hooks(),
	}).Run(t.Context(), Turn{ID: "t1"}, startAgent(agent))
	if err != nil {
		t.Fatal(err)
	}
	if out.Stop.Kind != StopCompleted {
		t.Fatalf("stop=%+v", out.Stop)
	}
	second := client.inputs()[1].Messages
	if reminderIndex(second, "recall found nothing") >= 0 {
		t.Fatal("the item followed the open provider tool call")
	}
	third := client.inputs()[2].Messages
	at := reminderIndex(third, "recall found nothing")
	if at < 0 {
		t.Fatal("the held item never reached the model")
	}
	if at != len(third)-1 {
		t.Fatalf("the held item is at %d of %d, want after the finishing reply's results", at, len(third))
	}
}
