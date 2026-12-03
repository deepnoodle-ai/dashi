package providercontent

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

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
	// namespaces maps each tool the search loaded to the namespace it
	// loaded in ("" outside any), when the result lists namespaces.
	namespaces map[string]string
}

// toolSearchReplay applies the shared rule for replayed provider tool
// search. A search pair from this destination is kept only when the
// request offers the provider's search tool (searchTool, the name its call
// carries) and every tool the search loaded. Otherwise, under
// llm.ProviderToolOmit, the pair is dropped: a provider rejects a search
// call for a tool it was not given and a reference to a tool that is not
// in the request. A loaded tool is covered by a kept pair that loaded it
// or by a tool call naming it in the messages: a covered tool stays
// deferred in place, so tools, and the prompt cache, are unchanged. Each
// name in Input.OfferedLoadedTools not covered is then sent in full, flag
// cleared, after the other tools in load order, so the model keeps the
// tools it found. A pair whose loaded tool is in another namespace on
// this request (a renamed group) is dropped the same way, so the tool,
// unless called, is sent in full in its new namespace. When that leaves
// no deferred tool, the adapter offers no search tool, so every pair
// drops.
//
// It returns the positions to drop, the request's tools, and, without the
// omission policy, the search calls that loaded a tool the request does
// not offer, with that tool's name: the provider would reject them, so
// preparation fails there instead.
func toolSearchReplay(
	input llm.Input,
	origin content.Origin,
	searchTool string,
	serverPrefixed bool,
) (map[providerToolPosition]bool, []tool.Definition, map[providerToolPosition]string) {
	pairs := toolSearchPairs(input.Messages, origin)
	omit := input.ContentPolicy.ForeignProviderToolActivity == llm.ProviderToolOmit
	offered := searchTool != ""
	functions := functionTools(input)
	called := calledTools(input.Messages)
	for {
		drop := map[providerToolPosition]bool{}
		missing := map[providerToolPosition]string{}
		covered := maps.Clone(called)
		for _, pair := range pairs {
			absent := missingTool(input, functions, pair.loaded, serverPrefixed)
			if omit && (!offered || pair.name != searchTool || absent != "" ||
				regrouped(input.Tools, pair.namespaces)) {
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
					result:     providerToolPosition{mi, ci},
					loaded:     r.LoadedTools,
					namespaces: loadedNamespaces(c.Replay),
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
// Anthropic's MCP connector) loads tools Dashi cannot list, so beside one
// an unlisted name counts as the toolset's, unless input shows it is a
// function tool (see functionTools). A direct llm caller with no
// loaded-tools message therefore keeps such a pair; it adds
// llm.LoadedToolsMessage to get the drop or the Prepare error. With
// serverPrefixed (AdaptOptions.ServerPrefixedLoadedTools), an unlisted
// name "server:tool" belongs only to the deferred provider tool named
// "mcp:server", so a request that dropped that server misses it.
func missingTool(input llm.Input, functions map[string]bool, loaded []string, serverPrefixed bool) string {
	toolset := slices.ContainsFunc(input.Tools, func(d tool.Definition) bool {
		return d.DeferLoading && d.ProviderTool != nil
	})
	for _, name := range loaded {
		if slices.ContainsFunc(input.Tools, func(d tool.Definition) bool { return d.Name == name }) {
			continue
		}
		if !toolset || functions[name] {
			return name
		}
		if server, _, ok := strings.Cut(name, ":"); serverPrefixed && ok &&
			!slices.ContainsFunc(input.Tools, func(d tool.Definition) bool {
				return d.DeferLoading && d.ProviderTool != nil && d.Name == "mcp:"+server
			}) {
			return name
		}
	}
	return ""
}

// functionTools returns the names input shows are function tools, offered
// or not: those a loaded-tools message names (Dashi's record holds only
// function tools) and those of a function tool call.
func functionTools(input llm.Input) map[string]bool {
	names := map[string]bool{}
	for _, m := range input.Messages {
		for _, c := range m.Content {
			if c.Kind == llm.ContentLoadedTools {
				for _, name := range c.LoadedTools {
					names[name] = true
				}
			}
			if c.ToolCall != nil {
				names[c.ToolCall.Name] = true
			}
		}
	}
	return names
}

// calledTools returns the names of the tool calls in messages, of any
// origin.
func calledTools(messages []llm.Message) map[string]bool {
	names := map[string]bool{}
	for _, m := range messages {
		for _, c := range m.Content {
			if c.ToolCall != nil {
				names[c.ToolCall.Name] = true
			}
		}
	}
	return names
}

// loadedInFull returns tools with each deferred tool named in loaded and
// not covered moved after the others, in load order, with the flag
// cleared. covered holds the tools a kept search pair loaded and those a
// tool call in the history names; they stay deferred in place. Without
// an uncovered loaded tool it returns tools unchanged.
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

// loadedNamespaces reads, from a replayed search result that lists the
// tools it loaded (OpenAI Responses tool_search_output), the namespace
// each function loaded in: a namespace entry's name, or "" for a function
// outside any. It returns nil for other results.
func loadedNamespaces(replay *llm.Opaque) map[string]string {
	if replay == nil {
		return nil
	}
	var v struct {
		Tools []struct {
			Type  string `json:"type"`
			Name  string `json:"name"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"tools"`
	}
	if json.Unmarshal(replay.Raw, &v) != nil || len(v.Tools) == 0 {
		return nil
	}
	out := map[string]string{}
	for _, t := range v.Tools {
		switch t.Type {
		case "function", "custom":
			out[t.Name] = ""
		case "namespace":
			for _, inner := range t.Tools {
				out[inner.Name] = t.Name
			}
		}
	}
	return out
}

// regrouped reports whether a tool in namespaces, by the namespace it
// loaded in, is in another namespace among tools. Only a deferred tool is
// in a namespace on the wire. A tool tools does not offer is missingTool's
// concern.
func regrouped(tools []tool.Definition, namespaces map[string]string) bool {
	for name, was := range namespaces {
		i := slices.IndexFunc(tools, func(d tool.Definition) bool { return d.Name == name })
		if i < 0 {
			continue
		}
		now := ""
		if tools[i].DeferLoading {
			now = tools[i].Namespace.Name
		}
		if now != was {
			return true
		}
	}
	return false
}
