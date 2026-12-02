package providercontent

import (
	"slices"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/toolsearch"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// FitDeferLoading clears tool.Definition.DeferLoading on every tool the
// destination cannot defer, so it is sent in full. canDefer reports whether
// the API can send a tool deferred; nil means it can defer none. support is
// the model's support for llm.FeatureToolSearch: only known support keeps
// deferral. Unknown support clears every flag under both capability
// policies, because Messages-compatible servers (such as Ollama) share the
// API without its tool search. Deferral never fails a request: the cost of
// a tool sent in full is tokens, not meaning.
func FitDeferLoading(
	r llm.Input,
	support llm.Support,
	canDefer func(tool.Definition) bool,
) llm.Input {
	none := canDefer == nil || support != llm.SupportSupported
	var tools []tool.Definition
	for i, d := range r.Tools {
		if !d.DeferLoading || (!none && canDefer(d)) {
			continue
		}
		if tools == nil {
			tools = slices.Clone(r.Tools)
		}
		tools[i].DeferLoading = false
	}
	if tools != nil {
		r.Tools = tools
	}
	return r
}

// DeferLoadingIgnored names the tools requested deferred that effective
// sends in full because the destination could not defer them, for
// llm.RequestSnapshot.DeferLoadingIgnoredTools. Loaded tools sent in full
// (requested.OfferedLoadedTools) are not ignored deferral: the model
// already has them.
func DeferLoadingIgnored(requested, effective llm.Input) []string {
	var names []string
	for _, d := range requested.Tools {
		if !d.DeferLoading || slices.Contains(requested.OfferedLoadedTools, d.Name) {
			continue
		}
		i := slices.IndexFunc(effective.Tools, func(e tool.Definition) bool {
			return e.Name == d.Name
		})
		if i >= 0 && !effective.Tools[i].DeferLoading {
			names = append(names, d.Name)
		}
	}
	return names
}

// toolSearchPair is one provider tool search from this destination in the
// history: its call and its result.
type toolSearchPair struct {
	use, result providerToolPosition
	name        string
	loaded      []string
}

// toolSearchReplay applies the shared rule for replayed provider tool
// search. A search pair from this destination is kept only when the
// request offers the provider's search tool (searchTool, the name its call
// carries) and every tool the search loaded. Otherwise, under
// llm.ProviderToolOmit, the pair is dropped: a provider rejects a search
// call for a tool it was not given and a reference to a tool that is not
// in the request. Each name in Input.OfferedLoadedTools that no kept pair
// loaded is then sent in full, flag cleared, after the other tools in load
// order, so the model keeps the tools it found. When that leaves no
// deferred tool, the adapter offers no search tool, so every pair drops.
//
// toolsets names the servers of the request's deferred provider toolsets
// (see missingTool).
//
// It returns the positions to drop, the request's tools, and, without the
// omission policy, the search calls that loaded a tool the request does
// not offer, with that tool's name: the provider would reject them, so
// preparation fails there instead.
func toolSearchReplay(
	input llm.Input,
	origin content.Origin,
	searchTool string,
	toolsets []string,
) (map[providerToolPosition]bool, []tool.Definition, map[providerToolPosition]string) {
	pairs := toolSearchPairs(input.Messages, origin)
	omit := input.ContentPolicy.ForeignProviderToolActivity == llm.ProviderToolOmit
	offered := searchTool != ""
	for {
		drop := map[providerToolPosition]bool{}
		missing := map[providerToolPosition]string{}
		covered := map[string]bool{}
		for _, pair := range pairs {
			absent := missingTool(input, origin, toolsets, pair.loaded)
			if omit && (!offered || pair.name != searchTool || absent != "") {
				drop[pair.use], drop[pair.result] = true, true
				continue
			}
			if absent != "" {
				missing[pair.use] = absent
			}
			for _, name := range pair.loaded {
				covered[name] = true
			}
		}
		tools := loadedInFull(input.Tools, input.OfferedLoadedTools, covered)
		if offered && !slices.ContainsFunc(tools, func(d tool.Definition) bool { return d.DeferLoading }) {
			offered = false
			continue
		}
		return drop, tools, missing
	}
}

// toolSearchPairs finds the complete provider tool search pairs from
// origin: a search result and the call it answers.
func toolSearchPairs(messages []llm.Message, origin content.Origin) []toolSearchPair {
	results := map[string]toolSearchPair{}
	for mi, m := range messages {
		for ci, c := range m.Content {
			if r := c.ProviderToolResult; r != nil && r.Origin == origin &&
				toolsearch.ResultType(r.Type) {
				results[r.CallID] = toolSearchPair{
					result: providerToolPosition{mi, ci},
					loaded: r.LoadedTools,
				}
			}
		}
	}
	var pairs []toolSearchPair
	for mi, m := range messages {
		for ci, c := range m.Content {
			u := c.ProviderToolUse
			if u == nil || u.Origin != origin {
				continue
			}
			pair, ok := results[u.ID]
			if !ok {
				// A search call still waiting for its result (a paused
				// turn) stays as it is.
				continue
			}
			pair.use, pair.name = providerToolPosition{mi, ci}, u.Name
			pairs = append(pairs, pair)
			delete(results, u.ID)
		}
	}
	return pairs
}

// missingTool returns the first name in loaded that input does not offer,
// or "" when it offers all. A deferred provider-run toolset (such as
// Anthropic's MCP connector) loads tools Dashi cannot list, so a name it
// does not offer counts as held only when the history shows a tool use of
// that name from origin by one of toolsets, the servers of the request's
// deferred toolsets. Any other name counts as a function tool the request
// does not offer, so the search drops rather than risk the provider's
// rejection of a reference it cannot resolve.
func missingTool(input llm.Input, origin content.Origin, toolsets []string, loaded []string) string {
	for _, name := range loaded {
		if slices.ContainsFunc(input.Tools, func(d tool.Definition) bool { return d.Name == name }) {
			continue
		}
		if !toolsetUsed(input.Messages, origin, toolsets, name) {
			return name
		}
	}
	return ""
}

// toolsetUsed reports whether messages hold a provider tool use of name
// from origin that one of the servers in toolsets ran.
func toolsetUsed(messages []llm.Message, origin content.Origin, toolsets []string, name string) bool {
	if len(toolsets) == 0 {
		return false
	}
	for _, m := range messages {
		for _, c := range m.Content {
			u := c.ProviderToolUse
			if u != nil && u.Origin == origin && u.Name == name &&
				u.ServerName != "" && slices.Contains(toolsets, u.ServerName) {
				return true
			}
		}
	}
	return false
}

// loadedInFull returns tools with each deferred tool named in loaded and
// not covered moved after the others, in load order, with the flag
// cleared. Without such a tool it returns tools unchanged.
func loadedInFull(tools []tool.Definition, loaded []string, covered map[string]bool) []tool.Definition {
	var out, later []tool.Definition
	for _, d := range tools {
		if d.DeferLoading && !covered[d.Name] && slices.Contains(loaded, d.Name) {
			d.DeferLoading = false
			later = append(later, d)
			continue
		}
		out = append(out, d)
	}
	if len(later) == 0 {
		return tools
	}
	slices.SortStableFunc(later, func(a, b tool.Definition) int {
		return slices.Index(loaded, a.Name) - slices.Index(loaded, b.Name)
	})
	return append(out, later...)
}
