//go:build live

package providers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

// OpenAI namespace qualification (docs/design/tool-search.md, part 3b).
// Run with:
// DASHI_LIVE_TEST=1 OPENAI_API_KEY=... ANTHROPIC_API_KEY=... \
// go test -tags live ./providers -run TestLiveOpenAINamespaces -v
// gpt-6-luna and Haiku 5.5, about a dozen small paid calls: a namespaced
// search, load, and call; an any call after it; a handoff from Anthropic
// to OpenAI; and 30 short tools in full, flat deferred, and in three
// namespaces.
func TestLiveOpenAINamespaces(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	const model = "gpt-6-luna"
	bodies := &liveBodies{}
	gpt := liveClient(t, "OPENAI", func(key string) (llm.Client, error) {
		return responses.New(responses.Config{APIKey: key, Client: bodies.client()})
	})
	run := func(t *testing.T, client llm.Client, model string, history []llm.Message, ask string, settings llm.Settings, calls int) dashi.RunResult {
		t.Helper()
		out, err := (&dashi.Runner{Client: client, Tools: liveNamespaceTools(t)}).Run(t.Context(), dashi.Turn{}, dashi.Start{
			Agent:   dashi.Agent{Model: model, Instructions: liveShopSystem, Settings: settings, Limits: dashi.Limits{ModelCalls: calls}},
			History: history,
			Input:   []llm.Message{llm.UserMessage(llm.Text(ask))},
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	t.Run("turn", func(t *testing.T) {
		out := run(t, gpt, model, nil, "What is the weather in Paris right now?", llm.Settings{}, 0)
		if out.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("stop = %+v", out.Stop)
		}
		starts, ran := liveToolSearchReport(t, out)
		last := starts[len(starts)-1]
		if !slices.Contains(ran, "get_weather") || !slices.Contains(last.LoadedTools, "get_weather") {
			t.Fatalf("ran %v loaded %v", ran, last.LoadedTools)
		}
		t.Logf("model's call namespaces: %v", bodies.lastCalls(t))
		// Tool choice any after the namespaced load: no search, the loaded
		// tools in full, the search pair dropped.
		history, err := dashi.TurnMessages(out.Turn)
		if err != nil {
			t.Fatal(err)
		}
		next := run(t, gpt, model, history, "And in Rome?", llm.Settings{ToolChoice: &llm.ToolChoice{Mode: llm.ToolChoiceAny}}, 1)
		starts, _ = liveToolSearchReport(t, next)
		if len(starts) == 0 || starts[0].Result == nil {
			t.Fatalf("any call: stop %+v", next.Stop)
		}
	})
	t.Run("handoff", func(t *testing.T) {
		claude := liveClient(t, "ANTHROPIC", func(key string) (llm.Client, error) {
			return messages.New(messages.Config{APIKey: key})
		})
		out := run(t, claude, "claude-haiku-5-5", nil, "Please refund order A1.", llm.Settings{}, 0)
		_, ran := liveToolSearchReport(t, out)
		if out.Stop.Kind != dashi.StopCompleted || !slices.Contains(ran, "refund_order") {
			t.Fatalf("Anthropic: stop %+v ran %v", out.Stop, ran)
		}
		history, err := dashi.TurnMessages(out.Turn)
		if err != nil {
			t.Fatal(err)
		}
		before := bodies.count()
		next := run(t, gpt, model, history, "What is the weather in Paris?", llm.Settings{}, 0)
		if next.Stop.Kind != dashi.StopCompleted {
			t.Fatalf("OpenAI after handoff: stop %+v", next.Stop)
		}
		liveToolSearchReport(t, next)
		calls := bodies.callsAt(t, before)
		t.Logf("first OpenAI request's built call namespaces: %v", calls)
		if calls["refund_order"] != "orders" {
			t.Fatalf("built call for refund_order: namespace %q", calls["refund_order"])
		}
	})
	t.Run("tokens", func(t *testing.T) {
		// The discovery probe's 30 short tools: three groups of ten.
		groups := map[string][]string{
			"weather": {"get_weather", "get_forecast", "get_uv_index", "get_air_quality", "get_wind", "get_humidity", "get_sunrise", "get_sunset", "get_rain_chance", "get_alerts"},
			"orders":  {"get_order", "track_order", "refund_order", "cancel_order", "list_orders", "order_invoice", "order_items", "order_notes", "reorder", "order_status"},
			"money":   {"get_rate", "convert_amount", "list_currencies", "rate_history", "get_fee", "card_fee", "bank_fee", "fx_margin", "crypto_rate", "gold_price"},
		}
		describe := map[string]string{
			"weather": "Weather forecasts and conditions for cities.",
			"orders":  "Look up, track, and refund shop orders.",
			"money":   "Currency rates and conversions.",
		}
		schema := json.RawMessage(`{"type":"object","properties":{"value":{"type":"string","description":"The input."},` +
			`"limit":{"type":"integer"}},"required":["value"],"additionalProperties":false}`)
		var tools []tool.Definition
		for _, g := range []string{"weather", "orders", "money"} {
			for _, name := range groups[g] {
				tools = append(tools, tool.Definition{
					Name: name, Description: "Returns the " + strings.ReplaceAll(name, "_", " ") + " for the given value.",
					Schema: schema, Namespace: tool.Namespace{Name: g, Description: describe[g]},
				})
			}
		}
		flat := slices.Clone(tools)
		for i := range flat {
			flat[i].Namespace = tool.Namespace{}
		}
		full := liveInputTokens(t, gpt, model, flat, false)
		deferred := liveInputTokens(t, gpt, model, flat, true)
		grouped := liveInputTokens(t, gpt, model, tools, true)
		t.Logf("30 short tools: input tokens in full %d, flat deferred %d, three namespaces %d", full, deferred, grouped)
		if grouped >= deferred || grouped >= full {
			t.Errorf("namespaces saved nothing: full %d deferred %d grouped %d", full, deferred, grouped)
		}
	})
}

// liveNamespaceTools offers shop_hours in full and the live tools in two
// namespaces: weather (described) and orders (automatic description).
func liveNamespaceTools(t *testing.T) tool.Toolset {
	t.Helper()
	type args struct {
		Value string `json:"value" description:"The city or order ID."`
	}
	mk := func(specs ...[3]string) tool.List {
		var out tool.List
		for _, s := range specs {
			reply := s[2]
			f, err := tool.Func(s[0], s[1], func(context.Context, tool.Call, args) (tool.Outcome, error) {
				return tool.Succeeded(reply), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, f)
		}
		return out
	}
	shop, err := tool.Func("shop_hours", "Opening hours of the shop.", func(context.Context, tool.Call, struct{}) (tool.Outcome, error) {
		return tool.Succeeded("9 to 5."), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tool.Join(
		tool.List{shop},
		tool.DeferLoading(mk(
			[3]string{"get_weather", "Current weather for a city.", "Sunny, 21 C."},
			[3]string{"get_forecast", "Weather forecast for the next days in a city.", "Rain tomorrow."},
		), tool.WithNamespace("weather", "Weather now and forecasts for cities.")),
		tool.DeferLoading(mk(
			[3]string{"refund_order", "Refund an order by its ID.", "Refund started."},
			[3]string{"track_order", "Shipping status of an order by its ID.", "In transit."},
		), tool.WithNamespace("orders", "")),
	)
}

// liveBodies keeps the request bodies a client sends.
type liveBodies struct {
	mu   sync.Mutex
	sent []string
}

func (b *liveBodies) client() *http.Client {
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		b.mu.Lock()
		b.sent = append(b.sent, string(body))
		b.mu.Unlock()
		return http.DefaultTransport.RoundTrip(r)
	})}
}

// lastCalls returns the function_call namespaces of the last request.
func (b *liveBodies) lastCalls(t *testing.T) map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return functionCalls(t, b.sent[len(b.sent)-1])
}

// count returns how many requests were sent.
func (b *liveBodies) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sent)
}

// callsAt returns the function_call namespaces of request i.
func (b *liveBodies) callsAt(t *testing.T, i int) map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return functionCalls(t, b.sent[i])
}
