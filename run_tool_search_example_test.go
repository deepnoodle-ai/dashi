package dashi_test

import (
	"context"
	"fmt"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/dashitest"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// Deferred tools keep their full definitions out of the request until the
// model loads them. On a model without its own tool search, Dashi offers
// dashi_search_tools, which lists each deferred tool by its first sentence.
// The model searches, the next call sends the loaded tool in full after the
// others, and the model calls it.
func ExampleRunner_deferLoading() {
	ctx := context.Background()
	type order struct {
		ID string `json:"id" jsonschema:"The order ID."`
	}
	refund, _ := tool.Func("refund", "Refund an order. Use it only when the customer asks.",
		func(context.Context, tool.Call, order) (tool.Outcome, error) {
			return tool.Succeeded("refunded"), nil
		})
	weather, _ := tool.Func("get_weather", "Current weather for a city.",
		func(context.Context, tool.Call, struct{}) (tool.Outcome, error) {
			return tool.Succeeded("sunny"), nil
		})
	lookup, _ := tool.Func("lookup_account", "Look up the customer's account.",
		func(context.Context, tool.Call, struct{}) (tool.Outcome, error) {
			return tool.Succeeded("account 7"), nil
		})
	client := dashitest.NewClient(
		dashitest.CallTool("c1", dashi.SearchToolsTool, `{"query":"refund an order"}`),
		dashitest.CallTool("c2", "refund", `{"id":"A1"}`),
		dashitest.Reply("Refunded order A1."),
	)
	runner := dashi.Runner{
		Client: client,
		Tools: tool.Join(
			tool.List{lookup}, // not deferred
			tool.DeferLoading(tool.List{refund, weather}), // short descriptions only
		),
	}
	out, _ := runner.Run(ctx, dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "fixture"},
		Input: []llm.Message{llm.UserMessage(llm.Text("Please refund order A1."))},
	})
	for i, in := range client.Inputs() {
		var names []string
		for _, d := range in.Tools {
			names = append(names, d.Name)
		}
		fmt.Println("call", i+1, "sends", names)
	}
	for _, step := range out.Turn.Steps {
		if step.Kind == dashi.StepModelCallStarted {
			fmt.Println(step.Model.ToolSearch, "loaded before call:", step.Model.LoadedTools)
		}
	}
	fmt.Println(out.Reply)
	// Output:
	// call 1 sends [lookup_account dashi_search_tools]
	// call 2 sends [lookup_account dashi_search_tools refund]
	// call 3 sends [lookup_account dashi_search_tools refund]
	// dashi loaded before call: []
	// dashi loaded before call: [refund]
	// dashi loaded before call: [refund]
	// Refunded order A1.
}
