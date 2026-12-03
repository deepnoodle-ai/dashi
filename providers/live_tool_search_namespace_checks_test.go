//go:build live

package providers_test

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

// Namespace checks that were one-off raw probes before (docs/dev/live-tests.md,
// "OpenAI tool namespaces"). Run with:
// DASHI_LIVE_TEST=1 OPENAI_API_KEY=... ANTHROPIC_API_KEY=... \
// go test -tags live ./providers -run TestLiveOpenAINamespaceChecks -v
// gpt-6-luna and Haiku 5.5, about ten small paid calls: a search in a
// 40-tool namespace whose loads the Turn records; the model finding
// issue_refund through an automatic description; and a history moving
// Anthropic to OpenAI and back to Anthropic.
func TestLiveOpenAINamespaceChecks(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	const model = "gpt-6-luna"
	gpt := liveClient(t, "OPENAI", func(key string) (llm.Client, error) {
		return responses.New(responses.Config{APIKey: key})
	})
	run := func(t *testing.T, client llm.Client, model string, tools tool.Toolset, history []llm.Message, ask string) dashi.RunResult {
		t.Helper()
		out, err := (&dashi.Runner{Client: client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent:   dashi.Agent{Model: model, Instructions: liveShopSystem},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text(ask))},
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("%s: stop %+v", model, out.Stop)
		}
		return out
	}
	t.Run("forty", func(t *testing.T) {
		var specs [][2]string
		for i := 1; i <= 40; i++ {
			specs = append(specs, [2]string{
				fmt.Sprintf("warehouse_%02d_stock", i),
				fmt.Sprintf("Units in stock for a product at warehouse %d.", i),
			})
		}
		tools := tool.Join(
			tool.List{liveFunc(t, "shop_hours", "Opening hours of the shop.", "9 to 5.")},
			tool.DeferLoading(liveFuncs(t, "12 units.", specs...), tool.WithNamespace("inventory", "Stock levels per warehouse.")),
		)
		out := run(t, gpt, model, tools, nil, "How many units of product P1 are in stock at warehouse 7?")
		starts, ran := liveToolSearchReport(t, out)
		loaded := starts[len(starts)-1].LoadedTools
		t.Logf("40-tool namespace: loaded %d tools, ran %v", len(loaded), ran)
		if len(loaded) == 0 || !slices.Contains(ran, "warehouse_07_stock") {
			t.Fatalf("loaded %v ran %v", loaded, ran)
		}
		for _, name := range loaded {
			if !strings.HasPrefix(name, "warehouse_") {
				t.Fatalf("loaded %q from outside the namespace", name)
			}
		}
	})
	t.Run("automatic", func(t *testing.T) {
		// Two unclearly named namespaces with automatic descriptions.
		tools := tool.Join(
			tool.List{liveFunc(t, "shop_hours", "Opening hours of the shop.", "9 to 5.")},
			tool.DeferLoading(liveFuncs(t, "Done.",
				[2]string{"issue_refund", "Issue a refund for an order by its ID."},
				[2]string{"lookup_order", "Order details by its ID."},
				[2]string{"update_address", "Change the delivery address of an order."},
			), tool.WithNamespace("svc_a", "")),
			tool.DeferLoading(liveFuncs(t, "Sunny.",
				[2]string{"city_conditions", "Current weather for a city."},
				[2]string{"city_outlook", "Weather forecast for a city."},
			), tool.WithNamespace("svc_b", "")),
		)
		out := run(t, gpt, model, tools, nil, "I want my money back for order A1.")
		_, ran := liveToolSearchReport(t, out)
		if !slices.Contains(ran, "issue_refund") {
			t.Fatalf("ran %v", ran)
		}
	})
	t.Run("round trip", func(t *testing.T) {
		claude := liveClient(t, "ANTHROPIC", func(key string) (llm.Client, error) {
			return messages.New(messages.Config{APIKey: key})
		})
		const haiku = "claude-haiku-5-5"
		tools := liveNamespaceTools(t)
		var history []llm.Message
		for _, leg := range []struct {
			client      llm.Client
			model, ask  string
			wantRanTool string
		}{
			{claude, haiku, "Please refund order A1.", "refund_order"},
			{gpt, model, "What is the weather in Paris?", "get_weather"},
			{claude, haiku, "Where is order A1 now?", "track_order"},
		} {
			out := run(t, leg.client, leg.model, tools, history, leg.ask)
			_, ran := liveToolSearchReport(t, out)
			t.Logf("%s: ran %v", leg.model, ran)
			if !slices.Contains(ran, leg.wantRanTool) {
				t.Fatalf("%s: ran %v, want %s", leg.model, ran, leg.wantRanTool)
			}
			turn, err := dashi.TurnMessages(out.Turn)
			if err != nil {
				t.Fatal(err)
			}
			history = append(history, turn...)
		}
	})
	t.Run("flat handoff", func(t *testing.T) {
		// A call Dashi builds for a flat deferred tool names the tool as
		// its namespace, as OpenAI's own call does.
		claude := liveClient(t, "ANTHROPIC", func(key string) (llm.Client, error) {
			return messages.New(messages.Config{APIKey: key})
		})
		bodies := &liveBodies{}
		recorded := liveClient(t, "OPENAI", func(key string) (llm.Client, error) {
			return responses.New(responses.Config{APIKey: key, Client: bodies.client()})
		})
		out := run(t, claude, "claude-haiku-5-5", liveSearchTools(t), nil, "Please refund order A1.")
		if _, ran := liveToolSearchReport(t, out); !slices.Contains(ran, "refund_order") {
			t.Fatalf("Anthropic ran %v", ran)
		}
		history, err := dashi.TurnMessages(out.Turn)
		if err != nil {
			t.Fatal(err)
		}
		next := run(t, recorded, model, liveSearchTools(t), history, "What is the weather in Paris?")
		_, ran := liveToolSearchReport(t, next)
		calls := bodies.callsAt(t, 0)
		t.Logf("built call namespaces: %v; OpenAI ran %v", calls, ran)
		if calls["refund_order"] != "refund_order" || slices.Contains(ran, "refund_order") {
			t.Fatalf("built call namespaces %v, ran %v", calls, ran)
		}
	})
}

// liveFunc is a tool that always replies reply.
func liveFunc(t *testing.T, name, description, reply string) tool.Tool {
	t.Helper()
	f, err := tool.Func(name, description, func(context.Context, tool.Call, struct {
		Value string `json:"value" description:"The product, order ID, or city."`
	}) (tool.Outcome, error) {
		return tool.Succeeded(reply), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// liveFuncs returns a tool per name and description, each replying reply.
func liveFuncs(t *testing.T, reply string, specs ...[2]string) tool.List {
	t.Helper()
	var out tool.List
	for _, s := range specs {
		out = append(out, liveFunc(t, s[0], s[1], reply))
	}
	return out
}
