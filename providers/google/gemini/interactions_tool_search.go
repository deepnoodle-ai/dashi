package gemini

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/deepnoodle-ai/dashi/internal/toolsearch"
	"github.com/deepnoodle-ai/dashi/tool"
)

// toolSearchTool is the name a decoded tool_search_call carries. The wire
// tool ({"type":"tool_search"}) has no name of its own.
const toolSearchTool = "tool_search"

// canDeferInteractions reports whether Interactions can send d deferred:
// a function tool, or a NewMCPTool server, whose tools Google then loads
// through tool_search. Other provider tools go in full and are reported
// in DeferLoadingIgnoredTools. Google lists the tools it can defer at
// https://ai.google.dev/gemini-api/docs/tool-retrieval#configuration.
func canDeferInteractions(d tool.Definition) bool {
	return d.ProviderTool == nil || d.ProviderTool.Type == mcpServerType
}

// deferredFunction adds Google's tool search fields to a deferred function
// tool: defer_loading, and short_description when Dashi's short
// description is shorter than the description. Google otherwise shows the
// model the description's first sentence, uncut.
func deferredFunction(function map[string]any, d tool.Definition) {
	function["defer_loading"] = true
	if short := toolsearch.ShortDescription(d.Description); short != "" &&
		len(short) < len(strings.TrimSpace(d.Description)) {
		function["short_description"] = short
	}
}

// loadedTools returns the tool names a tool_search_result step lists.
// Google prefixes each function tool's name with "default_api:" (seen live
// 2026-12-02; the reference example shows the bare name), which is
// removed. Other colons are kept: a Gemini function name may hold one, and
// a deferred MCP server's tool is named "server:tool" (seen live
// 2026-12-03), which the shared replay rule takes as the server's.
func loadedTools(raw json.RawMessage) []string {
	var step struct {
		Result []struct {
			Name string `json:"name"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &step) != nil {
		return nil
	}
	var names []string
	for _, f := range step.Result {
		name := strings.TrimPrefix(f.Name, "default_api:")
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// searchTool returns Google's server-side tool search tool when a tool
// (a function or an MCP server) is deferred, else nil.
func searchTool(definitions []tool.Definition) map[string]any {
	if !slices.ContainsFunc(definitions, func(d tool.Definition) bool { return d.DeferLoading }) {
		return nil
	}
	return map[string]any{"type": toolSearchTool}
}
