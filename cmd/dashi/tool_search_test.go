package main

import (
	"context"
	"encoding/json"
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
		want     toolSearchSetting
		warnings int
	}{
		{"absent is off", []preferenceFile{file("p", ""), file("u", "")}, toolSearchSetting{}, 0},
		{"global on", []preferenceFile{file("p", ""), file("u", "true")}, toolSearchSetting{On: true, Source: "u"}, 0},
		{"global off", []preferenceFile{file("p", "null"), file("u", "false")}, toolSearchSetting{Source: "u"}, 0},
		{"workspace wins", []preferenceFile{file("p", "false"), file("u", "true")}, toolSearchSetting{Source: "p"}, 0},
		{"bad value falls back", []preferenceFile{file("p", `"auto"`), file("u", "true")}, toolSearchSetting{On: true, Source: "u"}, 1},
		{"bad values only", []preferenceFile{file("p", `"on"`), file("u", "5")}, toolSearchSetting{}, 2},
	}
	for _, c := range cases {
		got, warnings := resolveToolSearch(c.files...)
		if got != c.want || len(warnings) != c.warnings {
			t.Errorf("%s: got %+v, warnings %q", c.name, got, warnings)
		}
		for _, w := range warnings {
			if !strings.Contains(w, "tool_search must be true or false; the value is ignored") {
				t.Errorf("%s: warning %q", c.name, w)
			}
		}
	}
}

// A wrong value never fails startup: the settings file still loads.
func TestToolSearchBadValueKeepsSettingsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(path, []byte(`{"tool_search": "yes", "max_tokens": 100}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := readPreferenceFile(path, false)
	if err != nil || f.MaxTokens.Value != 100 {
		t.Fatalf("file %+v err %v", f, err)
	}
	if got, warnings := resolveToolSearch(f); got.On || len(warnings) != 1 {
		t.Fatalf("got %+v, warnings %q", got, warnings)
	}
}

// A server's "toolSearch" key is read with its entry; a bad value warns
// and the server inherits the setting.
func TestSelectMCPReadsServerToolSearch(t *testing.T) {
	home := t.TempDir()
	data := `{"mcpServers": {
		"big": {"command": "x", "toolSearch": true},
		"small": {"command": "x", "toolSearch": false},
		"plain": {"command": "x"},
		"odd": {"command": "x", "toolSearch": "maybe"}
	}}`
	read := func(path string) ([]byte, error) {
		if path == filepath.Join(home, ".dashi", "settings.json") {
			return []byte(data), nil
		}
		return nil, os.ErrNotExist
	}
	sel := selectMCP(home, t.TempDir(), home, nil, read, func(string) (string, bool) { return "", false })
	for name, want := range map[string]string{"big": "true", "small": "false", "plain": "nil", "odd": "nil"} {
		got := "nil"
		if v := sel.entries[name].toolSearch; v != nil {
			got = fmt.Sprint(*v)
		}
		if got != want {
			t.Errorf("%s: toolSearch %s, want %s", name, got, want)
		}
	}
	if len(sel.warnings) != 1 || !strings.Contains(sel.warnings[0], "MCP server odd in ") ||
		!strings.Contains(sel.warnings[0], "toolSearch must be true or false; ignored.") {
		t.Fatalf("warnings %q", sel.warnings)
	}
}

// With an MCP server's tools deferred, the library picks who searches:
// the provider where the model has its own search, Dashi elsewhere.
func TestMCPToolSearchLeavesSearchToLibrary(t *testing.T) {
	for _, provider := range []bool{true, false} {
		client := searchModelClient{dashitest.NewClient(dashitest.Reply("done")), provider}
		set := mcpToolSearch{set: fakeMCPTools(t, 3), defers: func(string) bool { return true }}
		runner := dashi.Runner{Client: client, Tools: set}
		out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent: dashi.Agent{Model: "fixture"},
			Input: []llm.Message{llm.UserMessage(llm.Text("help"))},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := dashi.ToolSearchModeDashi
		if provider {
			want = dashi.ToolSearchModeProvider
		}
		started := 0
		for _, s := range out.Turn.Steps {
			if s.Kind == dashi.StepModelCallStarted {
				started++
				if s.Model.ToolSearch != want {
					t.Errorf("provider search %v: mode %q, want %q", provider, s.Model.ToolSearch, want)
				}
			}
		}
		if started == 0 {
			t.Fatal("no model call")
		}
	}
}

// Through the CLI's own wiring with two real stdio servers, the global
// setting and each server's key decide which servers' tools are deferred,
// and /mcp says so and why.
func TestCLIWiringAppliesToolSearch(t *testing.T) {
	on, off := true, false
	global := func(v bool) toolSearchSetting { return toolSearchSetting{On: v, Source: "/u/.dashi/settings.json"} }
	cases := []struct {
		name       string
		setting    toolSearchSetting
		big, small *bool // each server's "toolSearch"; nil inherits
		// wantBig and wantSmall say whether each server's tools are deferred.
		wantBig, wantSmall bool
		inventory          []string
	}{
		{"default off", toolSearchSetting{}, nil, nil, false, false,
			[]string{"Tool search: off (default)"}},
		{"global off", global(false), nil, nil, false, false,
			[]string{"Tool search: off (tool_search in /u/.dashi/settings.json)"}},
		{"global on, both inherit", global(true), nil, nil, true, true,
			[]string{"Tool search: on (tool_search in /u/.dashi/settings.json)"}},
		{"global on, server turns it off", global(true), nil, &off, true, false,
			[]string{"Tool search: on (tool_search in /u/.dashi/settings.json)", "Tool search: off (set for this server)"}},
		{"global off, server turns it on", global(false), &on, nil, true, false,
			[]string{"Tool search: on (set for this server)", "Tool search: off (tool_search in /u/.dashi/settings.json)"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home, dir := t.TempDir(), t.TempDir()
			dir, _ = filepath.EvalSymlinks(dir)
			big, _ := mcpTestEntry(t)
			small, _ := mcpTestEntry(t)
			if c.big != nil {
				big["toolSearch"] = *c.big
			}
			if c.small != nil {
				small["toolSearch"] = *c.small
			}
			writeMCPConfig(t, filepath.Join(home, ".dashi", "settings.json"), map[string]any{"big": big, "small": small})
			client := &fakeClient{script: []reply{say("done")}}
			store := sessionstore.NewStore(t.TempDir())
			a, err := buildApp(t.Context(), appConfig{Dir: dir, HomeDir: home, InvocationDir: dir, Model: "fixture",
				Client: client, Store: store, ToolSearch: c.setting}, newRecorderUI())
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
			// The fake client has no provider search, so a deferred tool
			// leaves the request and dashi_search_tools joins it.
			var names []string
			for _, d := range client.inputAt(0).Tools {
				names = append(names, d.Name)
			}
			if got := !slices.Contains(names, "mcp__big__search"); got != c.wantBig {
				t.Errorf("big deferred %v: tools %q", got, names)
			}
			if got := !slices.Contains(names, "mcp__small__search"); got != c.wantSmall {
				t.Errorf("small deferred %v: tools %q", got, names)
			}
			if got := slices.Contains(names, dashi.SearchToolsTool); got != (c.wantBig || c.wantSmall) {
				t.Errorf("search tool offered %v: tools %q", got, names)
			}
			inventory := a.eng.cfg.MCP.Inventory()
			for _, part := range c.inventory {
				if !strings.Contains(inventory, part) {
					t.Errorf("missing %q in\n%s", part, inventory)
				}
			}
		})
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
