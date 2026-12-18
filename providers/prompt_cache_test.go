package providers_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/grok"
	"github.com/deepnoodle-ai/dashi/providers/openai/completions"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

// cacheBody decodes a prepared body for field checks.
func cacheBody(t *testing.T, r llm.Request) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(r.Body(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func cacheInput(model string, ttl time.Duration) llm.Input {
	return llm.Input{
		Model:  model,
		System: "You are terse.",
		Tools: []tool.Definition{
			{Name: "look", Description: "Look.", Schema: json.RawMessage(`{"type":"object"}`)},
			{Name: "fetch", Description: "Fetch.", Schema: json.RawMessage(`{"type":"object"}`)},
		},
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
		Settings: llm.Settings{PromptCache: llm.PromptCache{TTL: ttl}},
	}
}

// ttlAdjustment returns the prompt cache lifetime decision, if any.
func ttlAdjustment(r llm.Request) (llm.Adjustment, bool) {
	for _, a := range r.Adjustments() {
		if a.Field == llm.SettingPromptCacheTTL {
			return a, true
		}
	}
	return llm.Adjustment{}, false
}

func TestAnthropicCachePointsPerLifetime(t *testing.T) {
	p := newMessages(t, messages.Config{APIKey: "test"})
	ephemeral := map[string]any{"type": "ephemeral"}
	oneHour := map[string]any{"type": "ephemeral", "ttl": "1h"}
	for _, tc := range []struct {
		name      string
		ttl       time.Duration
		point     map[string]any
		effective time.Duration
		action    llm.AdjustmentAction // empty means none
	}{
		{"zero caches by default", 0, ephemeral, 5 * time.Minute, llm.AdjustmentDefault},
		{"5m is the default lifetime", 5 * time.Minute, ephemeral, 5 * time.Minute, ""},
		{"30m is met by 1h", 30 * time.Minute, oneHour, 30 * time.Minute, ""},
		{"1h", time.Hour, oneHour, time.Hour, ""},
		{"2h clamps to 1h", 2 * time.Hour, oneHour, time.Hour, llm.AdjustmentClamp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := cacheInput("claude-sonnet-5", tc.ttl)
			before, _ := json.Marshal(in)
			r, err := p.Prepare(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			if after, _ := json.Marshal(in); string(after) != string(before) {
				t.Fatal("preparation changed caller input")
			}
			body := cacheBody(t, r)
			system := body["system"].([]any)[0].(map[string]any)
			tools := body["tools"].([]any)
			if !reflect.DeepEqual(system["cache_control"], tc.point) ||
				!reflect.DeepEqual(body["cache_control"], tc.point) {
				t.Fatalf("cache points: system %v, top %v", system["cache_control"], body["cache_control"])
			}
			for _, def := range tools {
				if _, ok := def.(map[string]any)["cache_control"]; ok {
					t.Fatal("a tool has a cache point although the system prompt holds it")
				}
			}
			if got := r.Effective().PromptCache.TTL; got != tc.effective {
				t.Fatalf("effective ttl = %v, want %v", got, tc.effective)
			}
			a, ok := ttlAdjustment(r)
			if ok != (tc.action != "") || a.Action != tc.action {
				t.Fatalf("ttl adjustment = %+v", r.Adjustments())
			}
			warned := len(r.Warnings()) > 0
			if warned != (tc.action == llm.AdjustmentClamp) {
				t.Fatalf("warnings = %+v", r.Warnings())
			}
		})
	}
}

func TestAnthropicFixedCachePointPlacement(t *testing.T) {
	p := newMessages(t, messages.Config{APIKey: "test"})

	// Without system text the fixed point is on the last tool definition.
	in := cacheInput("claude-sonnet-5", 0)
	in.System = ""
	r, err := p.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	body := cacheBody(t, r)
	tools := body["tools"].([]any)
	if _, ok := tools[0].(map[string]any)["cache_control"]; ok {
		t.Fatal("the first tool has a cache point")
	}
	if tools[1].(map[string]any)["cache_control"] == nil ||
		body["cache_control"] == nil || body["system"] != nil {
		t.Fatalf("tool-only cache points: %s", r.Body())
	}

	// System text hoisted from the history follows the fixed point.
	in = cacheInput("claude-sonnet-5", 0)
	in.Messages = append(
		[]llm.Message{{Role: llm.RoleSystem, Content: []llm.Content{llm.Text("Be kind.")}}},
		in.Messages...,
	)
	r, err = p.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	system := cacheBody(t, r)["system"].([]any)
	if len(system) != 2 || system[0].(map[string]any)["cache_control"] == nil ||
		system[1].(map[string]any)["cache_control"] != nil {
		t.Fatalf("hoisted system text: %v", system)
	}

	// With neither, only the automatic point remains.
	in = cacheInput("claude-sonnet-5", 0)
	in.System, in.Tools = "", nil
	r, err = p.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if body := cacheBody(t, r); body["cache_control"] == nil ||
		strings.Count(string(r.Body()), "cache_control") != 1 {
		t.Fatalf("automatic point only: %s", r.Body())
	}
}

func TestAnthropicCacheDisableAndDestinations(t *testing.T) {
	public := newMessages(t, messages.Config{APIKey: "test"})
	in := cacheInput("claude-sonnet-5", 0)
	in.Settings.PromptCache.Disable = true
	r, err := public.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(r.Body()), "cache_control") || len(r.Adjustments()) != 1 {
		t.Fatalf("disabled cache sent %s, %+v", r.Body(), r.Adjustments())
	}

	in.Settings.PromptCache.TTL = time.Hour
	if _, err := public.Prepare(t.Context(), in); err == nil ||
		!strings.Contains(err.Error(), "disable and ttl are both set") {
		t.Fatalf("disable with ttl: %v", err)
	}

	// A proxy is not a catalog destination: no default, and an explicit
	// lifetime is sent as unverified, or refused under strict.
	proxy := newMessages(t, messages.Config{
		Provider: "proxy",
		Endpoint: "https://proxy.example/v1/messages",
		APIKey:   "test",
	})
	r, err = proxy.Prepare(t.Context(), cacheInput("claude-sonnet-5", 0))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(r.Body()), "cache_control") {
		t.Fatalf("proxy cached by default: %s", r.Body())
	}
	r, err = proxy.Prepare(t.Context(), cacheInput("claude-sonnet-5", time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(r.Body()), `"ttl":"1h"`) ||
		!slices.Contains(r.Snapshot().Unverified, llm.FeaturePromptCache) {
		t.Fatalf("explicit proxy cache: %s, %v", r.Body(), r.Snapshot().Unverified)
	}
	strict := newMessages(t, messages.Config{
		Provider:         "proxy",
		Endpoint:         "https://proxy.example/v1/messages",
		APIKey:           "test",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if _, err := strict.Prepare(t.Context(), cacheInput("claude-sonnet-5", time.Hour)); err == nil {
		t.Fatal("strict sent a cache request of unknown support")
	}
	strictPublic := newMessages(t, messages.Config{
		APIKey:           "test",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if _, err := strictPublic.Prepare(t.Context(), cacheInput("claude-sonnet-5", 2*time.Hour)); err == nil {
		t.Fatal("strict clamped a cache lifetime")
	}
}

func TestResponsesCacheKeyAndRetention(t *testing.T) {
	p := newResponses(t, responses.Config{APIKey: "test"})
	for _, tc := range []struct {
		name      string
		model     string
		ttl       time.Duration
		retention any // nil means absent
		options   any // prompt_cache_options.ttl; nil means absent
		effective time.Duration
		action    llm.AdjustmentAction
	}{
		{"listed model keeps its default for 5m", "gpt-5.5", 5 * time.Minute, nil, nil, 5 * time.Minute, ""},
		{"listed model sends 24h for 1h", "gpt-5.5", time.Hour, "24h", nil, time.Hour, ""},
		{"unlisted model clamps 1h to 5m", "gpt-5.4-mini", time.Hour, nil, nil, 5 * time.Minute, llm.AdjustmentClamp},
		{"GPT-5.6 meets 30m without a field", "gpt-5.6", 30 * time.Minute, nil, nil, 30 * time.Minute, ""},
		{"GPT-5.6 sends 12h for 1h", "gpt-5.6", time.Hour, nil, "12h", time.Hour, ""},
		{"GPT-5.6 clamps 24h to 12h", "gpt-6-luna", 24 * time.Hour, nil, "12h", 12 * time.Hour, llm.AdjustmentClamp},
		{"zero sends no lifetime", "gpt-5.5", 0, nil, nil, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := cacheInput(tc.model, tc.ttl)
			in.Settings.PromptCache.Key = "conversation-7"
			r, err := p.Prepare(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			body := cacheBody(t, r)
			var options any
			if o, ok := body["prompt_cache_options"].(map[string]any); ok {
				options = o["ttl"]
			}
			if body["prompt_cache_key"] != "conversation-7" ||
				body["prompt_cache_retention"] != tc.retention ||
				options != tc.options {
				t.Fatalf("cache fields: %s", r.Body())
			}
			if got := r.Effective().PromptCache.TTL; got != tc.effective {
				t.Fatalf("effective ttl = %v, want %v", got, tc.effective)
			}
			a, ok := ttlAdjustment(r)
			if ok != (tc.action != "") || a.Action != tc.action ||
				(len(r.Warnings()) > 0) != (tc.action != "") {
				t.Fatalf("adjustments %+v warnings %+v", r.Adjustments(), r.Warnings())
			}
		})
	}
	strict := newResponses(t, responses.Config{
		APIKey:           "test",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if _, err := strict.Prepare(t.Context(), cacheInput("gpt-5.6", 24*time.Hour)); err == nil {
		t.Fatal("strict clamped a cache lifetime")
	}

	// Grok's ModelInfo states no prompt cache support, so no field is sent,
	// the lifetime is omitted with a warning, and the cost stays bounded.
	g, err := grok.New(grok.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := g.Prepare(t.Context(), cacheInput("grok-4.7", time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	a, ok := ttlAdjustment(r)
	if !ok || a.Action != llm.AdjustmentOmit || len(r.Warnings()) != 1 ||
		strings.Contains(string(r.Body()), "prompt_cache") ||
		r.Effective().PromptCache.TTL != 0 {
		t.Fatalf("grok: %s, %+v", r.Body(), r.Adjustments())
	}
	info := r.Snapshot().ModelInfo
	if info == nil || info.Pricing == nil {
		t.Fatal("grok-4.7 has no catalog pricing")
	}
	if _, ok := llm.WorstCaseCost(r, *info.Pricing); !ok {
		t.Fatal("grok cost risk was not bounded")
	}
}

func TestResponsesCacheKeyIsSentAsGiven(t *testing.T) {
	p := newResponses(t, responses.Config{APIKey: "test"})
	key := func(k string, disable bool) any {
		in := cacheInput("gpt-5.5", 0)
		in.Settings.PromptCache = llm.PromptCache{Key: k, Disable: disable}
		r, err := p.Prepare(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		if r.Effective().PromptCache.Key != k {
			t.Fatalf("effective key changed: %q", r.Effective().PromptCache.Key)
		}
		return cacheBody(t, r)["prompt_cache_key"]
	}
	exact := strings.Repeat("k", 64)
	if got := key(exact, false); got != exact {
		t.Fatalf("64-character key sent as %v", got)
	}
	long := strings.Repeat("k", 65)
	hashed, _ := key(long, false).(string)
	if len(hashed) != 38 || !strings.HasPrefix(hashed, "dashi-") ||
		key(long, false) != hashed {
		t.Fatalf("long key sent as %q", hashed)
	}
	// Disable turns off cache requests, not OpenAI's per-key accounting.
	if got := key("tenant-4", true); got != "tenant-4" {
		t.Fatalf("disabled cache dropped the key: %v", got)
	}

	// Another Responses endpoint gets the key only with evidence.
	other := newResponses(t, responses.Config{
		Provider: "other",
		Endpoint: "https://other.example/v1/responses",
		APIKey:   "test",
	})
	in := cacheInput("gpt-5.5", 0)
	in.Settings.PromptCache.Key = "tenant-4"
	r, err := other.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(r.Body()), "prompt_cache") {
		t.Fatalf("unqualified endpoint got cache fields: %s", r.Body())
	}
}

// OpenAI gets the system prompt as the first developer message, so it is
// part of the cached prefix; from GPT-6.2 the instructions field follows the
// input and is never cached. Other Responses destinations keep the field.
func TestResponsesSystemPromptPlacement(t *testing.T) {
	g, err := grok.New(grok.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	other := newResponses(t, responses.Config{
		Provider: "other",
		Endpoint: "https://other.example/v1/responses",
		APIKey:   "test",
	})
	openai := newResponses(t, responses.Config{APIKey: "test"})
	for _, tc := range []struct {
		name   string
		client llm.Client
		model  string
	}{
		{"openai gpt-6.2", openai, "gpt-6.2-sol"},
		{"openai older model", openai, "gpt-6-luna"},
		{"grok", g, "grok-4.7"},
		{"other endpoint", other, "gpt-5.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := cacheInput(tc.model, 0)
			in.Messages = append(
				[]llm.Message{{
					Role:    llm.RoleDeveloper,
					Content: []llm.Content{llm.Text("Be kind.")},
				}},
				in.Messages...,
			)
			r, err := tc.client.Prepare(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			body := cacheBody(t, r)
			input, _ := body["input"].([]any)
			roles := make([]any, len(input))
			for i, item := range input {
				roles[i] = item.(map[string]any)["role"]
			}
			if tc.client != openai {
				if body["instructions"] != "You are terse." ||
					!reflect.DeepEqual(roles, []any{"developer", "user"}) {
					t.Fatalf("body: %s", r.Body())
				}
				return
			}
			first, _ := input[0].(map[string]any)
			want := []any{map[string]any{"type": "input_text", "text": "You are terse."}}
			if _, ok := body["instructions"]; ok ||
				!reflect.DeepEqual(roles, []any{"developer", "developer", "user"}) ||
				!reflect.DeepEqual(first["content"], want) {
				t.Fatalf("body: %s", r.Body())
			}
		})
	}
	// No system prompt adds no message.
	in := cacheInput("gpt-6.2-sol", 0)
	in.System = ""
	r, err := openai.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if input := cacheBody(t, r)["input"].([]any); len(input) != 1 {
		t.Fatalf("body: %s", r.Body())
	}
}

func TestCompletionsOmitsCacheLifetime(t *testing.T) {
	p, err := completions.New(completions.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	in := cacheInput("gpt-5.5", time.Hour)
	in.Settings.PromptCache.Key = "tenant-4"
	r, err := p.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := ttlAdjustment(r)
	if !ok || a.Action != llm.AdjustmentOmit || len(r.Warnings()) != 1 ||
		strings.Contains(string(r.Body()), "cache") {
		t.Fatalf("completions: %s, %+v", r.Body(), r.Adjustments())
	}
	strict, err := completions.New(completions.Config{
		APIKey:           "test",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := strict.Prepare(t.Context(), in); err == nil {
		t.Fatal("strict omitted a cache lifetime")
	}
}

// A Responses model that states cache support but lists no lifetimes gets
// no retention, so a requested lifetime is omitted with a warning, never
// reported as met; strict refuses it.
func TestResponsesUnknownLifetimesOmitTheLifetime(t *testing.T) {
	const endpoint = "https://api.openai.com/v1/responses"
	info := textModel(providerCase{name: "openai"}, endpoint)
	info.Capabilities.Features[llm.FeaturePromptCache] = llm.SupportSupported
	models := map[string]llm.ModelInfo{"requested": info}
	in := cacheInput("requested", time.Hour)
	in.Settings.PromptCache.Key = "conversation-7"

	p := newResponses(t, responses.Config{APIKey: "test", Models: models})
	r, err := p.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	body := cacheBody(t, r)
	a, ok := ttlAdjustment(r)
	if !ok || a.Action != llm.AdjustmentOmit || len(r.Warnings()) != 1 ||
		body["prompt_cache_retention"] != nil ||
		body["prompt_cache_key"] != "conversation-7" ||
		r.Effective().PromptCache.TTL != 0 {
		t.Fatalf("unknown lifetimes: %s, %+v", r.Body(), r.Adjustments())
	}

	strict := newResponses(t, responses.Config{
		APIKey:           "test",
		Models:           models,
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if _, err := strict.Prepare(t.Context(), in); err == nil {
		t.Fatal("strict reported an unsendable cache lifetime as met")
	}
}

// stableInput is cacheInput with a StableTTL.
func stableInput(model string, ttl, stable time.Duration) llm.Input {
	in := cacheInput(model, ttl)
	in.Settings.PromptCache.StableTTL = stable
	return in
}

// StableTTL sets the fixed cache point on the tools and system prompt; TTL
// keeps setting the automatic point, which comes after it.
func TestAnthropicStableTTL(t *testing.T) {
	p := newMessages(t, messages.Config{APIKey: "test"})
	ephemeral := map[string]any{"type": "ephemeral"}
	oneHour := map[string]any{"type": "ephemeral", "ttl": "1h"}
	for _, tc := range []struct {
		name         string
		ttl, stable  time.Duration
		fixed, tail  map[string]any
		effectiveTTL time.Duration
	}{
		{"1h stable, default tail", 0, time.Hour, oneHour, ephemeral, 0},
		{"1h stable, 5m tail", 5 * time.Minute, time.Hour, oneHour, ephemeral, 5 * time.Minute},
		{"stable below ttl changes nothing", time.Hour, 5 * time.Minute, oneHour, oneHour, time.Hour},
		{"2h stable clamps to 1h", 0, 2 * time.Hour, oneHour, ephemeral, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := p.Prepare(t.Context(), stableInput("claude-sonnet-5", tc.ttl, tc.stable))
			if err != nil {
				t.Fatal(err)
			}
			body := cacheBody(t, r)
			system := body["system"].([]any)[0].(map[string]any)
			if !reflect.DeepEqual(system["cache_control"], tc.fixed) ||
				!reflect.DeepEqual(body["cache_control"], tc.tail) {
				t.Fatalf("cache points: system %v, top %v", system["cache_control"], body["cache_control"])
			}
			if got := r.Effective().PromptCache.TTL; got != tc.effectiveTTL {
				t.Fatalf("effective ttl = %v, want %v", got, tc.effectiveTTL)
			}
			if _, ok := ttlAdjustment(r); ok {
				t.Fatalf("a StableTTL request recorded a ttl default: %+v", r.Adjustments())
			}
		})
	}

	// Without system text the one-hour point goes on the last tool that is
	// not deferred: here the tool search tool, which follows the deferred one.
	in := stableInput("claude-sonnet-5", 0, time.Hour)
	in.System = ""
	in.Tools = append(in.Tools, tool.Definition{
		Name: "later", Description: "Later.", Schema: json.RawMessage(`{"type":"object"}`), DeferLoading: true,
	})
	r, err := p.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	body := cacheBody(t, r)
	tools := body["tools"].([]any)
	last := len(tools) - 1
	if !reflect.DeepEqual(tools[last].(map[string]any)["cache_control"], oneHour) ||
		!reflect.DeepEqual(body["cache_control"], ephemeral) {
		t.Fatalf("tool-only cache points: %s", r.Body())
	}
	for i, def := range tools {
		if i != last && def.(map[string]any)["cache_control"] != nil {
			t.Fatalf("tool %d has a cache point: %s", i, r.Body())
		}
	}

	// A StableTTL is an explicit request: a proxy without default caching
	// still gets both points.
	proxy := newMessages(t, messages.Config{
		Provider: "proxy",
		Endpoint: "https://proxy.example/v1/messages",
		APIKey:   "test",
	})
	r, err = proxy.Prepare(t.Context(), stableInput("claude-sonnet-5", 0, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if b := cacheBody(t, r); b["cache_control"] == nil ||
		!strings.Contains(string(r.Body()), `"ttl":"1h"`) ||
		!slices.Contains(r.Snapshot().Unverified, llm.FeaturePromptCache) {
		t.Fatalf("explicit proxy stable cache: %s", r.Body())
	}

	// Strict refuses a clamp, and Disable with StableTTL is invalid.
	strict := newMessages(t, messages.Config{APIKey: "test", CapabilityPolicy: llm.CapabilityStrict})
	if _, err := strict.Prepare(t.Context(), stableInput("claude-sonnet-5", 0, 2*time.Hour)); err == nil {
		t.Fatal("strict clamped a stable lifetime")
	}
	in = stableInput("claude-sonnet-5", 0, time.Hour)
	in.Settings.PromptCache.Disable = true
	if _, err := p.Prepare(t.Context(), in); err == nil {
		t.Fatal("disable with stable_ttl was accepted")
	}
}

// A route with one retention per request meets the longer lifetime; a route
// with no lifetime control omits StableTTL with a warning.
func TestStableTTLOnOtherRoutes(t *testing.T) {
	p := newResponses(t, responses.Config{APIKey: "test"})
	r, err := p.Prepare(t.Context(), stableInput("gpt-5.5", 0, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if cacheBody(t, r)["prompt_cache_retention"] != "24h" || len(r.Warnings()) != 0 {
		t.Fatalf("responses: %s, %+v", r.Body(), r.Warnings())
	}

	c, err := completions.New(completions.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	r, err = c.Prepare(t.Context(), stableInput("gpt-5.5", 0, time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	warnings := r.Warnings()
	if len(warnings) != 1 || warnings[0].Field != llm.SettingPromptCacheStableTTL ||
		warnings[0].Code != llm.WarningSettingOmitted ||
		r.Effective().PromptCache.StableTTL != 0 {
		t.Fatalf("completions: %+v", warnings)
	}
}
