package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/cmd/dashi/sessionstore"
	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/dashitest"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// searchModelClient is a scripted client whose model runs its own tool
// search when provider is set.
type searchModelClient struct {
	*dashitest.Client
	provider bool
}

func (c searchModelClient) ModelInfo(string) (llm.ModelInfo, bool) {
	if !c.provider {
		return llm.ModelInfo{}, false
	}
	return llm.ModelInfo{Capabilities: llm.Capabilities{
		Features: map[llm.Feature]llm.Support{llm.FeatureToolSearch: llm.SupportSupported},
	}}, true
}

// fakeMCPTools returns n tools named like MCP tools of the server docs.
func fakeMCPTools(t *testing.T, n int) tool.List {
	t.Helper()
	var out tool.List
	for i := range n {
		f, err := tool.Func(fmt.Sprintf("mcp__docs__tool_%d", i), "Does a docs thing.",
			func(context.Context, tool.Call, struct{}) (tool.Outcome, error) { return tool.Succeeded("ok"), nil })
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

func TestResolveToolSearch(t *testing.T) {
	file := func(source, raw string) preferenceFile {
		return preferenceFile{Source: source, ToolSearch: json.RawMessage(raw)}
	}
	cases := []struct {
		name     string
		files    []preferenceFile
		mode     string
		source   string
		warnings int
	}{
		{"absent", []preferenceFile{file("p", ""), file("u", "")}, "auto", "default", 0},
		{"workspace wins", []preferenceFile{file("p", `"off"`), file("u", `"on"`)}, "off", "p", 0},
		{"user", []preferenceFile{file("p", "null"), file("u", `"on"`)}, "on", "u", 0},
		{"bad value falls back", []preferenceFile{file("p", `"yes"`), file("u", `"off"`)}, "off", "u", 1},
		{"not a string", []preferenceFile{file("p", ""), file("u", `true`)}, "auto", "default", 1},
	}
	for _, c := range cases {
		got, warnings := resolveToolSearch(c.files...)
		if got.mode() != c.mode || got.source() != c.source || len(warnings) != c.warnings {
			t.Errorf("%s: got %s from %s, warnings %q", c.name, got.mode(), got.source(), warnings)
		}
		for _, w := range warnings {
			if !strings.Contains(w, `tool_search must be "auto", "on", or "off"`) {
				t.Errorf("%s: warning %q", c.name, w)
			}
		}
	}
}

// A wrong value never fails startup: the settings file still loads.
func TestToolSearchBadValueKeepsSettingsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"tool_search": 5, "max_tokens": 100}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := readPreferenceFile(path, false)
	if err != nil || f.MaxTokens.Value != 100 {
		t.Fatalf("file %+v err %v", f, err)
	}
	if got, warnings := resolveToolSearch(f); got.mode() != toolSearchAuto || len(warnings) != 1 {
		t.Fatalf("got %s, warnings %q", got.mode(), warnings)
	}
}

func TestToolSearchDefers(t *testing.T) {
	auto, on, off := toolSearchSetting{}, toolSearchSetting{Mode: toolSearchOn}, toolSearchSetting{Mode: toolSearchOff}
	cases := []struct {
		setting  toolSearchSetting
		tools    int
		provider bool
		want     bool
	}{
		{auto, 10, true, true},
		{auto, 9, true, false},
		{auto, 50, false, false},
		{on, 1, false, true},
		{on, 0, true, false},
		{off, 50, true, false},
	}
	for _, c := range cases {
		if got := c.setting.defers(c.tools, c.provider); got != c.want {
			t.Errorf("%s with %d tools, provider search %v: got %v", c.setting.mode(), c.tools, c.provider, got)
		}
	}
}

func TestToolSearchSummary(t *testing.T) {
	provider, other := nextModelSearch{Model: "m", Provider: true}, nextModelSearch{Model: "m"}
	cases := []struct {
		setting toolSearchSetting
		tools   int
		next    nextModelSearch
		want    string
	}{
		{toolSearchSetting{}, 30, provider, "Tool search: on (auto, default). The model sees the 30 MCP tools by name and loads each one when it needs it."},
		{toolSearchSetting{}, 4, provider, "Tool search: off (auto, default). It starts at 10 MCP tools."},
		{toolSearchSetting{}, 30, other, `Tool search: off (auto, default). m has no tool search of its own; set "tool_search": "on" to use Dashi's.`},
		{toolSearchSetting{}, 30, nextModelSearch{Model: "m", Err: errors.New("ANTHROPIC_API_KEY is not set.")}, "Tool search: off (auto, default). Could not check m: ANTHROPIC_API_KEY is not set."},
		{toolSearchSetting{}, 30, nextModelSearch{Err: errors.New("select a destination")}, "Tool search: off (auto, default). Could not check the next model: select a destination."},
		{toolSearchSetting{Mode: toolSearchOff, Source: "/w/.dashi/settings.json"}, 30, provider, "Tool search: off (off, /w/.dashi/settings.json). Every MCP tool is sent in full."},
		{toolSearchSetting{Mode: toolSearchOn}, 0, provider, "Tool search: no MCP tools (on, default)."},
		{toolSearchSetting{Mode: toolSearchOn}, 3, nextModelSearch{Model: "m", Err: errors.New("x")}, "Tool search: on (on, default). The model sees the 3 MCP tools by name and loads each one when it needs it."},
	}
	for _, c := range cases {
		if got := c.setting.summary(c.tools, c.next); got != c.want {
			t.Errorf("got  %q\nwant %q", got, c.want)
		}
	}
}

// /mcp names the cause when the next destination's client cannot be
// built, instead of blaming the model.
func TestNextToolSearchReportsClientError(t *testing.T) {
	routes := newRouteClients(map[string]configuredDestination{}, nil, func(string) (string, bool) { return "", false })
	routes.factory = func(configuredDestination, func(string) (string, bool), bool) (llm.Client, error) {
		return nil, errors.New("ANTHROPIC_API_KEY is not set")
	}
	eng := &Engine{cfg: EngineConfig{Preferences: &cliPreferences{routes: routes, launch: launchPreferences{
		Selection: resolvedSelection{Model: "claude-x"},
	}}}}
	next := eng.nextToolSearch()
	if next.Model != "claude-x" || next.Provider || next.Err == nil {
		t.Fatalf("%+v", next)
	}
	if got := (toolSearchSetting{}).summary(12, next); got != "Tool search: off (auto, default). Could not check claude-x: ANTHROPIC_API_KEY is not set." {
		t.Fatal(got)
	}
}

// runMCPSearch runs one turn with the MCP tools behind the tool search
// setting and returns the first model call's tools.
func runMCPSearch(t *testing.T, setting toolSearchSetting, provider bool, n int) dashi.ModelFact {
	t.Helper()
	client := searchModelClient{dashitest.NewClient(dashitest.Reply("done")), provider}
	runner := dashi.Runner{Client: client, Tools: newMCPToolSearch(fakeMCPTools(t, n), setting)}
	out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "fixture"},
		Input: []llm.Message{llm.UserMessage(llm.Text("help"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range out.Turn.Steps {
		if s.Kind == dashi.StepModelCallStarted {
			return *s.Model
		}
	}
	t.Fatal("no model call")
	return dashi.ModelFact{}
}

func TestMCPToolSearchDefersByModel(t *testing.T) {
	deferred := func(f dashi.ModelFact) int {
		n := 0
		for _, d := range f.Tools {
			if d.DeferLoading {
				n++
			}
		}
		return n
	}
	cases := []struct {
		name     string
		setting  toolSearchSetting
		provider bool
		tools    int
		deferred int
		mode     dashi.ToolSearchMode
	}{
		{"auto, provider search, many tools", toolSearchSetting{}, true, 12, 12, dashi.ToolSearchModeProvider},
		{"auto, few tools", toolSearchSetting{}, true, 4, 0, ""},
		{"auto, no provider search", toolSearchSetting{}, false, 12, 0, ""},
		{"on, no provider search", toolSearchSetting{Mode: toolSearchOn}, false, 2, 2, dashi.ToolSearchModeDashi},
		{"off", toolSearchSetting{Mode: toolSearchOff}, true, 12, 0, ""},
	}
	for _, c := range cases {
		f := runMCPSearch(t, c.setting, c.provider, c.tools)
		if got := deferred(f); got != c.deferred || f.ToolSearch != c.mode {
			t.Errorf("%s: %d deferred, mode %q", c.name, got, f.ToolSearch)
		}
		if c.mode == dashi.ToolSearchModeDashi && !slices.ContainsFunc(f.Tools, func(d tool.Definition) bool { return d.Name == dashi.SearchToolsTool }) {
			t.Errorf("%s: no %s offered", c.name, dashi.SearchToolsTool)
		}
	}
}

// Through the CLI's own wiring, tool_search "on" sends the MCP tools of a
// real stdio server through Dashi's search, and /mcp says so; the default
// sends them in full.
func TestCLIWiringAppliesToolSearch(t *testing.T) {
	for _, setting := range []toolSearchSetting{{Mode: toolSearchOn}, {}} {
		home, dir := t.TempDir(), t.TempDir()
		dir, _ = filepath.EvalSymlinks(dir)
		docs, _ := mcpTestEntry(t)
		writeMCPConfig(t, filepath.Join(home, ".dashi", "settings.json"), map[string]any{"docs": docs})
		client := &fakeClient{script: []reply{say("done")}}
		store := sessionstore.NewStore(t.TempDir())
		a, err := buildApp(t.Context(), appConfig{Dir: dir, HomeDir: home, InvocationDir: dir, Model: "fixture",
			Client: client, Store: store, ToolSearch: setting}, newRecorderUI())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.eng.Close(); a.wiring.Close() })
		if _, err = a.openSession(store, dir, Options{}); err != nil {
			t.Fatal(err)
		}
		if err = a.eng.cfg.MCP.Initialize(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if _, err = a.eng.Prompt(t.Context(), "hello"); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, d := range client.inputAt(0).Tools {
			names = append(names, d.Name)
		}
		search, docsTool := slices.Contains(names, dashi.SearchToolsTool), slices.Contains(names, "mcp__docs__search")
		inventory := a.eng.cfg.MCP.Inventory()
		if setting.mode() == toolSearchOn {
			if !search || docsTool || !strings.Contains(inventory, "Tool search: on (on, default). The model sees the 5 MCP tools") {
				t.Fatalf("on: tools %q\n%s", names, inventory)
			}
		} else if search || !docsTool || !strings.Contains(inventory, "Tool search: off (auto, default). It starts at 10 MCP tools.") {
			t.Fatalf("auto: tools %q\n%s", names, inventory)
		}
	}
}

// A provider search shows as one tool row: what it loaded, or its query.
func TestRendererShowsProviderToolSearch(t *testing.T) {
	origin := content.Origin{Provider: "anthropic", API: "anthropic.messages", Model: "m", Scope: "s"}
	search := func(id, query string, loaded ...string) []llm.Content {
		return []llm.Content{
			{Kind: llm.ContentProviderToolUse, ProviderToolUse: &llm.ProviderToolUse{
				ID: id, Name: "tool_search_tool_bm25", Type: "server_tool_use", Origin: origin,
				Input: json.RawMessage(`{"query":"` + query + `"}`),
			}},
			{Kind: llm.ContentProviderToolResult, ProviderToolResult: &llm.ProviderToolResult{
				CallID: id, Type: "tool_search_tool_result", Origin: origin, LoadedTools: loaded,
			}},
		}
	}
	parts := append(search("u1", "create issue", "mcp__github__create_issue"), search("u2", "weather")...)
	parts = append(parts, llm.Content{Kind: llm.ContentProviderToolResult, ProviderToolResult: &llm.ProviderToolResult{
		CallID: "w1", Type: "web_search_tool_result", Origin: origin,
	}})
	r := NewRenderer(1, "m", "/w")
	blocks := r.Event(dashi.Event{Step: &dashi.Step{Kind: dashi.StepModelCallFinished, Model: &dashi.ModelFact{
		ModelCallID: "mc1",
		Result:      &llm.Result{Message: llm.Message{Role: llm.RoleAssistant, Content: parts}},
	}}})
	var rows []Block
	for _, b := range blocks {
		if b.Kind == KindTool {
			rows = append(rows, b)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("rows %+v", rows)
	}
	if got := toolLabelText(rows[0]); got != "Loaded tool: Create issue · github" {
		t.Errorf("loaded row %q", got)
	}
	if rows[0].Input != "query: create issue" || rows[0].Summary != "loaded mcp__github__create_issue" || !rows[0].Done {
		t.Errorf("loaded row %+v", rows[0])
	}
	if got := toolLabelText(rows[1]); got != "Searched tools for “weather”" || rows[1].Summary != "no tool loaded" {
		t.Errorf("empty row %q %q", got, rows[1].Summary)
	}
}

// Dashi's own search shows its query while it runs and what it loaded
// when done.
func TestRendererShowsDashiToolSearch(t *testing.T) {
	call := tool.Call{ID: "s1", Name: dashi.SearchToolsTool, Args: json.RawMessage(`{"query":"open an issue"}`)}
	r := NewRenderer(1, "m", "/w")
	started := r.Event(dashi.Event{Step: &dashi.Step{Kind: dashi.StepToolStarted, At: time.Now(), Tool: &dashi.ToolFact{Call: call}}})
	if got := toolLabelText(started[0]); got != "Searching tools for “open an issue”…" {
		t.Errorf("running %q", got)
	}
	out := tool.Succeeded("Loaded: mcp__github__create_issue, mcp__github__list_issues.")
	out.Data = json.RawMessage(`{"loaded_tools":["mcp__github__create_issue","mcp__github__list_issues"]}`)
	done := r.Event(dashi.Event{Step: &dashi.Step{Kind: dashi.StepToolFinished, At: time.Now(), Tool: &dashi.ToolFact{Call: call, Outcome: &out}}})
	if got := toolLabelText(done[0]); got != "Loaded tools: Create issue · github, List issues · github" {
		t.Errorf("done %q", got)
	}
	if !strings.HasPrefix(done[0].Summary, "loaded mcp__github__create_issue") {
		t.Errorf("summary %q", done[0].Summary)
	}
	none := tool.Succeeded("No tool matched the query.")
	done = r.Event(dashi.Event{Step: &dashi.Step{Kind: dashi.StepToolFinished, At: time.Now(), Tool: &dashi.ToolFact{Call: call, Outcome: &none}}})
	if got := toolLabelText(done[0]); got != "Searched tools for “open an issue”" || done[0].Summary != "no tool loaded" {
		t.Errorf("no load %q %q", got, done[0].Summary)
	}
}

func TestLoadedLabelCutsLongLists(t *testing.T) {
	got := loadedLabel([]string{"a", "b", "c", "d", "e"})
	if got != "Loaded tools: A, B, C and 2 more" {
		t.Fatalf("%q", got)
	}
}
