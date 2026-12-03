//go:build live

package gemini_test

import (
	"cmp"
	"os"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/tool"
)

// TestLiveInteractionsMCP: DASHI_LIVE_TEST=1 with GEMINI_API_KEY;
// GEMINI_MODEL defaults to gemini-4-hydrogen. A streamed Turn asks DeepWiki's
// public MCP server a question, and a blocking Turn on the same history
// replays Google's MCP steps (no 400). Two Turns of one or two calls each.
// Vertex AI refused mcp_server with a 400 on 2026-12-03, so the client
// refuses the tool there and this test does not run on Vertex.
func TestLiveInteractionsMCP(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" || os.Getenv("GEMINI_API_KEY") == "" {
		t.Skip("set DASHI_LIVE_TEST=1 and GEMINI_API_KEY to make paid calls")
	}
	model := cmp.Or(os.Getenv("GEMINI_MODEL"), "gemini-4-hydrogen")
	deepwiki, err := gemini.NewMCPTool(gemini.MCPToolOptions{
		Name:         "deepwiki",
		URL:          "https://mcp.deepwiki.com/mcp",
		AllowedTools: []string{"ask_question", "ask_wiki_question"},
	})
	if err != nil {
		t.Fatal(err)
	}
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{})
	if err != nil {
		t.Fatal(err)
	}
	out := liveMCPTurn(t, client, model, deepwiki, nil, true,
		"Use the deepwiki tools: in one sentence, what is the GitHub repository golang/go?")
	history, err := dashi.TurnMessages(out.Turn)
	if err != nil {
		t.Fatal(err)
	}
	liveMCPTurn(t, client, model, deepwiki, history, false,
		"Use the deepwiki tools again: in one sentence, what is the GitHub repository golang/tools?")
}

func liveMCPTurn(t *testing.T, client llm.Client, model string, server tool.Tool, history []llm.Message, stream bool, ask string) dashi.RunResult {
	t.Helper()
	runner := &dashi.Runner{Client: client, Tools: tool.List{server}}
	if stream {
		// An Observer makes Run stream model output.
		runner.Observer = func(dashi.Event) {}
	}
	out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent:   dashi.Agent{Model: model},
		History: history,
		Input:   []llm.Message{llm.UserMessage(llm.Text(ask))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop = %+v", out.Stop)
	}
	messages, err := dashi.TurnMessages(out.Turn)
	if err != nil {
		t.Fatal(err)
	}
	// Read this Turn's messages: those after its own question.
	start := 0
	for i, message := range messages {
		if message.Role == llm.RoleUser && message.Text() == ask {
			start = i
		}
	}
	var uses, results int
	answer := ""
	for _, message := range messages[start:] {
		for _, part := range message.Content {
			if u := part.ProviderToolUse; u != nil {
				uses++
				t.Logf("use: %s on %s input=%s", u.Name, u.ServerName, u.Input)
			}
			if r := part.ProviderToolResult; r != nil {
				results++
				t.Logf("result: is_error=%t blocks=%d", r.IsError, len(r.Output))
			}
		}
		if message.Role == llm.RoleAssistant {
			answer = message.Text()
		}
	}
	if uses == 0 || results == 0 || answer == "" {
		t.Fatalf("uses=%d results=%d answer=%q", uses, results, answer)
	}
	t.Logf("stream=%t history=%d messages=%d answer=%q", stream, len(history), len(messages), answer)
	return out
}
