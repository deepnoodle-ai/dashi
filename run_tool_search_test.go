package dashi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/dashitest"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// searchClient is a scripted client whose model has the provider's own tool
// search when provider is set.
type searchClient struct {
	*dashitest.Client
	provider bool
}

func (c searchClient) ModelInfo(string) (llm.ModelInfo, bool) {
	if !c.provider {
		return llm.ModelInfo{}, false
	}
	return llm.ModelInfo{Capabilities: llm.Capabilities{
		Features: map[llm.Feature]llm.Support{llm.FeatureToolSearch: llm.SupportSupported},
	}}, true
}

type searchArgs struct {
	ID string `json:"id" jsonschema:"The order ID."`
}

// searchTools returns lookup (not deferred) and refund, weather, and email
// (deferred), and counts runs by name.
func searchTools(t *testing.T, runs map[string]*atomic.Int32) tool.Toolset {
	t.Helper()
	mk := func(name, description string) tool.Tool {
		runs[name] = &atomic.Int32{}
		f, err := tool.Func(name, description, func(context.Context, tool.Call, searchArgs) (tool.Outcome, error) {
			runs[name].Add(1)
			return tool.Succeeded(name + " done"), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	return tool.Join(
		tool.List{mk("lookup", "Look up an account.")},
		tool.DeferLoading(tool.List{
			mk("refund", "Refund an order. Only on request."),
			mk("get_weather", "Current weather for a city."),
			mk("send_email", "Send an email to a customer."),
		}),
	)
}

func toolNames(defs []tool.Definition) []string {
	var out []string
	for _, d := range defs {
		out = append(out, d.Name)
	}
	return out
}

func modelStarts(turn dashi.Turn) []*dashi.ModelFact {
	var out []*dashi.ModelFact
	for _, s := range turn.Steps {
		if s.Kind == dashi.StepModelCallStarted {
			out = append(out, s.Model)
		}
	}
	return out
}

func toolResultText(t *testing.T, turn dashi.Turn, callID string) (string, *tool.Outcome) {
	t.Helper()
	for _, s := range turn.Steps {
		if s.Kind == dashi.StepToolFinished && s.Tool.Call.ID == callID {
			return s.Tool.Outcome.Output.Content[0].Text.Text, s.Tool.Outcome
		}
	}
	t.Fatalf("no result for %s", callID)
	return "", nil
}

// loadedToolsMessages returns the sets of the loaded-tools messages in
// messages.
func loadedToolsMessages(messages []llm.Message) [][]string {
	var out [][]string
	for _, m := range messages {
		if len(m.Content) == 1 && m.Content[0].Kind == llm.ContentLoadedTools {
			out = append(out, m.Content[0].LoadedTools)
		}
	}
	return out
}

func runSearch(t *testing.T, client llm.Client, tools tool.Toolset, hooks dashi.Hooks, settings llm.Settings, history ...llm.Message) dashi.RunResult {
	t.Helper()
	runner := dashi.Runner{Client: client, Tools: tools, Hooks: hooks}
	out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent:   dashi.Agent{Model: "fixture", Settings: settings},
		History: history,
		Input:   []llm.Message{llm.UserMessage(llm.Text("help"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDashiSearchLoadsByQueryAndSkipsHooks(t *testing.T) {
	runs := map[string]*atomic.Int32{}
	var beforeTool []string
	hooks := dashi.Hooks{BeforeTool: []dashi.ToolHook{{
		Name: "count",
		Func: func(_ context.Context, p dashi.ToolPlan) (dashi.ToolDecision, error) {
			beforeTool = append(beforeTool, p.Call.Name)
			return dashi.Allow(""), nil
		},
	}}}
	client := dashitest.NewClient(
		dashitest.CallTool("s1", dashi.SearchToolsTool, `{"query":"refund order"}`),
		dashitest.CallTool("c1", "refund", `{"id":"A1"}`),
		dashitest.Reply("done"),
	)
	out := runSearch(t, client, searchTools(t, runs), hooks, llm.Settings{})
	if out.Stop.Kind != dashi.StopCompleted || runs["refund"].Load() != 1 {
		t.Fatalf("stop=%+v runs=%d", out.Stop, runs["refund"].Load())
	}
	if !slices.Equal(beforeTool, []string{"refund"}) {
		t.Fatalf("BeforeTool saw %q; the search must skip hooks", beforeTool)
	}
	inputs := client.Inputs()
	if got := toolNames(inputs[0].Tools); !slices.Equal(got, []string{"lookup", dashi.SearchToolsTool}) {
		t.Fatalf("first call sent %q", got)
	}
	if got := toolNames(inputs[1].Tools); !slices.Equal(got, []string{"lookup", dashi.SearchToolsTool, "refund"}) {
		t.Fatalf("second call sent %q", got)
	}
	for _, d := range inputs[1].Tools {
		if d.DeferLoading {
			t.Fatalf("Dashi mode sent a deferred flag on %s", d.Name)
		}
	}
	search := inputs[0].Tools[1].Description
	if !strings.Contains(search, "refund: Refund an order.") || strings.Contains(search, "Only on request") {
		t.Fatalf("search description %q", search)
	}
	// The description lists every deferred tool, loaded or not, so it does
	// not change when a tool loads and the cached prompt still matches.
	for i, in := range inputs[1:] {
		if in.Tools[1].Name != dashi.SearchToolsTool || in.Tools[1].Description != search {
			t.Fatalf("call %d: search description changed after a load: %q", i+2, in.Tools[1].Description)
		}
	}
	starts := modelStarts(out.Turn)
	for i, want := range [][]string{nil, {"refund"}, {"refund"}} {
		if !slices.Equal(starts[i].LoadedTools, want) || starts[i].ToolSearch != dashi.ToolSearchModeDashi {
			t.Fatalf("start %d: loaded=%q mode=%q", i, starts[i].LoadedTools, starts[i].ToolSearch)
		}
	}
	// The fact offers every deferred tool, so dispatch can bind them.
	if got := toolNames(starts[0].Tools); !slices.Equal(got, []string{"lookup", "refund", "get_weather", "send_email", dashi.SearchToolsTool}) {
		t.Fatalf("fact tools %q", got)
	}
	_, outcome := toolResultText(t, out.Turn, "s1")
	if string(outcome.Data) != `{"loaded_tools":["refund"]}` {
		t.Fatalf("search data %s", outcome.Data)
	}
	// Replay from the record gives the same view.
	view, err := out.Turn.View()
	if err != nil || view.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("replay: %v %+v", err, view.Stop)
	}
}

// The search shows in Runner.Stream as tool_decision, tool_started, and
// tool_finished steps, like any tool (UC-2).
func TestDashiSearchStreamsToolSteps(t *testing.T) {
	client := dashitest.NewClient(
		dashitest.CallTool("s1", dashi.SearchToolsTool, `{"names":["refund"]}`),
		dashitest.Reply("done"),
	)
	runner := dashi.Runner{Client: client, Tools: searchTools(t, map[string]*atomic.Int32{})}
	var kinds []dashi.StepKind
	for event, err := range runner.Stream(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "fixture"},
		Input: []llm.Message{llm.UserMessage(llm.Text("help"))},
	}) {
		if err != nil {
			t.Fatal(err)
		}
		if event.Step != nil && event.Step.Tool != nil && event.Step.Tool.Call.Name == dashi.SearchToolsTool {
			kinds = append(kinds, event.Step.Kind)
		}
	}
	if !slices.Equal(kinds, []dashi.StepKind{dashi.StepToolDecision, dashi.StepToolStarted, dashi.StepToolFinished}) {
		t.Fatalf("search steps streamed: %q", kinds)
	}
}

func TestDashiSearchNamesUnknownAndNoMatch(t *testing.T) {
	runs := map[string]*atomic.Int32{}
	client := dashitest.NewClient(
		dashitest.CallTools(
			tool.Call{ID: "s1", Name: dashi.SearchToolsTool, Args: []byte(`{"names":["send_email","nope","lookup"]}`)},
			tool.Call{ID: "s2", Name: dashi.SearchToolsTool, Args: []byte(`{"query":"zebra"}`)},
			tool.Call{ID: "s3", Name: dashi.SearchToolsTool, Args: []byte(`{}`)},
			tool.Call{ID: "s4", Name: dashi.SearchToolsTool, Args: []byte(`{"names":["send_email"]}`)},
		),
		dashitest.CallTools(
			tool.Call{ID: "s5", Name: dashi.SearchToolsTool, Args: []byte(`{"names":["refund"],"query":"refund an order"}`)},
		),
		dashitest.CallTools(
			tool.Call{ID: "s6", Name: dashi.SearchToolsTool, Args: []byte(`{"names":["get_weather"],"query":"zebra"}`)},
		),
		dashitest.Reply("done"),
	)
	out := runSearch(t, client, searchTools(t, runs), dashi.Hooks{}, llm.Settings{})
	text, _ := toolResultText(t, out.Turn, "s1")
	if !strings.Contains(text, "Loaded: send_email") || !strings.Contains(text, "No tool is named: nope.") ||
		!strings.Contains(text, "Already available; call directly: lookup.") {
		t.Fatalf("names result %q", text)
	}
	// A load shows each loaded tool's definition after the Loaded line, so
	// a model that reads the result sees the arguments.
	if first, _, _ := strings.Cut(text, "\n"); first != "Loaded: send_email. These tools are now callable." ||
		!strings.HasSuffix(text, "No tool is named: nope.\nDefinitions:\n"+
			`[{"type":"function","name":"send_email","description":"Send an email to a customer.",`+
			`"parameters":{"type":"object","required":["id"],"properties":{"id":{"type":"string"}}}}]`) {
		t.Fatalf("names result definitions %q", text)
	}
	text, _ = toolResultText(t, out.Turn, "s5")
	if !strings.Contains(text, "Loaded: refund.") || strings.Contains(text, "matched no") {
		t.Fatalf("names and query on one tool %q", text)
	}
	text, _ = toolResultText(t, out.Turn, "s6")
	if !strings.Contains(text, "Loaded: get_weather.") || !strings.Contains(text, "The query matched no other tool.") ||
		strings.Contains(text, "No tool matched") {
		t.Fatalf("names with a query that matched nothing %q", text)
	}
	text, _ = toolResultText(t, out.Turn, "s2")
	if !strings.Contains(text, "No tool matched") || !strings.Contains(text, "refund, get_weather") ||
		strings.Contains(text, "send_email") {
		t.Fatalf("no-match result %q", text)
	}
	text, o := toolResultText(t, out.Turn, "s3")
	if o.State != tool.StateFailed || !strings.Contains(text, "Pass query") {
		t.Fatalf("empty call %q", text)
	}
	text, _ = toolResultText(t, out.Turn, "s4")
	if !strings.Contains(text, "Already loaded: send_email") || strings.Contains(text, "Definitions:") {
		t.Fatalf("repeat %q", text)
	}
	if got := modelStarts(out.Turn)[1].LoadedTools; !slices.Equal(got, []string{"send_email"}) {
		t.Fatalf("loaded %q", got)
	}
}

// A call to a deferred tool that is not loaded runs and loads it (R-2), in
// both modes.
func TestCallToDeferredToolNotLoadedRunsAndLoads(t *testing.T) {
	for _, provider := range []bool{false, true} {
		runs := map[string]*atomic.Int32{}
		client := searchClient{dashitest.NewClient(
			dashitest.CallTool("c1", "get_weather", `{"id":"x"}`),
			dashitest.Reply("done"),
		), provider}
		out := runSearch(t, client, searchTools(t, runs), dashi.Hooks{}, llm.Settings{})
		if runs["get_weather"].Load() != 1 {
			t.Fatalf("provider=%v: tool did not run: %+v", provider, out.Stop)
		}
		starts := modelStarts(out.Turn)
		if !slices.Equal(starts[1].LoadedTools, []string{"get_weather"}) {
			t.Fatalf("provider=%v: loaded %q", provider, starts[1].LoadedTools)
		}
		in := client.Inputs()[1]
		if provider {
			if starts[0].ToolSearch != dashi.ToolSearchModeProvider ||
				len(in.Tools) != 4 || !in.Tools[1].DeferLoading ||
				!slices.Equal(in.OfferedLoadedTools, []string{"get_weather"}) {
				t.Fatalf("provider wire %+v offered %q", toolNames(in.Tools), in.OfferedLoadedTools)
			}
			// The tools are the first request's, defer flags included, so
			// the adapter can keep the prompt cache (see toolSearchReplay).
			if first := client.Inputs()[0].Tools; !reflect.DeepEqual(in.Tools, first) {
				t.Fatalf("provider tools changed: %+v, first %+v", in.Tools, first)
			}
		} else if got := toolNames(in.Tools); !slices.Equal(got, []string{"lookup", dashi.SearchToolsTool, "get_weather"}) {
			t.Fatalf("dashi wire %q", got)
		}
	}
}

// A call whose tool choice is not auto offers no search and clears every
// defer flag, in both modes; deferred tools not loaded are dropped.
func TestNonAutoToolChoiceDropsDeferredTools(t *testing.T) {
	for _, provider := range []bool{false, true} {
		for _, choice := range []llm.ToolChoice{
			{Mode: llm.ToolChoiceAny},
			{Mode: llm.ToolChoiceTool, Name: "send_email"},
		} {
			runs := map[string]*atomic.Int32{}
			history := []llm.Message{
				llm.UserMessage(llm.Text("earlier")),
				llm.AssistantMessage(llm.Text("ok")),
				llm.LoadedToolsMessage([]string{"refund"}),
			}
			client := searchClient{dashitest.NewClient(
				dashitest.CallTool("c1", "get_weather", `{"id":"x"}`),
				dashitest.Reply("done"),
			), provider}
			out := runSearch(t, client, searchTools(t, runs), dashi.Hooks{}, llm.Settings{ToolChoice: &choice}, history...)
			in := client.Inputs()[0]
			want := []string{"lookup", "refund"}
			dropped := "get_weather, send_email"
			if choice.Mode == llm.ToolChoiceTool {
				want, dropped = []string{"lookup", "refund", "send_email"}, "get_weather"
			}
			if got := toolNames(in.Tools); !slices.Equal(got, want) || len(in.OfferedLoadedTools) != 0 {
				t.Fatalf("provider=%v %s: wire %q offered %q", provider, choice.Mode, got, in.OfferedLoadedTools)
			}
			for _, d := range in.Tools {
				if d.DeferLoading {
					t.Fatalf("flag left on %s", d.Name)
				}
			}
			if got := loadedToolsMessages(in.Messages); len(got) != 1 {
				t.Fatalf("request holds loaded-tools messages %q, want one", got)
			}
			var warned bool
			for _, s := range out.Turn.Steps {
				for _, w := range s.Warnings {
					if w.Code == dashi.WarningDeferredToolsDropped && strings.HasSuffix(w.Message, dropped) {
						warned = true
					}
				}
			}
			start := modelStarts(out.Turn)[0]
			if !warned || !slices.Equal(start.LoadedTools, []string{"refund"}) || start.ToolSearch == "" {
				t.Fatalf("provider=%v %s: warned=%v start=%+v", provider, choice.Mode, warned, start)
			}
			// A dropped tool still runs when called (B1).
			if runs["get_weather"].Load() != 1 {
				t.Fatalf("dropped tool did not run")
			}
		}
	}
}

func TestLoadedToolsCarryAcrossTurnsAndHooksHide(t *testing.T) {
	runs := map[string]*atomic.Int32{}
	tools := searchTools(t, runs)
	client := dashitest.NewClient(
		dashitest.CallTool("s1", dashi.SearchToolsTool, `{"names":["refund"]}`),
		dashitest.Reply("first"),
	)
	first := runSearch(t, client, tools, dashi.Hooks{}, llm.Settings{})
	msgs, err := dashi.TurnMessages(first.Turn)
	if err != nil {
		t.Fatal(err)
	}
	last := msgs[len(msgs)-1]
	if last.Content[0].Kind != llm.ContentLoadedTools || !slices.Equal(last.Content[0].LoadedTools, []string{"refund"}) {
		t.Fatalf("turn messages end with %+v", last)
	}
	history, warnings := dashi.BuildHistory([]dashi.Turn{first.Turn})
	if len(warnings) != 0 {
		t.Fatal(warnings)
	}
	hide := dashi.Hooks{BeforeModel: []dashi.ModelHook{{
		Name: "hide",
		Func: func(context.Context, dashi.ModelPlan) (dashi.ModelDecision, error) {
			return dashi.ModelDecision{Hide: []string{"get_weather"}}, nil
		},
	}}}
	client2 := dashitest.NewClient(dashitest.Reply("second"))
	second := runSearch(t, client2, tools, hide, llm.Settings{}, history...)
	in := client2.Inputs()[0]
	if got := toolNames(in.Tools); !slices.Equal(got, []string{"lookup", dashi.SearchToolsTool, "refund"}) {
		t.Fatalf("second turn wire %q", got)
	}
	if strings.Contains(in.Tools[1].Description, "get_weather") {
		t.Fatal("a hidden tool is still searchable")
	}
	if got := modelStarts(second.Turn)[0].LoadedTools; !slices.Equal(got, []string{"refund"}) {
		t.Fatalf("second turn loaded %q", got)
	}
	// The request keeps the history's loaded-tools message for the
	// adapter, which reads it and drops it before the wire.
	if got := loadedToolsMessages(in.Messages); len(got) != 1 || !slices.Equal(got[0], []string{"refund"}) {
		t.Fatalf("request holds loaded-tools messages %q, want one", got)
	}
	// The newest turn's message repeats the set: the last one wins.
	msgs, _ = dashi.TurnMessages(second.Turn)
	if got := msgs[len(msgs)-1].Content[0].LoadedTools; !slices.Equal(got, []string{"refund"}) {
		t.Fatalf("second turn message %q", got)
	}
}

func TestProviderModeOffersLoadedFromProviderResult(t *testing.T) {
	origin := content.Origin{Provider: dashitest.Provider, API: dashitest.API, Model: "fixture", Scope: "dashitest"}
	search := llm.Result{
		Message: llm.AssistantMessage(
			llm.Content{Kind: llm.ContentProviderToolUse, ProviderToolUse: &llm.ProviderToolUse{
				ID: "srv1", Name: "tool_search", Type: "server_tool_use", Origin: origin, Input: json.RawMessage(`{}`),
			}, Replay: &llm.Opaque{Version: 1, Origin: origin, Type: "server_tool_use", Unit: llm.OpaqueUnitContentBlock, Raw: json.RawMessage(`{}`)}},
			llm.Content{Kind: llm.ContentProviderToolResult, ProviderToolResult: &llm.ProviderToolResult{
				CallID: "srv1", Type: "tool_search_tool_result", Origin: origin, LoadedTools: []string{"send_email", "crm_lookup"},
			}, Replay: &llm.Opaque{Version: 1, Origin: origin, Type: "tool_search_tool_result", Unit: llm.OpaqueUnitContentBlock, Raw: json.RawMessage(`{}`)}},
			llm.Content{Kind: llm.ContentToolCall, ToolCall: &tool.Call{ID: "c1", Name: "send_email", Args: []byte(`{"id":"x"}`)}},
		),
		Stop: llm.Stop{Kind: llm.StopToolUse},
	}
	runs := map[string]*atomic.Int32{}
	client := searchClient{dashitest.NewClient(search, dashitest.Reply("done")), true}
	out := runSearch(t, client, searchTools(t, runs), dashi.Hooks{}, llm.Settings{})
	if out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop %+v", out.Stop)
	}
	in := client.Inputs()[1]
	if !slices.Equal(in.OfferedLoadedTools, []string{"send_email"}) {
		t.Fatalf("offered loaded %q", in.OfferedLoadedTools)
	}
	// crm_lookup is not a runner tool (an MCP connector's, say), so the
	// loaded set leaves it out: it holds only function tools.
	if got := modelStarts(out.Turn)[1].LoadedTools; !slices.Equal(got, []string{"send_email"}) {
		t.Fatalf("loaded %q", got)
	}
	// A hook hides send_email after the search loaded it: it is no longer
	// offered or sent in full, so the adapter drops the search.
	hide := dashi.Hooks{BeforeModel: []dashi.ModelHook{{
		Name: "hide",
		Func: func(_ context.Context, plan dashi.ModelPlan) (dashi.ModelDecision, error) {
			if plan.Turn.ModelCalls == 0 {
				return dashi.ModelDecision{}, nil
			}
			return dashi.ModelDecision{Hide: []string{"send_email"}}, nil
		},
	}}}
	client = searchClient{dashitest.NewClient(search, dashitest.Reply("done")), true}
	runSearch(t, client, searchTools(t, runs), hide, llm.Settings{})
	in = client.Inputs()[1]
	if slices.Contains(toolNames(in.Tools), "send_email") || len(in.OfferedLoadedTools) != 0 {
		t.Fatalf("hidden: wire %q offered %q", toolNames(in.Tools), in.OfferedLoadedTools)
	}
	// The input still ends with this Turn's loaded set, which no history
	// message holds yet, so the adapter's replay rule knows send_email is
	// a function tool, not a deferred connector's (#434). The first call
	// has no set to add.
	if got := loadedToolsMessages(client.Inputs()[0].Messages); len(got) != 0 {
		t.Fatalf("first call holds loaded-tools messages %q", got)
	}
	last := in.Messages[len(in.Messages)-1]
	if last.Content[0].Kind != llm.ContentLoadedTools || !slices.Equal(last.Content[0].LoadedTools, []string{"send_email"}) {
		t.Fatalf("hidden: input ends with %+v", last)
	}
}

func TestSearchToolsNameIsReserved(t *testing.T) {
	f, _ := tool.Func(dashi.SearchToolsTool, "Mine.", func(context.Context, tool.Call, struct{}) (tool.Outcome, error) {
		return tool.Succeeded(""), nil
	})
	out := runSearch(t, dashitest.NewClient(dashitest.Reply("x")), tool.List{f}, dashi.Hooks{}, llm.Settings{})
	if out.Stop.Kind != dashi.StopFailed || out.Stop.Reason != "tool name is reserved for tool search" {
		t.Fatalf("stop %+v", out.Stop)
	}
}

func TestReplayRejectsChangedLoadedTools(t *testing.T) {
	runs := map[string]*atomic.Int32{}
	client := dashitest.NewClient(
		dashitest.CallTool("s1", dashi.SearchToolsTool, `{"names":["refund"]}`),
		dashitest.Reply("done"),
	)
	out := runSearch(t, client, searchTools(t, runs), dashi.Hooks{}, llm.Settings{})
	turn := out.Turn
	turn.Steps = slices.Clone(turn.Steps)
	for i, s := range turn.Steps {
		if s.Kind == dashi.StepModelCallStarted && len(s.Model.LoadedTools) > 0 {
			m := *s.Model
			m.LoadedTools = []string{"get_weather"}
			turn.Steps[i].Model = &m
		}
	}
	if _, err := turn.View(); err == nil || !strings.Contains(err.Error(), "loaded tools") {
		t.Fatalf("tampered record replayed: %v", err)
	}
}

func TestDeferredProviderToolIsSentInFullWithWarning(t *testing.T) {
	web := tool.Tool{Definition: tool.Definition{
		Name: "web_search", Kind: tool.KindProviderTool, DeferLoading: true,
		ProviderTool: &tool.ProviderToolSpec{Provider: dashitest.Provider, API: dashitest.API, Type: "web_search"},
	}}
	client := dashitest.NewClient(dashitest.Reply("done"))
	out := runSearch(t, client, tool.List{web}, dashi.Hooks{}, llm.Settings{})
	if len(client.Inputs()) == 0 {
		t.Fatalf("stop %+v", out.Stop)
	}
	in := client.Inputs()[0]
	if len(in.Tools) != 1 || in.Tools[0].DeferLoading {
		t.Fatalf("wire %+v", in.Tools)
	}
	start := modelStarts(out.Turn)[0]
	var warned bool
	for _, s := range out.Turn.Steps {
		for _, w := range s.Warnings {
			warned = warned || w.Code == dashi.WarningDeferLoadingIgnored
		}
	}
	if !warned || start.ToolSearch != "" {
		t.Fatalf("warned=%v mode=%q", warned, start.ToolSearch)
	}
}

// manyDeferred returns n deferred tools named tool_000 onward, each with a
// short description.
func manyDeferred(t *testing.T, n int) tool.Toolset {
	t.Helper()
	var list tool.List
	for i := range n {
		f, err := tool.Func(fmt.Sprintf("tool_%03d", i), fmt.Sprintf("Handles case %03d.", i),
			func(context.Context, tool.Call, searchArgs) (tool.Outcome, error) {
				return tool.Succeeded("ok"), nil
			})
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, f)
	}
	return tool.DeferLoading(list)
}

// A query with no match among 300 deferred tools lists the first 200 names
// and the count of the rest.
func TestDashiSearchNoMatchListsAtMost200Names(t *testing.T) {
	client := dashitest.NewClient(
		dashitest.CallTool("s1", dashi.SearchToolsTool, `{"query":"zebra"}`),
		dashitest.Reply("done"),
	)
	out := runSearch(t, client, manyDeferred(t, 300), dashi.Hooks{}, llm.Settings{})
	text, o := toolResultText(t, out.Turn, "s1")
	if o.State != tool.StateSucceeded || !strings.Contains(text, "No tool matched") ||
		!strings.Contains(text, "tool_000, tool_001") || !strings.Contains(text, "tool_199 (and 100 more)") ||
		strings.Contains(text, "tool_200") {
		t.Fatalf("no-match result %q", text)
	}
}

// The search tool lists each deferred tool with its short description up
// to 200 tools, and names only past that.
func TestSearchToolDescriptionNamesOnlyPast200Tools(t *testing.T) {
	description := func(n int) string {
		client := dashitest.NewClient(dashitest.Reply("done"))
		runSearch(t, client, manyDeferred(t, n), dashi.Hooks{}, llm.Settings{})
		for _, d := range client.Inputs()[0].Tools {
			if d.Name == dashi.SearchToolsTool {
				return d.Description
			}
		}
		t.Fatalf("%d tools: no search tool", n)
		return ""
	}
	if got := description(200); !strings.Contains(got, "\ntool_000: Handles case 000.") ||
		!strings.Contains(got, "\ntool_199: Handles case 199.") || strings.Contains(got, "more; search by query") {
		t.Fatalf("200 tools: %q", got)
	}
	got := description(201)
	if !strings.Contains(got, "\ntool_000\n") || strings.Contains(got, "Handles case") ||
		!strings.HasSuffix(got, "\ntool_199\n(and 1 more; search by query)") {
		t.Fatalf("201 tools: %q", got)
	}
}

// With two loaded-tools messages in history, the last names the set.
func TestLastLoadedToolsMessageWins(t *testing.T) {
	runs := map[string]*atomic.Int32{}
	client := dashitest.NewClient(dashitest.Reply("done"))
	out := runSearch(t, client, searchTools(t, runs), dashi.Hooks{}, llm.Settings{},
		llm.UserMessage(llm.Text("one")),
		llm.AssistantMessage(llm.Text("ok")),
		llm.LoadedToolsMessage([]string{"refund"}),
		llm.UserMessage(llm.Text("two")),
		llm.AssistantMessage(llm.Text("ok")),
		llm.LoadedToolsMessage([]string{"get_weather", "send_email"}),
	)
	if got := modelStarts(out.Turn)[0].LoadedTools; !slices.Equal(got, []string{"get_weather", "send_email"}) {
		t.Fatalf("loaded %q", got)
	}
	in := client.Inputs()[0]
	if got := toolNames(in.Tools); !slices.Equal(got, []string{"lookup", dashi.SearchToolsTool, "get_weather", "send_email"}) {
		t.Fatalf("wire %q", got)
	}
	// Only the last message reaches the request, for the adapter to read.
	if got := loadedToolsMessages(in.Messages); len(got) != 1 || !slices.Equal(got[0], []string{"get_weather", "send_email"}) {
		t.Fatalf("request holds loaded-tools messages %q", got)
	}
}

// Tool choice none offers no search and clears every flag, in both modes,
// and drops the deferred tools that are not loaded with one warning.
func TestToolChoiceNoneDropsDeferredTools(t *testing.T) {
	for _, provider := range []bool{false, true} {
		runs := map[string]*atomic.Int32{}
		client := searchClient{dashitest.NewClient(dashitest.Reply("done")), provider}
		choice := llm.ToolChoice{Mode: llm.ToolChoiceNone}
		out := runSearch(t, client, searchTools(t, runs), dashi.Hooks{}, llm.Settings{ToolChoice: &choice},
			llm.UserMessage(llm.Text("earlier")),
			llm.AssistantMessage(llm.Text("ok")),
			llm.LoadedToolsMessage([]string{"refund"}),
		)
		in := client.Inputs()[0]
		if got := toolNames(in.Tools); !slices.Equal(got, []string{"lookup", "refund"}) || len(in.OfferedLoadedTools) != 0 {
			t.Fatalf("provider=%v: wire %q offered %q", provider, got, in.OfferedLoadedTools)
		}
		for _, d := range in.Tools {
			if d.DeferLoading {
				t.Fatalf("provider=%v: flag left on %s", provider, d.Name)
			}
		}
		var dropped []string
		for _, s := range out.Turn.Steps {
			for _, w := range s.Warnings {
				if w.Code == dashi.WarningDeferredToolsDropped {
					dropped = append(dropped, w.Message)
				}
			}
		}
		if len(dropped) != 1 || !strings.HasSuffix(dropped[0], "get_weather, send_email") {
			t.Fatalf("provider=%v: warnings %q", provider, dropped)
		}
	}
}

// A call whose tool choice is not auto sends a deferred provider tool in
// full, flag cleared, with a defer_loading_ignored warning, in both modes;
// it is not dropped (R-5).
func TestNonAutoToolChoiceKeepsDeferredProviderTool(t *testing.T) {
	for _, provider := range []bool{false, true} {
		runs := map[string]*atomic.Int32{}
		web := tool.Tool{Definition: tool.Definition{
			Name: "web_search", Kind: tool.KindProviderTool, DeferLoading: true,
			ProviderTool: &tool.ProviderToolSpec{Provider: dashitest.Provider, API: dashitest.API, Type: "web_search"},
		}}
		tools := tool.Join(searchTools(t, runs), tool.List{web})
		client := searchClient{dashitest.NewClient(dashitest.Reply("done")), provider}
		choice := llm.ToolChoice{Mode: llm.ToolChoiceAny}
		out := runSearch(t, client, tools, dashi.Hooks{}, llm.Settings{ToolChoice: &choice})
		in := client.Inputs()[0]
		if got := toolNames(in.Tools); !slices.Equal(got, []string{"lookup", "web_search"}) {
			t.Fatalf("provider=%v: wire %q", provider, got)
		}
		for _, d := range in.Tools {
			if d.DeferLoading {
				t.Fatalf("provider=%v: flag left on %s", provider, d.Name)
			}
		}
		var ignored, dropped []string
		for _, s := range out.Turn.Steps {
			for _, w := range s.Warnings {
				switch w.Code {
				case dashi.WarningDeferLoadingIgnored:
					ignored = append(ignored, w.Message)
				case dashi.WarningDeferredToolsDropped:
					dropped = append(dropped, w.Message)
				}
			}
		}
		// Dashi mode cannot defer a provider tool on any call; provider
		// mode sends it in full only because of the tool choice.
		reason := "the destination cannot defer these tools"
		if provider {
			reason = "tool choice any sends these tools in full"
		}
		if len(ignored) != 1 || !strings.HasPrefix(ignored[0], reason) || !strings.HasSuffix(ignored[0], "web_search") ||
			len(dropped) != 1 || strings.Contains(dropped[0], "web_search") {
			t.Fatalf("provider=%v: ignored %q dropped %q", provider, ignored, dropped)
		}
		if start := modelStarts(out.Turn)[0]; start.ToolSearch == "" {
			t.Fatalf("provider=%v: mode cleared", provider)
		}
	}
}
