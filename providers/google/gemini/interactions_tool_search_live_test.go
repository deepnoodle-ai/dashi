//go:build live

package gemini_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/tool"
)

// Gemini tool search qualification (docs/design/tool-search.md). Run with:
// DASHI_LIVE_TEST=1 GEMINI_API_KEY=... ANTHROPIC_API_KEY=... go test -tags
// live ./providers/google/gemini -run TestLiveInteractionsToolSearch -v
// gemini-3.8-flash and claude-haiku-5-5, small paid calls: a turn that
// searches, loads, and calls a deferred tool; a second Turn replaying the
// search; a call with tool choice any; handoffs to and from Anthropic;
// and 30 tools in full against deferred.
func TestLiveInteractionsToolSearch(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	const model, claudeModel = "gemini-3.8-flash", "claude-haiku-5-5"
	key, claudeKey := os.Getenv("GEMINI_API_KEY"), os.Getenv("ANTHROPIC_API_KEY")
	if key == "" || claudeKey == "" {
		t.Skip("set GEMINI_API_KEY and ANTHROPIC_API_KEY")
	}
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	claude, err := messages.New(messages.Config{APIKey: claudeKey})
	if err != nil {
		t.Fatal(err)
	}
	tools := liveShopTools(t)
	run := func(t *testing.T, c llm.Client, model string, history []llm.Message, ask string, settings llm.Settings) dashi.RunResult {
		t.Helper()
		out, err := (&dashi.Runner{Client: c, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent:   dashi.Agent{Model: model, Instructions: liveShopInstructions, Settings: settings},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text(ask))},
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("stop = %+v", out.Stop)
		}
		return out
	}
	messagesOf := func(t *testing.T, out dashi.RunResult) []llm.Message {
		t.Helper()
		history, err := dashi.TurnMessages(out.Turn)
		if err != nil {
			t.Fatal(err)
		}
		return history
	}

	out := run(t, client, model, nil, "What is the weather in Paris right now?", llm.Settings{})
	starts, ran := liveSearchReport(t, out)
	last := starts[len(starts)-1]
	if !slices.Contains(ran, "get_weather") || last.ToolSearch != dashi.ToolSearchModeProvider ||
		!slices.Contains(last.LoadedTools, "get_weather") {
		t.Fatalf("turn: ran %v mode %q loaded %v", ran, last.ToolSearch, last.LoadedTools)
	}
	history := messagesOf(t, out)

	t.Run("replay", func(t *testing.T) {
		next := run(t, client, model, history, "And in Rome?", llm.Settings{})
		starts, _ := liveSearchReport(t, next)
		if n := omissions(next.Turn); n != 0 || !slices.Contains(starts[0].LoadedTools, "get_weather") {
			t.Fatalf("omissions %d loaded %v", n, starts[0].LoadedTools)
		}
	})
	t.Run("any", func(t *testing.T) {
		next, err := (&dashi.Runner{Client: client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent: dashi.Agent{Model: model, Instructions: liveShopInstructions, Settings: llm.Settings{
				ToolChoice: &llm.ToolChoice{Mode: llm.ToolChoiceAny},
			}, Limits: dashi.Limits{ModelCalls: 1}},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text("And in Rome?"))},
		})
		if err != nil {
			t.Fatal(err)
		}
		starts, _ := liveSearchReport(t, next)
		if len(starts) == 0 || starts[0].Result == nil || starts[0].Result.Stop.Kind == "" {
			t.Fatalf("any call: stop %+v", next.Stop)
		}
	})
	t.Run("to-anthropic", func(t *testing.T) {
		next := run(t, claude, claudeModel, history, "And how much does refunding order A-17 cost? Refund it.", llm.Settings{})
		_, ran := liveSearchReport(t, next)
		if n := firstOmissions(next.Turn); n != 2 || len(ran) == 0 {
			t.Fatalf("first call omitted %d, want Gemini's search pair; ran %v", n, ran)
		}
	})
	t.Run("from-anthropic", func(t *testing.T) {
		first := run(t, claude, claudeModel, nil, "What is the weather in Paris right now?", llm.Settings{})
		_, ran := liveSearchReport(t, first)
		if !slices.Contains(ran, "get_weather") {
			t.Fatalf("Anthropic turn did not call get_weather: %v", ran)
		}
		next := run(t, client, model, messagesOf(t, first), "Track order A-17, please.", llm.Settings{})
		_, ran = liveSearchReport(t, next)
		if n := firstOmissions(next.Turn); n != 2 || !slices.Contains(ran, "track_order") {
			t.Fatalf("first call omitted %d, want Anthropic's search pair; ran %v", n, ran)
		}
	})
	t.Run("tokens", func(t *testing.T) {
		var fields []string
		for j := range 12 {
			fields = append(fields, fmt.Sprintf(`"field_%d":{"type":"string","description":`+
				`"Detailed description of field number %d, used to record extra order information for the shop log."}`, j, j))
		}
		schema := `{"type":"object","properties":{` + strings.Join(fields, ",") + `}}`
		var defs []tool.Definition
		for i := range 30 {
			defs = append(defs, tool.Definition{
				Name:        fmt.Sprintf("shop_action_%02d", i),
				Description: fmt.Sprintf("Run shop action number %d for an order.", i),
				Schema:      json.RawMessage(schema),
			})
		}
		for _, deferred := range []bool{false, true} {
			for i := range defs {
				defs[i].DeferLoading = deferred
			}
			req, err := client.Prepare(t.Context(), llm.Input{
				Model:    model,
				Messages: []llm.Message{llm.UserMessage(llm.Text("Reply with the single word hello. Use no tool."))},
				Tools:    defs,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.Send(t.Context(), llm.Call{Request: req})
			if err != nil {
				t.Fatal(err)
			}
			u := result.Usage
			t.Logf("30 large tools deferred=%v: input %d (tool use %d) cache read %d",
				deferred, u.InputTokens, u.ToolUseInputTokens, u.CacheReadInputTokens)
		}
	})
}

// firstOmissions counts the provider tool activity the Turn's first model
// call dropped; every later call drops the same history again.
func firstOmissions(turn dashi.Turn) int {
	starts := modelStarts(turn)
	if len(starts) == 0 {
		return 0
	}
	n := 0
	for _, c := range starts[0].ContentChanges {
		if c.Action == llm.ContentChangeOmitProviderToolActivity {
			n++
		}
	}
	return n
}

// liveShopInstructions is long enough for implicit caching.
var liveShopInstructions = "You help with a small online shop. Use tools for facts; never guess. " +
	"Keep answers to one sentence.\n\n" + strings.Repeat(
	"Shop policy: orders ship within two days; refunds need an order ID; "+
		"weather questions use the weather tool; currency questions use the rates tool.\n", 120)

// liveShopTools offers one tool in full and six deferred ones.
func liveShopTools(t *testing.T) tool.Toolset {
	t.Helper()
	type args struct {
		Value string `json:"value" description:"The city, order ID, or currency pair."`
	}
	tools := []struct{ name, description, reply string }{
		{"get_weather", "Current weather for a city.", "Sunny, 21 C."},
		{"get_rate", "Currency exchange rate between two currencies.", "1 USD = 0.92 EUR."},
		{"refund_order", "Refund an order by its ID.", "Refund started."},
		{"track_order", "Shipping status of an order by its ID.", "In transit."},
		{"list_coupons", "Coupons that are valid today.", "SAVE10."},
		{"get_stock", "Units in stock for a product.", "12 left."},
	}
	var deferred tool.List
	for _, d := range tools {
		f, err := tool.Func(d.name, d.description, func(context.Context, tool.Call, args) (tool.Outcome, error) {
			return tool.Succeeded(d.reply), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		deferred = append(deferred, f)
	}
	shop, err := tool.Func("shop_hours", "Opening hours of the shop.", func(context.Context, tool.Call, struct{}) (tool.Outcome, error) {
		return tool.Succeeded("9 to 5."), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tool.Join(tool.List{shop}, tool.DeferLoading(deferred))
}

// liveSearchReport logs each model call and returns the started facts,
// each with its finished result, and the tools that ran.
func liveSearchReport(t *testing.T, out dashi.RunResult) ([]dashi.ModelFact, []string) {
	t.Helper()
	var models []dashi.ModelFact
	var ran []string
	for _, s := range out.Turn.Steps {
		switch {
		case s.Kind == dashi.StepModelCallStarted && s.Model != nil:
			models = append(models, *s.Model)
		case s.Kind == dashi.StepModelCallFinished && s.Model != nil && len(models) > 0:
			fact := &models[len(models)-1]
			fact.Result = s.Model.Result
			if fact.Result == nil || fact.Result.Usage == nil {
				continue
			}
			var kinds []string
			for _, c := range fact.Result.Message.Content {
				kind := string(c.Kind)
				if c.ProviderToolResult != nil {
					kind += fmt.Sprintf("(loaded %v)", c.ProviderToolResult.LoadedTools)
				}
				kinds = append(kinds, kind)
			}
			u := fact.Result.Usage
			t.Logf("call %s: mode=%q loaded=%v input=%d tool_use=%d cache_read=%d output=%d content=%v",
				fact.Result.Requested.Model, fact.ToolSearch, fact.LoadedTools, u.InputTokens, u.ToolUseInputTokens,
				u.CacheReadInputTokens, u.OutputTokens, kinds)
		case s.Kind == dashi.StepToolFinished && s.Tool != nil:
			ran = append(ran, s.Tool.Call.Name)
		}
	}
	return models, ran
}
