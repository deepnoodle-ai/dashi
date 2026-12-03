package providers_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/tool"
)

// A search on Anthropic loads refund_order, which the model never calls,
// beside a deferred MCP connector. The next Turn no longer offers
// refund_order, through a hook or Agent.Tools. The connector could hold
// any unlisted name, so only the history's loaded-tools message shows that
// refund_order is a function tool: the search pair drops instead of
// sending a tool_reference to a tool the request lacks, which Anthropic
// rejects (PRD R-4).
func TestAnthropicSearchForToolNotOfferedNextTurnBesideConnector(t *testing.T) {
	fixture, err := os.ReadFile("anthropic/messages/testdata/tool-search-bm25.json")
	if err != nil {
		t.Fatal(err)
	}
	connector, err := messages.NewMCPTool(messages.MCPToolOptions{Name: "crm", URL: "https://crm.test/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	hide := dashi.Hooks{BeforeModel: []dashi.ModelHook{{
		Name: "hide",
		Func: func(context.Context, dashi.ModelPlan) (dashi.ModelDecision, error) {
			return dashi.ModelDecision{Hide: []string{"refund_order"}}, nil
		},
	}}}
	// Every tool but refund_order.
	selected := []string{"shop_hours", "get_weather", "get_rate", "track_order", "list_coupons", "get_stock", "mcp:crm"}
	for _, tt := range []struct {
		name  string
		hooks dashi.Hooks
		tools []string
	}{
		{"hidden", hide, nil},
		{"unselected", dashi.Hooks{}, selected},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var sent []string
			server := serve(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				sent = append(sent, string(body))
				if len(sent) == 1 {
					w.Write(fixture)
					return
				}
				io.WriteString(w, messagesOK)
			})
			endpoint := server.URL + "/v1/messages"
			claude := newMessages(t, messages.Config{
				Provider: "anthropic", APIKey: "test", Endpoint: endpoint,
				Models: map[string]llm.ModelInfo{"fixture": {
					Capabilities: llm.Capabilities{Features: map[llm.Feature]llm.Support{
						llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
						llm.FeatureMaxTokens: llm.SupportSupported, llm.FeatureToolSearch: llm.SupportSupported,
					}},
					Evidence: llm.ModelEvidence{
						Model: "fixture", API: messages.API, Endpoint: endpoint, Owner: "test",
						Source: "tool search fixture", Method: llm.EvidenceFixture,
						QualifiedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
					},
				}},
			})
			var ran []string
			tools := tool.Join(fixtureSearchTools(t, &ran), tool.DeferLoading(tool.List{connector}))
			// BeforeTool and AfterTool run for a tool the provider's
			// search loaded, as for any tool (PRD UC-1).
			var hooked []string
			toolHooks := dashi.Hooks{
				BeforeTool: []dashi.ToolHook{{Name: "before", Func: func(_ context.Context, p dashi.ToolPlan) (dashi.ToolDecision, error) {
					hooked = append(hooked, "before:"+p.Call.Name)
					return dashi.Allow(""), nil
				}}},
				AfterTool: []dashi.ResultHook{{Name: "after", Func: func(_ context.Context, p dashi.ResultPlan) (dashi.ResultDecision, error) {
					hooked = append(hooked, "after:"+p.Call.Name)
					return dashi.ResultDecision{}, nil
				}}},
			}
			first, err := (&dashi.Runner{Client: claude, Tools: tools, Hooks: toolHooks}).Run(t.Context(), dashi.Turn{}, dashi.Start{
				Agent: dashi.Agent{Model: "fixture"},
				Input: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
			})
			if err != nil || first.Stop.Kind != dashi.StopCompleted {
				t.Fatalf("first turn stop=%+v err=%v", first.Stop, err)
			}
			if !slices.Equal(hooked, []string{"before:get_weather", "after:get_weather"}) {
				t.Fatalf("hooks saw %q", hooked)
			}
			if !strings.Contains(sent[0], `"mcp_toolset"`) || !strings.Contains(sent[1], `"srvtoolu_`) {
				t.Fatalf("first turn requests: %s\n%s", sent[0], sent[1])
			}
			history, warnings := dashi.BuildHistory([]dashi.Turn{first.Turn})
			if len(warnings) != 0 {
				t.Fatal(warnings)
			}
			second, err := (&dashi.Runner{Client: claude, Tools: tools, Hooks: tt.hooks}).Run(t.Context(), dashi.Turn{}, dashi.Start{
				Agent:   dashi.Agent{Model: "fixture", Tools: tt.tools},
				History: history,
				Input:   []llm.Message{llm.UserMessage(llm.Text("and in Rome?"))},
			})
			if err != nil || second.Stop.Kind != dashi.StopCompleted {
				t.Fatalf("second turn stop=%+v err=%v", second.Stop, err)
			}
			body := sent[len(sent)-1]
			if strings.Contains(body, "srvtoolu_") || strings.Contains(body, `"refund_order"`) ||
				strings.Contains(body, "loaded_tools") {
				t.Fatalf("second turn body %s", body)
			}
			if n := omissions(second.Turn); n != 2 {
				t.Fatalf("second turn recorded %d omissions, want the search pair", n)
			}
		})
	}
}

// A search on Anthropic loads refund_order, which the model never calls,
// beside a deferred MCP connector, and a hook hides refund_order from the
// next model call of the same Turn (#434). No loaded-tools message is in
// the history yet, so the runner's own loaded set must show that
// refund_order is a function tool: the search pair drops instead of
// sending a tool_reference Anthropic rejects with a 400. Without the hide,
// the pair is kept.
func TestAnthropicSearchForToolHiddenSameTurnBesideConnector(t *testing.T) {
	fixture, err := os.ReadFile("anthropic/messages/testdata/tool-search-bm25.json")
	if err != nil {
		t.Fatal(err)
	}
	connector, err := messages.NewMCPTool(messages.MCPToolOptions{Name: "crm", URL: "https://crm.test/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	for _, hidden := range []bool{true, false} {
		t.Run(map[bool]string{true: "hidden", false: "offered"}[hidden], func(t *testing.T) {
			var sent []string
			server := serve(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				sent = append(sent, string(body))
				if len(sent) == 1 {
					w.Write(fixture)
					return
				}
				io.WriteString(w, messagesOK)
			})
			endpoint := server.URL + "/v1/messages"
			claude := newMessages(t, messages.Config{
				Provider: "anthropic", APIKey: "test", Endpoint: endpoint,
				Models: map[string]llm.ModelInfo{"fixture": {
					Capabilities: llm.Capabilities{Features: map[llm.Feature]llm.Support{
						llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
						llm.FeatureMaxTokens: llm.SupportSupported, llm.FeatureToolSearch: llm.SupportSupported,
					}},
					Evidence: llm.ModelEvidence{
						Model: "fixture", API: messages.API, Endpoint: endpoint, Owner: "test",
						Source: "tool search fixture", Method: llm.EvidenceFixture,
						QualifiedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
					},
				}},
			})
			// The hook hides refund_order from the second model call on.
			calls := 0
			hooks := dashi.Hooks{BeforeModel: []dashi.ModelHook{{
				Name: "hide",
				Func: func(context.Context, dashi.ModelPlan) (dashi.ModelDecision, error) {
					calls++
					if hidden && calls > 1 {
						return dashi.ModelDecision{Hide: []string{"refund_order"}}, nil
					}
					return dashi.ModelDecision{}, nil
				},
			}}}
			var ran []string
			tools := tool.Join(fixtureSearchTools(t, &ran), tool.DeferLoading(tool.List{connector}))
			result, err := (&dashi.Runner{Client: claude, Tools: tools, Hooks: hooks}).Run(t.Context(), dashi.Turn{}, dashi.Start{
				Agent: dashi.Agent{Model: "fixture"},
				Input: []llm.Message{llm.UserMessage(llm.Text("weather in Paris?"))},
			})
			if err != nil || result.Stop.Kind != dashi.StopCompleted {
				t.Fatalf("stop=%+v err=%v", result.Stop, err)
			}
			if len(sent) != 2 || !strings.Contains(sent[0], `"mcp_toolset"`) {
				t.Fatalf("requests: %q", sent)
			}
			body := sent[1]
			if !hidden {
				if !strings.Contains(body, "srvtoolu_") || strings.Contains(body, "loaded_tools") ||
					omissions(result.Turn) != 0 {
					t.Fatalf("offered: pair dropped: %s", body)
				}
				return
			}
			if strings.Contains(body, "srvtoolu_") || strings.Contains(body, `"refund_order"`) ||
				strings.Contains(body, "loaded_tools") {
				t.Fatalf("hidden: body %s", body)
			}
			if n := omissions(result.Turn); n != 2 {
				t.Fatalf("hidden: recorded %d omissions, want the search pair", n)
			}
		})
	}
}
