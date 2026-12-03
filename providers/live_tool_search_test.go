//go:build live

package providers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/meta"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

// Anthropic tool search qualification (docs/design/tool-search.md). Run with:
// DASHI_LIVE_TEST=1 ANTHROPIC_API_KEY=... go test -tags live ./providers \
// -run TestLiveAnthropicToolSearch -v
// Haiku 5.5, a few small paid calls: a BM25 turn that searches, loads, and
// calls a deferred tool, with a later call reading the cache; a direct call
// to a deferred tool that keeps the cache; a call whose
// tool choice is any with the search blocks in history; and a regex turn.
// DASHI_LIVE_RECORD names a directory that receives each request and
// response body, for fixtures.
func TestLiveAnthropicToolSearch(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	const model = "claude-haiku-5-5"
	newClient := func(t *testing.T, variant messages.ToolSearchVariant) llm.Client {
		return liveClient(t, "ANTHROPIC", func(key string) (llm.Client, error) {
			return messages.New(messages.Config{
				APIKey:            key,
				Client:            recordingClient(t),
				ToolSearchVariant: variant,
			})
		})
	}
	tools := liveSearchTools(t)
	system := liveShopSystem
	run := func(t *testing.T, client llm.Client, ask string) dashi.RunResult {
		runner := dashi.Runner{Client: client, Tools: tools}
		out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent: dashi.Agent{Model: model, Instructions: system},
			Input: []llm.Message{llm.UserMessage(llm.Text(ask))},
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("stop = %+v", out.Stop)
		}
		return out
	}
	t.Run("bm25", func(t *testing.T) {
		client := newClient(t, "")
		out := run(t, client, "What is the weather in Paris right now?")
		starts, results := liveToolSearchReport(t, out)
		if !slices.Contains(results, "get_weather") {
			t.Fatalf("get_weather was not called: %v", results)
		}
		last := starts[len(starts)-1]
		if last.ToolSearch != dashi.ToolSearchModeProvider || !slices.Contains(last.LoadedTools, "get_weather") {
			t.Fatalf("last call: mode %q loaded %q", last.ToolSearch, last.LoadedTools)
		}
		if read := last.Result.Usage.CacheReadInputTokens; read <= 0 {
			t.Errorf("last call read no cache: %+v", last.Result.Usage)
		}
		// Tool choice any, with the search blocks in history: Dashi offers
		// no search, sends the loaded tool in full, and drops the blocks.
		history, err := dashi.TurnMessages(out.Turn)
		if err != nil {
			t.Fatal(err)
		}
		next, err := (&dashi.Runner{Client: client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent: dashi.Agent{Model: model, Instructions: system, Settings: llm.Settings{
				ToolChoice: &llm.ToolChoice{Mode: llm.ToolChoiceAny},
			}, Limits: dashi.Limits{ModelCalls: 1}},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text("And in Rome?"))},
		})
		if err != nil {
			t.Fatal(err)
		}
		starts, _ = liveToolSearchReport(t, next)
		if len(starts) == 0 || starts[0].Result == nil || starts[0].Result.Stop.Kind == "" {
			t.Fatalf("any call: stop %+v", next.Stop)
		}
	})
	t.Run("direct", func(t *testing.T) {
		// The model calls a deferred tool directly, with no search, when the
		// history shows an earlier call to it (and no loaded-tools message,
		// so it is not yet loaded). The call loads it; the next call keeps
		// it deferred, so the tools and the cache hold.
		client := newClient(t, "")
		history := []llm.Message{
			llm.UserMessage(llm.Text("What is the weather in Paris right now?")),
			llm.AssistantMessage(llm.Content{Kind: llm.ContentToolCall, ToolCall: &tool.Call{
				ID: "toolu_01", Name: "get_weather", Args: json.RawMessage(`{"value":"Paris"}`),
			}}),
			llm.UserMessage(llm.Content{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResult{
				CallID: "toolu_01", Output: tool.TextOutput("Sunny, 21 C."),
			}}),
			llm.AssistantMessage(llm.Text("It is sunny and 21 C in Paris.")),
		}
		out, err := (&dashi.Runner{Client: client, Tools: tools}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent:   dashi.Agent{Model: model, Instructions: system},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text("Call get_weather again directly for Rome, without searching."))},
		})
		if err != nil {
			t.Fatal(err)
		}
		starts, results := liveToolSearchReport(t, out)
		if !slices.Contains(results, "get_weather") || len(starts) < 2 {
			t.Fatalf("get_weather was not called: %v; stop %+v", results, out.Stop)
		}
		for _, c := range starts[0].Result.Message.Content {
			if c.ProviderToolUse != nil {
				t.Fatal("the model searched first; the direct-call path was not exercised")
			}
		}
		if !slices.Contains(starts[1].LoadedTools, "get_weather") {
			t.Fatalf("second call loaded %v", starts[1].LoadedTools)
		}
		if read := starts[1].Result.Usage.CacheReadInputTokens; read <= 0 {
			t.Errorf("call after the direct call read no cache: %+v", starts[1].Result.Usage)
		}
	})
	t.Run("regex", func(t *testing.T) {
		out := run(t, newClient(t, messages.ToolSearchVariantRegex), "Convert 20 USD to EUR, please.")
		_, results := liveToolSearchReport(t, out)
		if !slices.Contains(results, "get_rate") {
			t.Fatalf("get_rate was not called: %v", results)
		}
	})
}

// liveShopSystem is long enough for each provider's cache minimum.
var liveShopSystem = "You help with a small online shop. Use tools for facts; never guess. " +
	"Keep answers to one sentence.\n\n" + strings.Repeat(
	"Shop policy: orders ship within two days; refunds need an order ID; "+
		"weather questions use the weather tool; currency questions use the rates tool.\n", 120)

// OpenAI tool search qualification (docs/design/tool-search.md). Run with:
// DASHI_LIVE_TEST=1 OPENAI_API_KEY=... go test -tags live ./providers \
// -run TestLiveOpenAIToolSearch -v
// gpt-6-luna, a few small paid calls: a turn that searches, loads, and
// calls a deferred tool, with a later call reading the cache; a direct call
// to a deferred tool that keeps the cache; a call whose
// tool choice is any with the search items in history; and the
// token saving of deferral: one call with 30 short tools deferred and one
// with the same tools in full.
func TestLiveOpenAIToolSearch(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	const model = "gpt-6-luna"
	client := liveClient(t, "OPENAI", func(key string) (llm.Client, error) {
		return responses.New(responses.Config{APIKey: key, Client: recordingClient(t)})
	})
	t.Run("turn", func(t *testing.T) {
		runner := dashi.Runner{Client: client, Tools: liveSearchTools(t)}
		out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent: dashi.Agent{Model: model, Instructions: liveShopSystem},
			Input: []llm.Message{llm.UserMessage(llm.Text("What is the weather in Paris right now?"))},
		})
		if err != nil {
			t.Fatal(err)
		}
		if out.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("stop = %+v", out.Stop)
		}
		starts, ran := liveToolSearchReport(t, out)
		if !slices.Contains(ran, "get_weather") {
			t.Fatalf("get_weather was not called: %v", ran)
		}
		last := starts[len(starts)-1]
		if last.ToolSearch != dashi.ToolSearchModeProvider || !slices.Contains(last.LoadedTools, "get_weather") {
			t.Fatalf("last call: mode %q loaded %q", last.ToolSearch, last.LoadedTools)
		}
		if read := last.Result.Usage.CacheReadInputTokens; read <= 0 {
			t.Errorf("last call read no cache: %+v", last.Result.Usage)
		}
		// Tool choice any, with the search items in history: Dashi offers
		// no search, sends the loaded tool in full, and drops the search
		// pair. The kept function_call still names the namespace only the
		// dropped output defined; OpenAI must accept it.
		history, err := dashi.TurnMessages(out.Turn)
		if err != nil {
			t.Fatal(err)
		}
		next, err := (&dashi.Runner{Client: client, Tools: liveSearchTools(t)}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent: dashi.Agent{Model: model, Instructions: liveShopSystem, Settings: llm.Settings{
				ToolChoice: &llm.ToolChoice{Mode: llm.ToolChoiceAny},
			}, Limits: dashi.Limits{ModelCalls: 1}},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text("And in Rome?"))},
		})
		if err != nil {
			t.Fatal(err)
		}
		starts, _ = liveToolSearchReport(t, next)
		if len(starts) == 0 || starts[0].Result == nil || starts[0].Result.Stop.Kind == "" {
			t.Fatalf("any call: stop %+v", next.Stop)
		}
	})
	t.Run("saving", func(t *testing.T) {
		// 30 tools, the same in both calls; only defer_loading differs.
		// The reply needs no tool. Short tools have two parameters; large
		// ones twelve with long descriptions, since OpenAI defers only a
		// function's parameters.
		short := `{"type":"object","properties":{` +
			`"order_id":{"type":"string","description":"The order ID."},` +
			`"note":{"type":"string","description":"A short note for the log."}},` +
			`"required":["order_id"]}`
		var fields []string
		for j := range 12 {
			fields = append(fields, fmt.Sprintf(`"field_%d":{"type":"string","description":`+
				`"Detailed description of field number %d, used to record extra order information for the shop log."}`, j, j))
		}
		large := `{"type":"object","properties":{` + strings.Join(fields, ",") + `}}`
		for _, schema := range []struct{ name, json string }{{"short", short}, {"large", large}} {
			var tools []tool.Definition
			for i := range 30 {
				tools = append(tools, tool.Definition{
					Name:        fmt.Sprintf("shop_action_%02d", i),
					Description: fmt.Sprintf("Run shop action number %d for an order.", i),
					Schema:      json.RawMessage(schema.json),
				})
			}
			full, deferred := liveInputTokens(t, client, model, tools, false), liveInputTokens(t, client, model, tools, true)
			t.Logf("30 %s tools: input tokens in full %d, deferred %d (saved %d)",
				schema.name, full, deferred, full-deferred)
		}
	})
}

// liveInputTokens sends one call offering tools, deferred or in full, and
// returns its input tokens, cached or not.
func liveInputTokens(t *testing.T, client llm.Client, model string, tools []tool.Definition, deferred bool) int {
	t.Helper()
	defs := slices.Clone(tools)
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
	return u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
}

// Meta tool search qualification (docs/design/tool-search.md). Run with:
// DASHI_LIVE_TEST=1 META_API_KEY=... go test -tags live ./providers \
// -run TestLiveMetaToolSearch -v
// muse-ember-1.0, a few small paid calls: a turn that searches, loads, and
// calls a deferred tool, then a second Turn on the same history, which
// replays the search items. Meta accepts only tool choice auto, so there
// is no any call.
func TestLiveMetaToolSearch(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	const model = "muse-ember-1.0"
	client := liveClient(t, "META", func(key string) (llm.Client, error) {
		return meta.New(meta.Config{APIKey: key, Client: recordingClient(t)})
	})
	runner := dashi.Runner{Client: client, Tools: liveSearchTools(t)}
	out, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: model, Instructions: liveShopSystem},
		Input: []llm.Message{llm.UserMessage(llm.Text("What is the weather in Paris right now?"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop = %+v", out.Stop)
	}
	starts, ran := liveToolSearchReport(t, out)
	if !slices.Contains(ran, "get_weather") {
		t.Fatalf("get_weather was not called: %v", ran)
	}
	last := starts[len(starts)-1]
	if last.ToolSearch != dashi.ToolSearchModeProvider || !slices.Contains(last.LoadedTools, "get_weather") {
		t.Fatalf("last call: mode %q loaded %q", last.ToolSearch, last.LoadedTools)
	}
	history, err := dashi.TurnMessages(out.Turn)
	if err != nil {
		t.Fatal(err)
	}
	next, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent:   dashi.Agent{Model: model, Instructions: liveShopSystem},
		History: history,
		Input:   []llm.Message{llm.UserMessage(llm.Text("And in Rome?"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if next.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("second turn stop = %+v", next.Stop)
	}
	starts, _ = liveToolSearchReport(t, next)
	if omitted := omissions(next.Turn); omitted != 0 || !slices.Contains(starts[0].LoadedTools, "get_weather") {
		t.Fatalf("second turn: omissions %d loaded %v", omitted, starts[0].LoadedTools)
	}
}

// liveToolSearchReport logs each model call and returns, per call, the
// started fact (mode and loaded tools) with the finished result, and the
// names of the tools that ran.
func liveToolSearchReport(t *testing.T, out dashi.RunResult) ([]dashi.ModelFact, []string) {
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
			var kinds []string
			if fact.Result != nil {
				for _, c := range fact.Result.Message.Content {
					kind := string(c.Kind)
					if c.ProviderToolResult != nil {
						kind += fmt.Sprintf("(loaded %v)", c.ProviderToolResult.LoadedTools)
					}
					kinds = append(kinds, kind)
				}
				t.Logf("call: mode=%q loaded=%v input=%d cache_read=%d cache_write=%d output=%d content=%v",
					fact.ToolSearch, fact.LoadedTools, fact.Result.Usage.InputTokens,
					fact.Result.Usage.CacheReadInputTokens, fact.Result.Usage.CacheCreationInputTokens,
					fact.Result.Usage.OutputTokens, kinds)
			}
		case s.Kind == dashi.StepToolFinished && s.Tool != nil:
			ran = append(ran, s.Tool.Call.Name)
		}
	}
	return models, ran
}

// liveSearchTools offers one tool in full and six deferred ones.
func liveSearchTools(t *testing.T) tool.Toolset {
	t.Helper()
	type args struct {
		Value string `json:"value" description:"The city, order ID, or currency pair."`
	}
	fixed := map[string]string{
		"get_weather":  "Sunny, 21 C.",
		"get_rate":     "1 USD = 0.92 EUR.",
		"refund_order": "Refund started.",
		"track_order":  "In transit.",
		"list_coupons": "SAVE10.",
		"get_stock":    "12 left.",
	}
	describe := map[string]string{
		"get_weather":  "Current weather for a city.",
		"get_rate":     "Currency exchange rate between two currencies.",
		"refund_order": "Refund an order by its ID.",
		"track_order":  "Shipping status of an order by its ID.",
		"list_coupons": "Coupons that are valid today.",
		"get_stock":    "Units in stock for a product.",
	}
	var deferred tool.List
	for _, name := range []string{"get_weather", "get_rate", "refund_order", "track_order", "list_coupons", "get_stock"} {
		reply := fixed[name]
		f, err := tool.Func(name, describe[name], func(context.Context, tool.Call, args) (tool.Outcome, error) {
			return tool.Succeeded(reply), nil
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

// recordingClient saves each request and response body under
// DASHI_LIVE_RECORD, or returns nil to use the default client.
func recordingClient(t *testing.T) *http.Client {
	dir := os.Getenv("DASHI_LIVE_RECORD")
	if dir == "" {
		return nil
	}
	var mu sync.Mutex
	n := 0
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		out, _ := io.ReadAll(resp.Body)
		resp.Body = io.NopCloser(bytes.NewReader(out))
		mu.Lock()
		n++
		name := strings.ReplaceAll(t.Name(), "/", "-")
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d-request.json", name, n)), body, 0o600)
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%s-%d-response.txt", name, n)), out, 0o600)
		mu.Unlock()
		return resp, nil
	})}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
