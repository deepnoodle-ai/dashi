package providercontent

import (
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

func TestAdaptDropsLoadedToolsMessageWithoutChange(t *testing.T) {
	origin := content.Origin{Provider: "anthropic", API: "anthropic.messages", Model: "m"}
	input := llm.Input{
		Model: "m",
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("one")),
			llm.AssistantMessage(llm.Text("ok")),
			llm.LoadedToolsMessage([]string{"refund"}),
			llm.UserMessage(llm.Text("two")),
		},
	}
	out, changes, err := Adapt(input, origin)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 || len(out.Messages) != 3 ||
		out.Messages[2].Text() != "two" {
		t.Fatalf("messages=%+v changes=%+v", out.Messages, changes)
	}
}

// A reply can call the provider's tool search beside a client tool. The
// provider stops for the client call and runs its search in the next reply,
// so until then the request may hold nothing after that reply but tool
// results. The runner ends provider-mode input with the loaded-tools message,
// which never reaches the wire, so it does not count as following the open
// call.
func TestAdaptIgnoresLoadedToolsMessageAfterOpenProviderToolCall(t *testing.T) {
	origin := content.Origin{Provider: "anthropic", API: "anthropic.messages", Model: "m"}
	search := llm.Content{
		Kind: llm.ContentProviderToolUse,
		ProviderToolUse: &llm.ProviderToolUse{
			ID:     "srvtoolu_1",
			Name:   "tool_search_tool_regex",
			Type:   "server_tool_use",
			Origin: origin,
		},
		Replay: providerToolReplay(origin, "server_tool_use"),
	}
	call := llm.Content{
		Kind:     llm.ContentToolCall,
		ToolCall: &tool.Call{ID: "c1", Name: "lookup", Args: []byte(`{}`)},
	}
	result := llm.UserMessage(llm.Content{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResult{CallID: "c1", Output: tool.TextOutput("found")},
	})
	loaded := llm.LoadedToolsMessage([]string{"refund"})
	for _, c := range []struct {
		name     string
		messages []llm.Message
		kept     int
		rejected bool
	}{
		{
			name: "beside a client call",
			messages: []llm.Message{
				llm.UserMessage(llm.Text("help")),
				llm.AssistantMessage(search, call),
				result,
				loaded,
			},
			kept: 3,
		},
		{
			name: "after a pause",
			messages: []llm.Message{
				llm.UserMessage(llm.Text("help")),
				llm.AssistantMessage(llm.Text("Searching"), search),
				loaded,
			},
			kept: 2,
		},
		{
			name: "other content still follows the open call",
			messages: []llm.Message{
				llm.UserMessage(llm.Text("help")),
				llm.AssistantMessage(search, call),
				result,
				llm.UserMessage(llm.Text("and another thing")),
				loaded,
			},
			rejected: true,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, changes, err := Adapt(llm.Input{Model: "m", Messages: c.messages}, origin)
			if c.rejected {
				if err == nil || !strings.Contains(err.Error(), "unfinished provider tool call") {
					t.Fatalf("err=%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(changes) != 0 || len(out.Messages) != c.kept {
				t.Fatalf("messages=%+v changes=%+v", out.Messages, changes)
			}
			for _, m := range out.Messages {
				for _, part := range m.Content {
					if part.Kind == llm.ContentLoadedTools {
						t.Fatalf("the loaded-tools message reached the wire: %+v", out.Messages)
					}
				}
			}
		})
	}
}
