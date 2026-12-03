package messages

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

func TestPrepareReasoningEffort(t *testing.T) {
	const endpoint = "https://fixture.test/v1/messages"
	for _, tc := range []struct {
		name    string
		listed  []string // the model's catalog reasoning_efforts
		policy  llm.CapabilityPolicy
		effort  string
		want    string
		wantErr string
	}{
		{name: "xhigh listed", listed: []string{"low", "medium", "high", "xhigh", "max"}, policy: llm.CapabilityStrict, effort: "xhigh", want: "xhigh"},
		{name: "xhigh unlisted model levels", policy: llm.CapabilityStrict, effort: "xhigh", want: "xhigh"},
		{name: "xhigh alias", listed: []string{"low", "medium", "high", "xhigh", "max"}, policy: llm.CapabilityAdjust, effort: "extra-high", want: "xhigh"},
		{name: "xhigh not listed adjusts", listed: []string{"low", "medium", "high", "max"}, policy: llm.CapabilityAdjust, effort: "xhigh", want: "high"},
		{name: "xhigh not listed strict", listed: []string{"low", "medium", "high", "max"}, policy: llm.CapabilityStrict, effort: "xhigh", wantErr: `"xhigh" is unsupported`},
		{name: "unknown level", policy: llm.CapabilityStrict, effort: "turbo", wantErr: `"turbo" is unsupported`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := llm.ModelInfo{
				Evidence: llm.ModelEvidence{
					Model:       "fixture",
					API:         API,
					Endpoint:    endpoint,
					Owner:       "test",
					Source:      "keyless effort fixture",
					Method:      llm.EvidenceFixture,
					QualifiedAt: time.Date(2026, 10, 7, 0, 0, 0, 0, time.UTC),
				},
				Capabilities: llm.Capabilities{
					Features: map[llm.Feature]llm.Support{
						llm.FeatureText:            llm.SupportSupported,
						llm.FeatureMaxTokens:       llm.SupportSupported,
						llm.FeatureReasoningEffort: llm.SupportSupported,
					},
					ReasoningEfforts: tc.listed,
				},
			}
			client, err := New(Config{
				Provider:         "fixture",
				Endpoint:         endpoint,
				Models:           map[string]llm.ModelInfo{"fixture": info},
				CapabilityPolicy: tc.policy,
			})
			if err != nil {
				t.Fatal(err)
			}
			request, err := client.Prepare(t.Context(), llm.Input{
				Model:    "fixture",
				Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
				Settings: llm.Settings{
					Reasoning: &llm.ReasoningSettings{Effort: tc.effort},
				},
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				OutputConfig struct {
					Effort string `json:"effort"`
				} `json:"output_config"`
			}
			if err := json.Unmarshal(request.Body(), &body); err != nil {
				t.Fatal(err)
			}
			if body.OutputConfig.Effort != tc.want {
				t.Fatalf("effort = %q, want %q; body %s", body.OutputConfig.Effort, tc.want, request.Body())
			}
		})
	}
}

func TestPrepareRejectsPrefillOnModelsThatRejectIt(t *testing.T) {
	prefill := []llm.Message{
		llm.UserMessage(llm.Text("Name a color.")),
		llm.AssistantMessage(llm.Text("The color is")),
	}
	for _, policy := range []llm.CapabilityPolicy{
		llm.CapabilityAdjust,
		llm.CapabilityStrict,
	} {
		client, err := New(Config{APIKey: "test", CapabilityPolicy: policy})
		if err != nil {
			t.Fatal(err)
		}
		// Haiku 5.5 rejects a prefill even without reasoning.
		_, err = client.Prepare(t.Context(), llm.Input{
			Model:    "claude-haiku-5-5",
			Messages: prefill,
		})
		failure, ok := errors.AsType[*llm.Error](err)
		if !ok || failure.Category != llm.ErrorUnsupported ||
			!strings.Contains(err.Error(), "end the history with a user message") {
			t.Fatalf("policy %q: Haiku 5.5 prefill error = %v", policy, err)
		}
		// Haiku 4.5 accepts one when thinking is off.
		request, err := client.Prepare(t.Context(), llm.Input{
			Model:    "claude-haiku-4-5",
			Messages: prefill,
		})
		if err != nil {
			t.Fatalf("policy %q: Haiku 4.5 prefill was rejected: %v", policy, err)
		}
		var body struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(request.Body(), &body); err != nil {
			t.Fatal(err)
		}
		if n := len(body.Messages); n == 0 || body.Messages[n-1].Role != "assistant" {
			t.Fatalf("policy %q: prefill was not sent last: %s", policy, request.Body())
		}
	}
}

// taskBudgetClient is a Messages client for the catalog endpoint, so the
// bundled catalog applies, whose transport records the Anthropic-Beta header
// and body of each request instead of sending it.
func taskBudgetClient(t *testing.T, policy llm.CapabilityPolicy) (*Client, *string, *string) {
	t.Helper()
	var beta, body string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		beta = r.Header.Get("Anthropic-Beta")
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","model":"m",` +
				`"stop_reason":"end_turn","content":[{"type":"text","text":"ok"}]}`)),
			Request: r,
		}, nil
	})
	client, err := New(Config{
		Provider:         "anthropic",
		APIKey:           "test",
		Client:           &http.Client{Transport: transport},
		CapabilityPolicy: policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client, &beta, &body
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func taskBudgetInput(model string, budget llm.TaskBudget) llm.Input {
	return llm.Input{
		Model:    model,
		Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
		Settings: llm.Settings{
			Reasoning:  &llm.ReasoningSettings{Effort: "medium"},
			TaskBudget: &budget,
		},
	}
}

func TestTaskBudgetSentBesideEffortWithBetaHeader(t *testing.T) {
	client, beta, sent := taskBudgetClient(t, llm.CapabilityStrict)
	remaining := 12_345
	request, err := client.Prepare(t.Context(), taskBudgetInput(
		"claude-haiku-5-5",
		llm.TaskBudget{Total: 40_000, Remaining: &remaining},
	))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Send(t.Context(), llm.Call{Request: request}); err != nil {
		t.Fatal(err)
	}
	var body struct {
		OutputConfig json.RawMessage `json:"output_config"`
	}
	if err := json.Unmarshal([]byte(*sent), &body); err != nil {
		t.Fatal(err)
	}
	want := `{"effort":"medium","task_budget":{"remaining":12345,"total":40000,"type":"tokens"}}`
	if string(body.OutputConfig) != want {
		t.Fatalf("output_config = %s, want %s", body.OutputConfig, want)
	}
	if *beta != betaTaskBudgets+","+betaThinkingBindingControls || len(request.Warnings()) != 0 {
		t.Fatalf("beta = %q, warnings = %v", *beta, request.Warnings())
	}
}

// The task budget beta joins the MCP and thinking binding betas in one header.
func TestTaskBudgetBetaMergesWithMCPBeta(t *testing.T) {
	client, beta, _ := taskBudgetClient(t, llm.CapabilityAdjust)
	definition, err := NewMCPTool(MCPToolOptions{Name: "docs", URL: "https://example.com/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	input := taskBudgetInput("claude-opus-5-5", llm.TaskBudget{Total: 40_000})
	input.Tools = []tool.Definition{definition.Definition}
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Send(t.Context(), llm.Call{Request: request}); err != nil {
		t.Fatal(err)
	}
	if *beta != betaMCPClient+","+betaTaskBudgets+","+betaThinkingBindingControls {
		t.Fatalf("beta = %q", *beta)
	}
}

// A model documented without task budgets gets none and no beta header,
// with a warning; strict refuses the request.
func TestTaskBudgetOmittedOnUnsupportedModel(t *testing.T) {
	for _, model := range []string{"claude-sonnet-5", "claude-opus-4-6", "claude-haiku-4-5"} {
		t.Run(model, func(t *testing.T) {
			client, beta, sent := taskBudgetClient(t, llm.CapabilityAdjust)
			input := taskBudgetInput(model, llm.TaskBudget{Total: 40_000})
			input.Settings.Reasoning = nil
			request, err := client.Prepare(t.Context(), input)
			if err != nil {
				t.Fatal(err)
			}
			warnings := request.Warnings()
			if len(warnings) != 1 || warnings[0].Code != llm.WarningSettingOmitted ||
				warnings[0].Field != llm.SettingTaskBudget {
				t.Fatalf("warnings = %+v", warnings)
			}
			if _, err := client.Send(t.Context(), llm.Call{Request: request}); err != nil {
				t.Fatal(err)
			}
			// Sonnet 5 thinks by default, so it gets only the binding beta.
			if strings.Contains(*beta, betaTaskBudgets) || strings.Contains(*sent, "task_budget") {
				t.Fatalf("beta = %q, body = %s", *beta, *sent)
			}
			strict, _, _ := taskBudgetClient(t, llm.CapabilityStrict)
			_, err = strict.Prepare(t.Context(), input)
			if e, ok := errors.AsType[*llm.Error](err); !ok || e.Category != llm.ErrorUnsupported {
				t.Fatalf("strict err = %v, want unsupported", err)
			}
		})
	}
}

// A Total below the API minimum is raised to it with a warning under the
// adjust policy, raising Remaining by the same amount; strict refuses it.
func TestTaskBudgetBelowMinimum(t *testing.T) {
	remaining := 5_000
	input := taskBudgetInput("claude-haiku-5-5", llm.TaskBudget{Total: 10_000, Remaining: &remaining})
	client, _, _ := taskBudgetClient(t, llm.CapabilityAdjust)
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	warnings := request.Warnings()
	if len(warnings) != 1 || warnings[0].Code != llm.WarningSettingClamped ||
		warnings[0].Field != llm.SettingTaskBudget {
		t.Fatalf("warnings = %+v", warnings)
	}
	if !strings.Contains(string(request.Body()), `"task_budget":{"remaining":15000,"total":20000,"type":"tokens"}`) {
		t.Fatalf("body = %s", request.Body())
	}
	if input.Settings.TaskBudget.Total != 10_000 {
		t.Fatal("preparation changed the caller's budget")
	}
	strict, _, _ := taskBudgetClient(t, llm.CapabilityStrict)
	if _, err := strict.Prepare(t.Context(), input); err == nil ||
		!strings.Contains(err.Error(), "below the minimum 20000") {
		t.Fatalf("strict err = %v", err)
	}
}

// Support for a model outside the catalog is unknown: the adjust policy sends
// the budget and records it as unverified, and strict refuses it.
func TestTaskBudgetUnknownModel(t *testing.T) {
	input := taskBudgetInput("claude-custom", llm.TaskBudget{Total: 30_000})
	input.Settings.Reasoning = nil
	client, _, _ := taskBudgetClient(t, llm.CapabilityAdjust)
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(request.Body()), `"task_budget":{"total":30000,"type":"tokens"}`) ||
		!slices.Contains(request.Snapshot().Unverified, llm.FeatureTaskBudget) {
		t.Fatalf("body = %s, unverified = %v", request.Body(), request.Snapshot().Unverified)
	}
	strict, _, _ := taskBudgetClient(t, llm.CapabilityStrict)
	if _, err := strict.Prepare(t.Context(), input); err == nil {
		t.Fatal("strict accepted a task budget of unknown support")
	}
}

// bindingClient is a recording Messages client like taskBudgetClient, built
// from config, that answers every request with the fixture
// testdata/thinking-signed.json: a Haiku 5.5 reply holding a signed
// thinking block, captured 2026-12-03.
func bindingClient(t *testing.T, config Config) (*Client, *string, *string) {
	t.Helper()
	fixture, err := os.ReadFile("testdata/thinking-signed.json")
	if err != nil {
		t.Fatal(err)
	}
	var beta, body string
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		beta = r.Header.Get("Anthropic-Beta")
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(fixture))),
			Request:    r,
		}, nil
	})
	config.APIKey = "test"
	config.Client = &http.Client{Transport: transport}
	if config.Provider == "" {
		config.Provider = "anthropic"
	}
	client, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	return client, &beta, &body
}

// sentThinking returns the thinking object of a recorded request body, or
// nil when the request sent none.
func sentThinking(t *testing.T, body string) map[string]any {
	t.Helper()
	var decoded struct {
		Thinking map[string]any `json:"thinking"`
	}
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded.Thinking
}

// changedHistory sends the fixture's question, then sends its signed reply
// back under a new system prompt, which fails Anthropic's prefix check. It
// returns the second request's beta header and body.
func changedHistory(t *testing.T, client *Client, beta, body *string) (string, string) {
	t.Helper()
	question := llm.UserMessage(llm.Text("How many positive integers below 100 have exactly 6 positive divisors?"))
	settings := llm.Settings{MaxTokens: 4000, Reasoning: &llm.ReasoningSettings{Effort: "medium"}}
	first, err := llm.Generate(t.Context(), client, llm.Input{
		Model:    "claude-haiku-5-5",
		Messages: []llm.Message{question},
		Settings: settings,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(first.Message.Content, func(b llm.Content) bool {
		return b.Reasoning != nil
	}) {
		t.Fatalf("fixture reply has no thinking: %+v", first.Message.Content)
	}
	_, err = llm.Generate(t.Context(), client, llm.Input{
		Model:    "claude-haiku-5-5",
		System:   "Answer briefly.",
		Messages: []llm.Message{question, first.Message, llm.UserMessage(llm.Text("And below 200?"))},
		Settings: settings,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(*body, `"signature"`) {
		t.Fatalf("second request did not send the signed thinking back: %s", *body)
	}
	return *beta, *body
}

// By default a request that sends thinking drops blocks that fail the prefix
// check instead of failing, under either policy and for either thinking type.
func TestBlockBindingSentWithThinkingByDefault(t *testing.T) {
	for _, policy := range []llm.CapabilityPolicy{llm.CapabilityAdjust, llm.CapabilityStrict} {
		client, beta, body := bindingClient(t, Config{CapabilityPolicy: policy})
		gotBeta, gotBody := changedHistory(t, client, beta, body)
		thinking := sentThinking(t, gotBody)
		binding, _ := thinking["block_binding"].(map[string]any)
		if thinking["type"] != "adaptive" || len(binding) != 1 ||
			binding["prefix_mismatch_behavior"] != "drop_block" {
			t.Fatalf("policy %q: thinking = %v", policy, thinking)
		}
		if gotBeta != betaThinkingBindingControls {
			t.Fatalf("policy %q: beta = %q", policy, gotBeta)
		}
	}
	client, beta, body := bindingClient(t, Config{})
	_, err := llm.Generate(t.Context(), client, llm.Input{
		Model:    "claude-sonnet-4-6",
		Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
		Settings: llm.Settings{MaxTokens: 4000, Reasoning: &llm.ReasoningSettings{BudgetTokens: 2048}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	thinking := sentThinking(t, *body)
	if thinking["type"] != "enabled" || thinking["block_binding"] == nil || *beta != betaThinkingBindingControls {
		t.Fatalf("budget thinking = %v, beta = %q", thinking, *beta)
	}
}

// A request without reasoning to a model that does not think by default
// sends no thinking object, so neither the setting nor the beta header.
func TestBlockBindingOmittedWithoutThinking(t *testing.T) {
	client, beta, body := bindingClient(t, Config{})
	_, err := llm.Generate(t.Context(), client, llm.Input{
		Model:    "claude-sonnet-4-6",
		Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
		Settings: llm.Settings{MaxTokens: 4000},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if sentThinking(t, *body) != nil || *beta != "" {
		t.Fatalf("beta = %q, body = %s", *beta, *body)
	}
}

// A model that thinks by default returns signed thinking without Reasoning,
// so a request to it without Reasoning sends adaptive thinking, which it
// uses anyway, to carry the binding. It sends no effort, so the model's
// default effort applies. With no binding to send, nothing is added.
func TestBlockBindingSentWithDefaultThinking(t *testing.T) {
	thinking, beta, body := sendModel(t, Config{}, "claude-haiku-5-5", nil)
	binding, _ := thinking["block_binding"].(map[string]any)
	if len(thinking) != 2 || thinking["type"] != "adaptive" ||
		binding["prefix_mismatch_behavior"] != "drop_block" ||
		beta != betaThinkingBindingControls || strings.Contains(body, "output_config") {
		t.Fatalf("beta = %q, body = %s", beta, body)
	}
	thinking, beta, body = sendModel(t,
		Config{PrefixMismatchBehavior: PrefixMismatchBehaviorModelDefault}, "claude-haiku-5-5", nil)
	if thinking != nil || beta != "" {
		t.Fatalf("model default: beta = %q, body = %s", beta, body)
	}
	// A model the catalog does not know might not think by default, so it
	// never gets thinking turned on.
	thinking, beta, body = sendModel(t, Config{}, "claude-future-9", nil)
	if thinking != nil || beta != "" {
		t.Fatalf("unknown model: beta = %q, body = %s", beta, body)
	}
	// The catalog lists temperature as unsupported on Claude 5 models, so
	// the adjust policy omits it and the thinking object is still sent.
	temperature := 0.5
	thinking, beta, body = sendModel(t, Config{}, "claude-haiku-5-5", &temperature)
	binding, _ = thinking["block_binding"].(map[string]any)
	if thinking["type"] != "adaptive" || binding["prefix_mismatch_behavior"] != "drop_block" ||
		beta != betaThinkingBindingControls || strings.Contains(body, `"temperature"`) {
		t.Fatalf("omitted temperature: beta = %q, body = %s", beta, body)
	}
	// A temperature that is sent, which the API rejects beside thinking,
	// keeps it off, here on a model whose knowledge accepts both.
	info := haikuEvidence("https://api.anthropic.com/v1/messages")
	haiku := info["claude-haiku-5-5"]
	haiku.Capabilities.ReasoningByDefault = true
	haiku.Capabilities.Features[llm.FeatureTemperature] = llm.SupportSupported
	info["claude-haiku-5-5"] = haiku
	thinking, beta, body = sendModel(t,
		Config{Models: info, CapabilityPolicy: llm.CapabilityStrict}, "claude-haiku-5-5", &temperature)
	if thinking != nil || beta != "" || !strings.Contains(body, `"temperature":0.5`) {
		t.Fatalf("temperature: beta = %q, body = %s", beta, body)
	}
}

// sendModel sends "hi" to model with no Reasoning and returns the thinking
// object, beta header, and body sent.
func sendModel(
	t *testing.T,
	config Config,
	model string,
	temperature *float64,
) (map[string]any, string, string) {
	t.Helper()
	client, beta, body := bindingClient(t, config)
	_, err := llm.Generate(t.Context(), client, llm.Input{
		Model:    model,
		Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
		Settings: llm.Settings{MaxTokens: 4000, Temperature: temperature},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return sentThinking(t, *body), *beta, *body
}

func TestBlockBindingConfig(t *testing.T) {
	const proxy = "https://proxy.example/v1/messages"
	for _, test := range []struct {
		name   string
		config Config
		want   string // the prefix_mismatch_behavior sent, or empty for none
	}{
		{"error", Config{PrefixMismatchBehavior: PrefixMismatchBehaviorError}, "error"},
		{"model default", Config{PrefixMismatchBehavior: PrefixMismatchBehaviorModelDefault}, ""},
		{"unsupported", Config{Unsupported: []llm.Feature{FeatureThinkingBindingControls}}, ""},
		// A compatible destination may reject the beta, so it gets the
		// setting only when asked, under either policy.
		{"custom endpoint", Config{Provider: "proxy", Endpoint: proxy}, ""},
		{"custom endpoint strict", Config{
			Provider:         "proxy",
			Endpoint:         proxy,
			CapabilityPolicy: llm.CapabilityStrict,
		}, ""},
		{"custom endpoint explicit", Config{
			Provider:               "proxy",
			Endpoint:               proxy,
			PrefixMismatchBehavior: PrefixMismatchBehaviorDropBlock,
		}, "drop_block"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.config.Endpoint != "" {
				// The catalog covers only the public endpoint.
				test.config.Models = haikuEvidence(test.config.Endpoint)
			}
			client, beta, body := bindingClient(t, test.config)
			gotBeta, gotBody := changedHistory(t, client, beta, body)
			binding, _ := sentThinking(t, gotBody)["block_binding"].(map[string]any)
			if test.want == "" {
				if binding != nil || gotBeta != "" {
					t.Fatalf("binding = %v, beta = %q", binding, gotBeta)
				}
				return
			}
			if binding["prefix_mismatch_behavior"] != test.want || gotBeta != betaThinkingBindingControls {
				t.Fatalf("binding = %v, beta = %q", binding, gotBeta)
			}
		})
	}
}

func TestBlockBindingConfigErrors(t *testing.T) {
	for _, config := range []Config{
		{PrefixMismatchBehavior: "sometimes"},
		{
			PrefixMismatchBehavior: PrefixMismatchBehaviorError,
			Unsupported:            []llm.Feature{FeatureThinkingBindingControls},
		},
	} {
		if _, err := New(config); err == nil {
			t.Fatalf("New(%+v) succeeded", config)
		}
	}
}

// haikuEvidence is model knowledge for a custom endpoint, which the catalog
// does not cover.
func haikuEvidence(endpoint string) map[string]llm.ModelInfo {
	return map[string]llm.ModelInfo{
		"claude-haiku-5-5": {Evidence: llm.ModelEvidence{
			Model:       "claude-haiku-5-5",
			API:         API,
			Endpoint:    endpoint,
			Owner:       "test",
			Source:      "block binding fixture",
			Method:      llm.EvidenceFixture,
			QualifiedAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
		}, Capabilities: llm.Capabilities{
			MaxOutputTokens:  64_000,
			ReasoningEfforts: []string{"low", "medium", "high"},
			Features: map[llm.Feature]llm.Support{
				llm.FeatureText:            llm.SupportSupported,
				llm.FeatureMaxTokens:       llm.SupportSupported,
				llm.FeatureReasoningEffort: llm.SupportSupported,
			},
		}},
	}
}
