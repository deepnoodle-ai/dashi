package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
)

// toolSearchName is the Name of a provider tool search row, which line mode
// shows. Dashi's own search rows keep dashi.SearchToolsTool.
const toolSearchName = "tool_search"

// loadedLabelNames is how many loaded tools a search row's label names
// before "and N more".
const loadedLabelNames = 3

// searchQuery returns the query of a tool search input, or "" when the
// input has none, such as a search by exact names.
func searchQuery(input json.RawMessage) string {
	var args struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(input, &args)
	return strings.TrimSpace(args.Query)
}

// searchedLabel is the done phrase of a tool search that loaded no tool:
// "Searched tools for “refund”", or "Searched tools" without a query.
func searchedLabel(query string) string {
	if query == "" {
		return "Searched tools"
	}
	return "Searched tools for " + quoted(shortenRight(firstLine(query), labelPatternWidth))
}

// loadedLabel is the done phrase of a tool search that loaded tools, with
// each name in words: "Loaded tools: Create issue · github, List issues ·
// github and 2 more".
func loadedLabel(names []string) string {
	shown := make([]string, 0, loadedLabelNames)
	for _, name := range names[:min(len(names), loadedLabelNames)] {
		shown = append(shown, humanToolName(name))
	}
	text := "Loaded tools: " + strings.Join(shown, ", ")
	if len(names) == 1 {
		text = "Loaded tool: " + shown[0]
	}
	if rest := len(names) - len(shown); rest > 0 {
		text += fmt.Sprintf(" and %d more", rest)
	}
	return text
}

// searchSummary is the line mode result line of a tool search.
func searchSummary(names []string) string {
	if len(names) == 0 {
		return "no tool loaded"
	}
	return "loaded " + strings.Join(names, ", ")
}

// searchDetail is the output an expanded search row shows: one loaded tool
// per line, with its name in words, or what the search returned.
func searchDetail(names []string, output string) string {
	if len(names) == 0 {
		return output
	}
	lines := make([]string, len(names))
	for i, name := range names {
		lines[i] = name + "  (" + humanToolName(name) + ")"
	}
	return "Loaded:\n" + strings.Join(lines, "\n")
}

// dashiSearchLoaded returns the tools a dashi_search_tools call loaded,
// from its outcome's Data.
func dashiSearchLoaded(data json.RawMessage) []string {
	var loaded struct {
		LoadedTools []string `json:"loaded_tools"`
	}
	_ = json.Unmarshal(data, &loaded)
	return loaded.LoadedTools
}

// providerSearches returns one tool row for each tool search the provider
// ran in a finished model call. The library tells a search from other
// provider tool activity (llm.ProviderToolResult.IsToolSearch); the row
// shows the paired call's input when the result has one. The rows come with
// the finished call, so a live turn shows them after the text that streamed
// and a replay before it; both orders are fine.
func (r *Renderer) providerSearches(s dashi.Step) []Block {
	m := s.Model
	if m == nil || m.Result == nil || m.Interrupted != "" {
		return nil
	}
	uses := map[string]*llm.ProviderToolUse{}
	var out []Block
	for _, part := range m.Result.Message.Content {
		if part.ProviderToolUse != nil {
			uses[part.ProviderToolUse.ID] = part.ProviderToolUse
		}
		result := part.ProviderToolResult
		if result == nil || !result.IsToolSearch() {
			continue
		}
		var input json.RawMessage
		if use := uses[result.CallID]; use != nil {
			input = use.Input
		}
		query := searchQuery(input)
		label := searchedLabel(query)
		if len(result.LoadedTools) > 0 {
			label = loadedLabel(result.LoadedTools)
		}
		state := StateOK
		if result.IsError {
			state = StateFailed
		}
		out = append(out, Block{
			ID:      "ps:" + m.ModelCallID + ":" + result.CallID,
			Kind:    KindTool,
			Name:    toolSearchName,
			Arg:     query,
			Label:   toolLabel{Running: label, Done: label},
			Input:   toolInput(toolSearchName, input, r.Dir),
			State:   state,
			Summary: searchSummary(result.LoadedTools),
			Detail:  searchDetail(result.LoadedTools, "No tool loaded."),
			Done:    true,
		})
	}
	return out
}
