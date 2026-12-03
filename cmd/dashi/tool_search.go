package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/deepnoodle-ai/dashi/tool"
	"github.com/deepnoodle-ai/dashi/workspace"
)

// Tool search sends a tool as a name and short description until the model
// loads its full definition (tool.DeferLoading). The CLI turns it on per
// MCP server: the server's "toolSearch" key wins, then the "tool_search"
// setting, then off. The library picks the provider's search where the
// model has one and Dashi's dashi_search_tools elsewhere.

// toolSearchSetting is the "tool_search" setting, the default for every MCP
// server, and the file it came from. The zero value is off by default.
type toolSearchSetting struct {
	On bool
	// Source is the settings file, or empty for the default.
	Source string
}

// resolveToolSearch reads "tool_search" from the settings files, the
// workspace file before the user file. A value that is not true or false is
// ignored with a warning, so the next file or the default applies.
func resolveToolSearch(files ...preferenceFile) (toolSearchSetting, []string) {
	var warnings []string
	for _, f := range files {
		on, ok, bad := parseToolSearch(f.ToolSearch)
		if bad {
			warnings = append(warnings, fmt.Sprintf("%s: tool_search must be true or false; the value is ignored",
				workspace.PrintableText(f.Source)))
			continue
		}
		if ok {
			return toolSearchSetting{On: on, Source: f.Source}, warnings
		}
	}
	return toolSearchSetting{}, warnings
}

// parseToolSearch reads a raw tool search value. ok reports a value of true
// or false; bad reports any other value. Absent and null are neither.
func parseToolSearch(raw json.RawMessage) (on, ok, bad bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false, false, false
	}
	if json.Unmarshal(raw, &on) != nil {
		return false, false, true
	}
	return on, true, false
}

// toolSearchFor reports whether tool search is on for the MCP server and
// where that came from: "set for this server", "tool_search in FILE", or
// "default".
func (m *mcpRuntime) toolSearchFor(server string) (bool, string) {
	if e, ok := m.selection.entries[server]; ok && e.toolSearch != nil {
		return *e.toolSearch, "set for this server"
	}
	if m.toolSearch.Source == "" {
		return false, "default"
	}
	return m.toolSearch.On, "tool_search in " + workspace.PrintableText(m.toolSearch.Source)
}

// defersTool reports whether the MCP tool named name belongs to a server
// with tool search on.
func (m *mcpRuntime) defersTool(name string) bool {
	m.mu.Lock()
	set := m.set
	m.mu.Unlock()
	if set == nil {
		return false
	}
	info, ok := set.Info(name)
	if !ok {
		return false
	}
	on, _ := m.toolSearchFor(info.Server)
	return on
}

// mcpToolSearch is the MCP toolset as the runner sees it: each tool for
// which defers returns true is deferred, the rest go in full. Each server's
// tools keep the server's namespace.
type mcpToolSearch struct {
	set    tool.Toolset
	defers func(name string) bool
}

func (s mcpToolSearch) Tools(ctx context.Context) ([]tool.Tool, error) {
	tools, err := s.set.Tools(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]tool.Tool, len(tools))
	for i, t := range tools {
		if s.defers(t.Definition.Name) {
			t.Definition = t.Definition.Clone()
			t.Definition.DeferLoading = true
		}
		out[i] = t
	}
	return out, nil
}
