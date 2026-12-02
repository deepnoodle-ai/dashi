package dashi_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/dashitest"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// namespaceTools returns lookup (not deferred, in namespace crm), refund
// and get_order (deferred in crm, two descriptions), and get_weather and
// get_rain (deferred in weather, no description).
func namespaceTools(t *testing.T) tool.Toolset {
	t.Helper()
	mk := func(name, description string, ns tool.Namespace) tool.Tool {
		f, err := tool.Func(name, description, func(context.Context, tool.Call, searchArgs) (tool.Outcome, error) {
			return tool.Succeeded(name + " done"), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		f.Definition.Namespace = ns
		return f
	}
	crm := func(d string) tool.Namespace { return tool.Namespace{Name: "crm", Description: d} }
	return tool.Join(
		tool.List{mk("lookup", "Look up an account.", crm("Accounts."))},
		tool.DeferLoading(tool.List{
			mk("refund", "Refund an order.", crm("Customer records.")),
			mk("get_order", "Find an order.", crm("Orders and refunds.")),
		}),
		tool.DeferLoading(tool.List{
			mk("get_weather", "Current weather for a city.", tool.Namespace{}),
			mk("get_rain", "Chance of rain.", tool.Namespace{}),
		}, tool.WithNamespace("weather", "")),
	)
}

// In provider mode the wire copies carry each namespace's final name and
// description; the fact keeps the toolset's definitions; two descriptions
// for one name give one namespace_merged warning per call.
func TestProviderModeSettlesNamespaces(t *testing.T) {
	client := searchClient{dashitest.NewClient(
		dashitest.CallTool("c1", "refund", `{"id":"A1"}`),
		dashitest.Reply("done"),
	), true}
	out := runSearch(t, client, namespaceTools(t), dashi.Hooks{}, llm.Settings{})
	if out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop %+v", out.Stop)
	}
	in := client.Inputs()[0]
	got := map[string]tool.Namespace{}
	for _, d := range in.Tools {
		got[d.Name] = d.Namespace
	}
	want := map[string]tool.Namespace{
		"lookup":      {},
		"refund":      {Name: "crm", Description: "Customer records."},
		"get_order":   {Name: "crm", Description: "Customer records."},
		"get_weather": {Name: "weather", Description: "get_weather: Current weather for a city; get_rain: Chance of rain."},
		"get_rain":    {Name: "weather", Description: "get_weather: Current weather for a city; get_rain: Chance of rain."},
	}
	for name, ns := range want {
		if got[name] != ns {
			t.Errorf("%s: wire namespace %+v, want %+v", name, got[name], ns)
		}
	}
	start := modelStarts(out.Turn)[0]
	for _, d := range start.Tools {
		if d.Name == "get_order" && d.Namespace.Description != "Orders and refunds." {
			t.Fatalf("fact namespace %+v", d.Namespace)
		}
	}
	var merged int
	for _, s := range out.Turn.Steps {
		for _, w := range s.Warnings {
			if w.Code == dashi.WarningNamespaceMerged {
				merged++
				if s.Kind != dashi.StepModelCallStarted || !strings.HasSuffix(w.Message, ": crm") {
					t.Fatalf("warning on %s: %q", s.Kind, w.Message)
				}
			}
		}
	}
	if merged != 2 {
		t.Fatalf("%d namespace_merged warnings, want one per call", merged)
	}
	if _, err := out.Turn.View(); err != nil {
		t.Fatalf("replay: %v", err)
	}
}

// Dashi mode and a forced tool choice send no namespace grouping (no
// tool is deferred on the wire), and Dashi search lists one line per tool.
func TestNamespacesOffProviderSearch(t *testing.T) {
	client := searchClient{dashitest.NewClient(dashitest.Reply("done")), false}
	runSearch(t, client, namespaceTools(t), dashi.Hooks{}, llm.Settings{})
	in := client.Inputs()[0]
	if got := toolNames(in.Tools); !slices.Equal(got, []string{"lookup", dashi.SearchToolsTool}) {
		t.Fatalf("Dashi mode wire %q", got)
	}
	search := in.Tools[1].Description
	for _, line := range []string{"\nrefund: Refund an order.", "\nget_order: Find an order.", "\nget_weather: Current weather for a city.", "\nget_rain: Chance of rain."} {
		if !strings.Contains(search, line) {
			t.Fatalf("search description lacks %q: %q", line, search)
		}
	}
	if strings.Contains(search, "crm") || strings.Contains(search, "\nweather") {
		t.Fatalf("search description names a namespace: %q", search)
	}

	client = searchClient{dashitest.NewClient(dashitest.CallTool("c1", "refund", `{"id":"A1"}`), dashitest.Reply("done")), true}
	runSearch(t, client, namespaceTools(t), dashi.Hooks{}, llm.Settings{ToolChoice: &llm.ToolChoice{Mode: llm.ToolChoiceAny}})
	for _, d := range client.Inputs()[0].Tools {
		if d.DeferLoading {
			t.Fatalf("forced choice deferred %s", d.Name)
		}
	}
}
