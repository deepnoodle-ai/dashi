package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/tool"
	"github.com/deepnoodle-ai/dashi/workspace"
)

// The values of the "tool_search" setting. It decides whether MCP tools
// are deferred: sent as a name and short description until the model loads
// them through tool search (see tool.DeferLoading).
const (
	// toolSearchAuto defers MCP tools when there are toolSearchAutoMinimum
	// or more and the model runs its own tool search. It is the default.
	toolSearchAuto = "auto"
	// toolSearchOn defers every MCP tool.
	toolSearchOn = "on"
	// toolSearchOff defers no tool.
	toolSearchOff = "off"
)

// toolSearchAutoMinimum is how many MCP tools turn tool search on in auto
// mode. Anthropic's tool search guidance names 10 or more tools.
//
// Auto never uses Dashi's own search (dashi_search_tools): each tool it
// loads changes the tool list at the start of the prompt, so the provider's
// prompt cache misses once per load, and each search is one more model
// call. For tens of MCP tools that costs more than it saves.
const toolSearchAutoMinimum = 10

// toolSearchSetting is the resolved "tool_search" setting and the file it
// came from. The zero value is auto from the default.
type toolSearchSetting struct {
	Mode   string
	Source string
}

// mode returns the setting's mode, auto when unset.
func (s toolSearchSetting) mode() string {
	if s.Mode == "" {
		return toolSearchAuto
	}
	return s.Mode
}

// source returns the file the setting came from, or "default".
func (s toolSearchSetting) source() string {
	if s.Source == "" {
		return "default"
	}
	return s.Source
}

// defers reports whether a model call with mcpTools MCP tools defers them.
// providerSearch reports whether the call's model runs its own tool search.
func (s toolSearchSetting) defers(mcpTools int, providerSearch bool) bool {
	switch s.mode() {
	case toolSearchOn:
		return mcpTools > 0
	case toolSearchOff:
		return false
	}
	return providerSearch && mcpTools >= toolSearchAutoMinimum
}

// nextModelSearch is the next turn's model and whether it runs its own tool
// search. Err says why that could not be checked, such as a destination
// whose client cannot be built without its credential.
type nextModelSearch struct {
	Model    string
	Provider bool
	Err      error
}

// summary is the /mcp line about tool search for mcpTools MCP tools and
// the next turn's model, such as "Tool search: on (auto, default). The
// model sees the 30 MCP tools by name and loads each one when it needs it."
func (s toolSearchSetting) summary(mcpTools int, next nextModelSearch) string {
	setting := s.mode() + ", " + workspace.PrintableText(s.source())
	model := workspace.PrintableText(next.Model)
	switch {
	case s.mode() == toolSearchOff:
		return fmt.Sprintf("Tool search: off (%s). Every MCP tool is sent in full.", setting)
	case mcpTools == 0:
		return fmt.Sprintf("Tool search: no MCP tools (%s).", setting)
	case s.defers(mcpTools, next.Provider):
		return fmt.Sprintf("Tool search: on (%s). The model sees the %d %s by name and loads each one when it needs it.",
			setting, mcpTools, plural(mcpTools, "MCP tool"))
	case mcpTools < toolSearchAutoMinimum:
		return fmt.Sprintf("Tool search: off (%s). It starts at %d MCP tools.", setting, toolSearchAutoMinimum)
	case next.Err != nil:
		if model == "" {
			model = "the next model"
		}
		return fmt.Sprintf("Tool search: off (%s). Could not check %s: %s.", setting, model,
			strings.TrimSuffix(workspace.PrintableText(next.Err.Error()), "."))
	}
	return fmt.Sprintf("Tool search: off (%s). %s has no tool search of its own; set \"tool_search\": \"on\" to use Dashi's.",
		setting, model)
}

// resolveToolSearch reads "tool_search" from the settings files, the
// workspace file before the user file. A value that is not auto, on, or
// off is ignored with a warning, so the next file or the default applies.
func resolveToolSearch(files ...preferenceFile) (toolSearchSetting, []string) {
	var warnings []string
	for _, f := range files {
		raw := bytes.TrimSpace(f.ToolSearch)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			continue
		}
		var mode string
		if json.Unmarshal(raw, &mode) == nil {
			switch mode {
			case toolSearchAuto, toolSearchOn, toolSearchOff:
				return toolSearchSetting{Mode: mode, Source: f.Source}, warnings
			}
		}
		warnings = append(warnings, fmt.Sprintf(`%s: tool_search must be "auto", "on", or "off"; the value is ignored`,
			workspace.PrintableText(f.Source)))
	}
	return toolSearchSetting{}, warnings
}

// mcpToolSearch is the MCP toolset as the runner sees it: deferred when the
// setting says so for the MCP tool count and the model of the turn that
// asks, otherwise unchanged. The MCP catalog is fixed once startup ends and
// a turn keeps its model, so the choice is stable within a turn.
type mcpToolSearch struct {
	setting  toolSearchSetting
	set      tool.Toolset
	deferred tool.Toolset
}

func newMCPToolSearch(set tool.Toolset, setting toolSearchSetting) *mcpToolSearch {
	return &mcpToolSearch{setting: setting, set: set, deferred: tool.DeferLoading(set)}
}

func (s *mcpToolSearch) Tools(ctx context.Context) ([]tool.Tool, error) {
	tools, err := s.set.Tools(ctx)
	if err != nil || !s.setting.defers(len(tools), providerSearch(ctx)) {
		return tools, err
	}
	return s.deferred.Tools(ctx)
}

// providerSearch reports whether the model of the turn that asks for tools
// runs its own tool search. The runner passes the turn and its client to a
// Toolset (dashi.CurrentTurn, dashi.CurrentRunner).
func providerSearch(ctx context.Context) bool {
	runner, ok := dashi.CurrentRunner(ctx)
	if !ok {
		return false
	}
	turn, ok := dashi.CurrentTurn(ctx)
	if !ok {
		return false
	}
	return dashi.ToolSearchModeFor(runner.Client, turn.Agent.Model) == dashi.ToolSearchModeProvider
}

// nextToolSearch returns the next turn's model and whether it runs its own
// tool search, for /mcp. With configured destinations it asks a client for
// the selected destination, as /settings does; the bound client may still
// be the previous turn's.
func (e *Engine) nextToolSearch() nextModelSearch {
	if p := e.cfg.Preferences; p != nil {
		p.mu.RLock()
		launch := p.launch
		p.mu.RUnlock()
		next := nextModelSearch{Model: launch.Selection.Model}
		if launch.SelectionError != "" {
			next.Err = errors.New(launch.SelectionError)
			return next
		}
		d := launch.Selection.Destination
		hash, _ := d.hash()
		client, err := p.routes.factory(d, p.routes.lookup, d.trustedBy(p.routes.user) || p.routes.granted(hash))
		if err != nil {
			next.Err = err
			return next
		}
		next.Provider = dashi.ToolSearchModeFor(client, next.Model) == dashi.ToolSearchModeProvider
		return next
	}
	model := e.Model()
	return nextModelSearch{Model: model, Provider: dashi.ToolSearchModeFor(e.cfg.Client, model) == dashi.ToolSearchModeProvider}
}
