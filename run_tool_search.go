package dashi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/deepnoodle-ai/dashi/internal/toolsearch"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// SearchToolsTool is the reserved name of Dashi's tool search tool, which a
// model call offers when it has deferred tools (tool.Definition.DeferLoading)
// and the model has no tool search of its own. Its arguments are query
// (words describing the tool the model needs) and names (exact tool names
// to load). The runner executes it without hooks; its outcome's Data is
// {"loaded_tools":[...]}, the tools that call loaded.
const SearchToolsTool = "dashi_search_tools"

// ToolSearchMode says who runs tool search for a model call with deferred
// tools: the provider or Dashi. ModelFact.ToolSearch records it.
type ToolSearchMode string

const (
	// ToolSearchModeProvider means the provider runs its own tool search,
	// because the model's catalog entry marks llm.FeatureToolSearch
	// supported.
	ToolSearchModeProvider ToolSearchMode = "provider"
	// ToolSearchModeDashi means Dashi offers SearchToolsTool and sends
	// loaded tools in full.
	ToolSearchModeDashi ToolSearchMode = "dashi"
)

const (
	// searchToolsRules is the verdict rules version of a search call,
	// which no hook decides.
	searchToolsRules = "dashi-search-v1"
	// maxListedTools is how many deferred tools the search tool's
	// description and a no-match result list.
	maxListedTools = 200
	// searchQueryLoads is how many tools one query loads at most.
	searchQueryLoads = 5
	// maxWarnedTools is how many dropped tools a deferred_tools_dropped
	// warning names.
	maxWarnedTools = 10
)

// searchToolsSchema is the argument schema of SearchToolsTool.
const searchToolsSchema = `{"type":"object","properties":{` +
	`"query":{"type":"string","description":"Words describing the tool you need."},` +
	`"names":{"type":"array","items":{"type":"string"},"description":"Exact names of tools to load."}}}`

// searchToolsData is the Data of a search call's outcome.
type searchToolsData struct {
	LoadedTools []string `json:"loaded_tools"`
}

// toolSearchPlan is what tool search decided for one model call.
type toolSearchPlan struct {
	// offered is ModelFact.Tools: every tool the call offers, deferred ones
	// with the flag set, plus SearchToolsTool when offered.
	offered  []tool.Definition
	mode     ToolSearchMode
	warnings []Warning
}

// applyToolSearch turns the tools left after hooks (defs, deferred ones
// flagged) into the wire list in input.Tools, given the deferred tools the
// model already loaded. Only the destination model picks the mode; tool
// choice never does. A call without a deferred tool is unchanged.
func (r *runtime) applyToolSearch(input *llm.Input, defs []tool.Definition, loaded []string) toolSearchPlan {
	plan := toolSearchPlan{offered: defs}
	if !slices.ContainsFunc(defs, func(d tool.Definition) bool { return d.DeferLoading }) {
		return plan
	}
	plan.mode = ToolSearchModeDashi
	if info, ok := r.runner.Client.ModelInfo(input.Model); ok &&
		info.Capabilities.Features[llm.FeatureToolSearch] == llm.SupportSupported {
		plan.mode = ToolSearchModeProvider
	}
	if plan.mode == ToolSearchModeDashi {
		// Dashi cannot defer a tool the provider runs: it goes in full.
		var ignored []string
		plan.offered = slices.Clone(defs)
		for i, d := range plan.offered {
			if d.DeferLoading && d.ProviderTool != nil {
				plan.offered[i].DeferLoading = false
				ignored = append(ignored, d.Name)
			}
		}
		if len(ignored) > 0 {
			plan.warnings = append(plan.warnings, deferLoadingIgnored(ignored))
		}
		defs = plan.offered
		if !slices.ContainsFunc(defs, func(d tool.Definition) bool { return d.DeferLoading }) {
			plan.mode = ""
			input.Tools = defs
			return plan
		}
	}
	isLoaded := func(d tool.Definition) bool { return slices.Contains(loaded, d.Name) }
	choice := input.Settings.ToolChoice
	if choice != nil && choice.Mode != llm.ToolChoiceAuto {
		// A call whose tool choice is not auto offers no search and sends
		// every tool in full, so only a real tool can meet the choice.
		// Deferred tools that are not loaded are dropped, except a named
		// one. They stay in offered, so a call to one still runs. A
		// deferred provider tool goes in full, as in Dashi mode, where it
		// is already cleared (R-5).
		wire := defs
		if plan.mode == ToolSearchModeProvider {
			var ignored []string
			for i, d := range defs {
				if d.DeferLoading && d.ProviderTool != nil {
					if ignored == nil {
						wire = slices.Clone(defs)
					}
					wire[i].DeferLoading = false
					ignored = append(ignored, d.Name)
				}
			}
			if len(ignored) > 0 {
				plan.warnings = append(plan.warnings, Warning{
					Code: WarningDeferLoadingIgnored,
					Message: fmt.Sprintf(
						"tool choice %s sends these tools in full: %s",
						choice.Mode, strings.Join(ignored, ", "),
					),
				})
			}
		}
		var dropped []string
		input.Tools = wireTools(wire, loaded, func(d tool.Definition) bool {
			if isLoaded(d) || choice.Mode == llm.ToolChoiceTool && choice.Name == d.Name {
				return true
			}
			dropped = append(dropped, d.Name)
			return false
		}, nil)
		input.OfferedLoadedTools = nil
		if plan.mode == ToolSearchModeDashi {
			plan.offered = defs
		}
		if len(dropped) > 0 {
			names := strings.Join(dropped[:min(len(dropped), maxWarnedTools)], ", ")
			if len(dropped) > maxWarnedTools {
				names += fmt.Sprintf(" (and %d more)", len(dropped)-maxWarnedTools)
			}
			plan.warnings = append(plan.warnings, Warning{
				Code: WarningDeferredToolsDropped,
				Message: fmt.Sprintf(
					"tool choice %s: dropped %d deferred tools that are not loaded: %s",
					choice.Mode, len(dropped), names,
				),
			})
		}
		return plan
	}
	if plan.mode == ToolSearchModeProvider {
		// The adapter settles namespace names and descriptions, since only
		// it knows whether its destination sends namespaces.
		input.Tools = defs
		input.OfferedLoadedTools = nil
		for _, name := range loaded {
			if slices.ContainsFunc(defs, func(d tool.Definition) bool {
				return d.Name == name && d.DeferLoading
			}) {
				input.OfferedLoadedTools = append(input.OfferedLoadedTools, name)
			}
		}
		return plan
	}
	// The search tool lists every deferred tool, loaded or not, so its
	// description stays the same as tools load and the cached prompt
	// matches up to the loaded tools appended after it.
	var listed []tool.Definition
	for _, d := range defs {
		if d.DeferLoading {
			listed = append(listed, d)
		}
	}
	var search *tool.Definition
	if len(listed) > 0 {
		d := searchToolsDefinition(listed)
		search = &d
		plan.offered = append(slices.Clone(defs), d)
	}
	input.Tools = wireTools(defs, loaded, isLoaded, search)
	input.OfferedLoadedTools = nil
	return plan
}

// wireTools returns the tools that are not deferred, in order, then search
// when not nil, then the deferred tools send accepts in load order (a named
// tool that is not loaded last), all with the flag cleared. Appending keeps
// the earlier part of the list unchanged as tools load.
func wireTools(
	defs []tool.Definition,
	loaded []string,
	send func(tool.Definition) bool,
	search *tool.Definition,
) []tool.Definition {
	var out, later []tool.Definition
	for _, d := range defs {
		if !d.DeferLoading {
			out = append(out, d)
		} else if send(d) {
			d.DeferLoading = false
			later = append(later, d)
		}
	}
	if search != nil {
		out = append(out, *search)
	}
	slices.SortStableFunc(later, func(a, b tool.Definition) int {
		return loadIndex(loaded, a.Name) - loadIndex(loaded, b.Name)
	})
	return append(out, later...)
}

func loadIndex(loaded []string, name string) int {
	if i := slices.Index(loaded, name); i >= 0 {
		return i
	}
	return len(loaded)
}

func namespaceMerged(names []string) Warning {
	return Warning{
		Code: WarningNamespaceMerged,
		Message: fmt.Sprintf(
			"tools with one namespace name had different descriptions, so the first was used: %s",
			strings.Join(names, ", "),
		),
	}
}

func deferLoadingIgnored(names []string) Warning {
	return Warning{
		Code: WarningDeferLoadingIgnored,
		Message: fmt.Sprintf(
			"the destination cannot defer these tools, so they were sent in full: %s",
			strings.Join(names, ", "),
		),
	}
}

// searchToolsDefinition returns SearchToolsTool, listing every deferred
// tool, loaded or not, in toolset order by name and short description, or
// by name alone past maxListedTools.
func searchToolsDefinition(listed []tool.Definition) tool.Definition {
	var b strings.Builder
	b.WriteString("Load the full definition of a deferred tool before you call it. " +
		"Pass query (words describing the tool you need) or names (exact tool names). " +
		"The result shows each loaded tool's full definition, and loaded tools become callable on your next step. Deferred tools:")
	for i, d := range listed {
		if len(listed) > maxListedTools {
			if i >= maxListedTools {
				fmt.Fprintf(&b, "\n(and %d more; search by query)", len(listed)-maxListedTools)
				break
			}
			b.WriteString("\n" + d.Name)
			continue
		}
		b.WriteString("\n" + d.Name)
		if short := toolsearch.ShortDescription(d.Description); short != "" {
			b.WriteString(": " + short)
		}
	}
	return tool.Definition{
		Name:        SearchToolsTool,
		Description: b.String(),
		Schema:      json.RawMessage(searchToolsSchema),
		Kind:        tool.KindLocal,
		Annotations: tool.Annotations{ReadOnly: new(true), Idempotent: new(true)},
	}
}

// searchTools runs one SearchToolsTool call over the deferred tools among
// the call's offered tools, given the tools already loaded.
func searchTools(args json.RawMessage, offered []tool.Definition, loaded []string) tool.Outcome {
	var deferred []tool.Definition
	for _, d := range offered {
		if d.DeferLoading {
			deferred = append(deferred, d)
		}
	}
	var in struct {
		Query string   `json:"query"`
		Names []string `json:"names"`
	}
	_ = json.Unmarshal(args, &in)
	in.Query = strings.TrimSpace(in.Query)
	if in.Query == "" && len(in.Names) == 0 {
		return tool.Outcome{
			State:  tool.StateFailed,
			Output: new(tool.TextOutput("Pass query (words describing the tool you need) or names (exact tool names to load).")),
		}
	}
	var newly, already, available, unknown []string
	has := func(defs []tool.Definition, name string) bool {
		return slices.ContainsFunc(defs, func(d tool.Definition) bool { return d.Name == name })
	}
	for _, name := range in.Names {
		switch {
		case slices.Contains(newly, name), slices.Contains(already, name),
			slices.Contains(available, name), slices.Contains(unknown, name):
		case has(offered, name) && !has(deferred, name):
			available = append(available, name)
		case !has(deferred, name):
			unknown = append(unknown, name)
		case slices.Contains(loaded, name):
			already = append(already, name)
		default:
			newly = append(newly, name)
		}
	}
	noMatch := false
	if in.Query != "" {
		var candidates []tool.Definition
		for _, d := range deferred {
			if !slices.Contains(loaded, d.Name) {
				candidates = append(candidates, d)
			}
		}
		found := toolsearch.Rank(candidates, in.Query, searchQueryLoads)
		for _, name := range found {
			if !slices.Contains(newly, name) {
				newly = append(newly, name)
			}
		}
		noMatch = len(found) == 0
	}
	var lines []string
	if len(newly) > 0 {
		lines = append(lines, "Loaded: "+strings.Join(newly, ", ")+". These tools are now callable.")
	}
	if len(already) > 0 {
		lines = append(lines, "Already loaded: "+strings.Join(already, ", ")+".")
	}
	if len(available) > 0 {
		lines = append(lines, "Already available; call directly: "+strings.Join(available, ", ")+".")
	}
	if len(unknown) > 0 {
		lines = append(lines, "No tool is named: "+strings.Join(unknown, ", ")+".")
	}
	if noMatch {
		// The first maxListedTools deferred tools not yet loaded, in
		// toolset order, plus the count of the rest.
		var names []string
		for _, d := range deferred {
			if !slices.Contains(loaded, d.Name) && !slices.Contains(newly, d.Name) {
				names = append(names, d.Name)
			}
		}
		rest := max(len(names)-maxListedTools, 0)
		names = names[:min(len(names), maxListedTools)]
		text := "No tool matched the query. Deferred tools not loaded: " + strings.Join(names, ", ")
		if len(newly) > 0 {
			text = "The query matched no other tool. Deferred tools not loaded: " + strings.Join(names, ", ")
		}
		if rest > 0 {
			text += fmt.Sprintf(" (and %d more)", rest)
		}
		lines = append(lines, text+". Try other words or pass names.")
	}
	lines = append(lines, loadedDefinitions(deferred, newly)...)
	out := tool.Outcome{
		State:  tool.StateSucceeded,
		Output: new(tool.TextOutput(strings.Join(lines, "\n"))),
	}
	if len(newly) > 0 {
		out.Data, _ = json.Marshal(searchToolsData{LoadedTools: newly})
	}
	return out
}

// runSearchTools records the start, unless started, and the result of a
// SearchToolsTool call, which no hook sees.
func (r *runtime) runSearchTools(call tool.Call, started bool) *RunResult {
	if !started {
		if o := r.commit(Step{
			Kind: StepToolStarted,
			Tool: &ToolFact{Call: call},
		}); o != nil {
			return o
		}
	}
	state, err := r.replay()
	if err != nil {
		o := r.stop(StopFailed, err.Error())
		return &o
	}
	offered := state.startedModelCalls[state.modelCallOfTool[call.ID]].Tools
	out := searchTools(call.Args, offered, state.loadedTools)
	return r.commit(Step{
		Kind: StepToolFinished,
		Tool: &ToolFact{Call: call, Outcome: &out},
	})
}

// loadedToolsAt returns the deferred tools loaded before the next model
// call: the replayed set once the Turn has a model call, otherwise the set
// the last loaded-tools message in history names.
func loadedToolsAt(s *replayState, history []llm.Message) []string {
	if len(s.modelOrder) > 0 {
		return slices.Clone(s.loadedTools)
	}
	return historyLoadedTools(history)
}

// addLoaded appends names not yet in the replayed loaded set, keeping
// first-load order. It never changes the set's backing array in place.
func (s *replayState) addLoaded(names ...string) {
	for _, name := range names {
		if name != "" && !slices.Contains(s.loadedTools, name) {
			s.loadedTools = append(slices.Clip(s.loadedTools), name)
		}
	}
}

// trackLoadedStart checks a model call start's loaded set and tool search
// mode. The first call's set comes from history, which the record does not
// hold; every later call's set must be the replayed one.
func (s *replayState) trackLoadedStart(fact *ModelFact) error {
	if len(fact.LoadedTools) > 0 {
		if err := llm.LoadedToolsMessage(fact.LoadedTools).Content[0].Validate(); err != nil {
			return errors.New("invalid loaded tools")
		}
	}
	if len(s.modelOrder) > 0 && !slices.Equal(fact.LoadedTools, s.loadedTools) {
		return errors.New("model call start changed loaded tools")
	}
	switch fact.ToolSearch {
	case "", ToolSearchModeDashi, ToolSearchModeProvider:
	default:
		return errors.New("invalid tool search mode")
	}
	deferred := false
	for _, d := range fact.Tools {
		deferred = deferred || d.DeferLoading
		if d.Name == SearchToolsTool &&
			(fact.ToolSearch != ToolSearchModeDashi || d.Kind != tool.KindLocal) {
			return errors.New("invalid reserved tool search tool")
		}
	}
	if (fact.ToolSearch != "") != deferred {
		return errors.New("tool search mode does not match deferred tools")
	}
	s.loadedTools = slices.Clone(fact.LoadedTools)
	return nil
}

// trackLoadedFinish adds the tools a finished call loaded: the Data of a
// search call, or the tool itself when it is deferred (R-2).
func (s *replayState) trackLoadedFinish(v ToolView, out *tool.Outcome) {
	if v.Call.Name == SearchToolsTool {
		if out == nil || len(out.Data) == 0 {
			return
		}
		var data searchToolsData
		if json.Unmarshal(out.Data, &data) == nil {
			s.addLoaded(data.LoadedTools...)
		}
		return
	}
	if v.Definition.DeferLoading {
		s.addLoaded(v.Call.Name)
	}
}

// trackLoadedResult adds the function tools of the model call modelCall
// that the provider's own tool search loaded. A name the call did not
// offer as a function tool, such as an MCP connector's tool, stays out:
// the loaded set names only tools Dashi runs.
func (s *replayState) trackLoadedResult(modelCall string, result *llm.Result) {
	var offered []tool.Definition
	if fact := s.startedModelCalls[modelCall]; fact != nil {
		offered = fact.Tools
	}
	for _, part := range result.Message.Content {
		if part.ProviderToolResult == nil {
			continue
		}
		for _, name := range part.ProviderToolResult.LoadedTools {
			if slices.ContainsFunc(offered, func(d tool.Definition) bool {
				return d.Name == name && d.ProviderTool == nil
			}) {
				s.addLoaded(name)
			}
		}
	}
}

// loadedDefinition is one loaded tool as a search result shows it: the
// function tool shape of OpenAI's tool_search_output, which the native
// searches also return as the result of a load.
type loadedDefinition struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// loadedDefinitions returns the named tools' definitions, in order, as a
// "Definitions:" line and a JSON array. The same definitions go on the wire
// with the next model call, but a model that expects the result of a load
// to show the tool reads it here; without it, some models answer as if the
// parameters and their allowed values were unknown. It returns nil when
// none of the names is a deferred tool.
func loadedDefinitions(deferred []tool.Definition, names []string) []string {
	var defs []loadedDefinition
	for _, name := range names {
		i := slices.IndexFunc(deferred, func(d tool.Definition) bool { return d.Name == name })
		if i < 0 {
			continue
		}
		d := deferred[i]
		def := loadedDefinition{Type: "function", Name: d.Name, Description: strings.TrimSpace(d.Description)}
		if json.Valid(d.Schema) {
			def.Parameters = d.Schema
		}
		defs = append(defs, def)
	}
	if len(defs) == 0 {
		return nil
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(defs) != nil {
		return nil
	}
	return []string{"Definitions:", strings.TrimSuffix(b.String(), "\n")}
}
