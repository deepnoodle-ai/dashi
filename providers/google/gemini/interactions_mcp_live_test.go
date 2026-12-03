//go:build live

package gemini_test

import (
	"cmp"
	"context"
	"os"
	"slices"
	"strings"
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

// TestLiveInteractionsMCPToolSearch: DASHI_LIVE_TEST=1 with GEMINI_API_KEY;
// gemini-3.8-flash. DeepWiki's public MCP server, deferred beside one
// deferred function tool, goes behind Google's tool_search: a Turn
// searches, loads, and calls a server tool, and a second Turn replays the
// search and MCP steps with no omission. Two Turns of at most three calls.
// (Google's demo weather server answered every call with an error on
// 2026-12-03, so the model retried it many times.)
func TestLiveInteractionsMCPToolSearch(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" || os.Getenv("GEMINI_API_KEY") == "" {
		t.Skip("set DASHI_LIVE_TEST=1 and GEMINI_API_KEY to make paid calls")
	}
	const model = "gemini-3.8-flash"
	deepwiki, err := gemini.NewMCPTool(gemini.MCPToolOptions{
		Name:         "deepwiki",
		URL:          "https://mcp.deepwiki.com/mcp",
		AllowedTools: []string{"ask_question", "ask_wiki_question"},
	})
	if err != nil {
		t.Fatal(err)
	}
	refund, err := tool.Func("refund_order", "Refund an order by its ID.",
		func(context.Context, tool.Call, struct {
			Order string `json:"order"`
		}) (tool.Outcome, error) {
			return tool.Succeeded("Refund started."), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{})
	if err != nil {
		t.Fatal(err)
	}
	tools := tool.DeferLoading(tool.List{deepwiki, refund})
	run := func(history []llm.Message, ask string) dashi.RunResult {
		t.Helper()
		out, err := (&dashi.Runner{Client: client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent:   dashi.Agent{Model: model, Limits: dashi.Limits{ModelCalls: 3}},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text(ask))},
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("stop = %+v", out.Stop)
		}
		for _, w := range out.Warnings {
			if w.Code == dashi.WarningDeferLoadingIgnored {
				t.Fatalf("warning %+v", w)
			}
		}
		return out
	}
	// check logs a Turn and returns how many provider searches loaded a
	// deepwiki tool.
	check := func(out dashi.RunResult) int {
		t.Helper()
		var searches, mcpCalls int
		for _, s := range out.Turn.Steps {
			if s.Kind != dashi.StepModelCallFinished || s.Model == nil || s.Model.Result == nil {
				continue
			}
			for _, c := range s.Model.Result.Message.Content {
				if u := c.ProviderToolUse; u != nil {
					t.Logf("use: %s server=%q input=%s", u.Name, u.ServerName, u.Input)
					if u.Name != "tool_search" {
						mcpCalls++
					}
				}
				if r := c.ProviderToolResult; r != nil {
					raw := ""
					if c.Replay != nil {
						raw = string(c.Replay.Raw)
					}
					t.Logf("result: type=%s loaded=%v error=%t raw=%.600s", r.Type, r.LoadedTools, r.IsError, raw)
					if slices.ContainsFunc(r.LoadedTools, func(name string) bool {
						return strings.HasPrefix(name, "deepwiki:")
					}) {
						searches++
					}
				}
			}
		}
		history, err := dashi.TurnMessages(out.Turn)
		if err != nil {
			t.Fatal(err)
		}
		answer := history[len(history)-1].Text()
		t.Logf("searches=%d mcp calls=%d omissions=%d answer=%q", searches, mcpCalls, omissions(out.Turn), answer)
		if mcpCalls == 0 || answer == "" {
			t.Fatalf("searches=%d mcp calls=%d answer=%q", searches, mcpCalls, answer)
		}
		return searches
	}
	first := run(nil, "Search your tools for one that answers questions about GitHub repositories, then use it: in one sentence, what is golang/go?")
	// A server sent in full by mistake would be called without a search.
	if check(first) == 0 {
		t.Fatal("first Turn: no provider search loaded a deepwiki tool")
	}
	if s := modelStarts(first.Turn); s[0].ToolSearch != dashi.ToolSearchModeProvider {
		t.Fatalf("first call mode %q", s[0].ToolSearch)
	}
	history, err := dashi.TurnMessages(first.Turn)
	if err != nil {
		t.Fatal(err)
	}
	second := run(history, "Use that tool again: in one sentence, what is the GitHub repository golang/tools?")
	check(second)
	if n := omissions(second.Turn); n != 0 {
		t.Fatalf("replay omitted %d provider tool steps", n)
	}
}
