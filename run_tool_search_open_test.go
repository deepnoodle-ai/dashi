package dashi

import (
	"slices"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// toolSearchClient is an adaptingClient whose model has the provider's own
// tool search, so the runner defers tools in provider mode.
type toolSearchClient struct {
	adaptingClient
}

func (toolSearchClient) ModelInfo(string) (llm.ModelInfo, bool) {
	return llm.ModelInfo{Capabilities: llm.Capabilities{
		Features: map[llm.Feature]llm.Support{llm.FeatureToolSearch: llm.SupportSupported},
	}}, true
}

// After a Turn's first model call, provider-mode input ends with the
// loaded-tools message. A reply that calls the provider's tool search beside
// a client tool leaves the search open, and the next request may hold
// nothing after that reply but tool results. The loaded-tools message never
// reaches the wire, so the next call goes ahead: Mobius saw it fail with
// "unfinished provider tool call requires a paused or mixed-tool tail".
func TestOpenToolSearchBesideAClientCallAfterAToolLoaded(t *testing.T) {
	openSearch := withLeading(callResult("c2", "memory_recall"), llm.Content{
		Kind: llm.ContentProviderToolUse,
		ProviderToolUse: &llm.ProviderToolUse{
			ID:     "search_1",
			Name:   "tool_search",
			Type:   "server_tool_use",
			Origin: fixtureOrigin,
		},
		Replay: fixtureReplay("server_tool_use"),
	})
	searchDone := withLeading(final("done"), llm.Content{
		Kind: llm.ContentProviderToolResult,
		ProviderToolResult: &llm.ProviderToolResult{
			CallID: "search_1",
			Type:   "tool_search_tool_result",
			Origin: fixtureOrigin,
		},
		Replay: fixtureReplay("tool_search_tool_result"),
	})
	client := toolSearchClient{adaptingClient{newUrgentClient(
		// A direct call to the deferred tool loads it.
		urgentCall{result: callResult("c1", "refund")},
		urgentCall{result: openSearch},
		urgentCall{result: searchDone},
	)}}
	agent := testAgent()
	agent.Limits.ModelCalls = 4
	out, err := (Runner{
		Client: client,
		Tools: tool.Join(
			tool.List{outTool("memory_recall", `{"entries":[]}`)},
			tool.DeferLoading(tool.List{outTool("refund", "refunded")}),
		),
	}).Run(t.Context(), Turn{ID: "t1"}, startAgent(agent))
	if err != nil {
		t.Fatal(err)
	}
	if out.Stop.Kind != StopCompleted {
		t.Fatalf("stop=%+v", out.Stop)
	}
	inputs := client.inputs()
	if len(inputs) != 3 {
		t.Fatalf("model calls=%d, want 3", len(inputs))
	}
	// The third request is the shape that failed: the open search and the
	// client call, the call's result, then the loaded-tools message.
	third := inputs[2].Messages
	if len(third) < 3 {
		t.Fatalf("third request has %d messages", len(third))
	}
	reply, results, last := third[len(third)-3], third[len(third)-2], third[len(third)-1]
	if !slices.ContainsFunc(reply.Content, func(c llm.Content) bool {
		return c.ProviderToolUse != nil && c.ProviderToolUse.ID == "search_1"
	}) {
		t.Fatalf("no open search before the results: %+v", reply)
	}
	if len(results.Content) != 1 || results.Content[0].ToolResult == nil ||
		results.Content[0].ToolResult.CallID != "c2" {
		t.Fatalf("results=%+v", results)
	}
	if !slices.Equal(loadedToolsOf(last), []string{"refund"}) {
		t.Fatalf("the request ends with %+v, want the loaded-tools message", last)
	}
}
