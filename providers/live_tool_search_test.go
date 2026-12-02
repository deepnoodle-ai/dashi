//go:build live

package providers_test

import (
	"bytes"
	"context"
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
	"github.com/deepnoodle-ai/dashi/tool"
)

// Anthropic tool search qualification (docs/design/tool-search.md). Run with:
// DASHI_LIVE_TEST=1 ANTHROPIC_API_KEY=... go test -tags live ./providers \
// -run TestLiveAnthropicToolSearch -v
// Haiku 5.5, a few small paid calls: a BM25 turn that searches, loads, and
// calls a deferred tool, with a later call reading the cache; a call whose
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
	// The system prompt is long enough for Haiku's cache minimum.
	system := "You help with a small online shop. Use tools for facts; never guess. " +
		"Keep answers to one sentence.\n\n" + strings.Repeat(
		"Shop policy: orders ship within two days; refunds need an order ID; "+
			"weather questions use the weather tool; currency questions use the rates tool.\n", 120)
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
	t.Run("regex", func(t *testing.T) {
		out := run(t, newClient(t, messages.ToolSearchVariantRegex), "Convert 20 USD to EUR, please.")
		_, results := liveToolSearchReport(t, out)
		if !slices.Contains(results, "get_rate") {
			t.Fatalf("get_rate was not called: %v", results)
		}
	})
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
