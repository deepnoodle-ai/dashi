package catalog

import (
	"slices"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
)

// Prompt cache facts, read 2026-09-29. See design/prompt-cache.md.
const (
	anthropicPromptCaching = "https://platform.claude.com/docs/en/" +
		"build-with-claude/prompt-caching"
	openAIPromptCaching = "https://developers.openai.com/api/docs/guides/" +
		"prompt-caching"
)

var (
	// openAIExtendedRetention is OpenAI's list of models that accept
	// prompt_cache_retention "24h", copied rather than derived from versions.
	openAIExtendedRetention = []string{
		"gpt-5.5",
		"gpt-5.5-pro",
		"gpt-5.4",
		"gpt-5.2",
		"gpt-5.1",
		"gpt-4.1",
	}
	// openAIGPT56Cache lists the models on OpenAI's caching from GPT-5.6:
	// a 30-minute default lifetime with writes at 1.25x input, a 12-hour
	// lifetime on the Responses API with writes at 2.5x (read 2026-12-03),
	// and a key that separates accounting.
	openAIGPT56Cache = []string{
		"gpt-6.3-astra",
		"gpt-6.2-astra",
		"gpt-6.2-sol",
		"gpt-6-astra",
		"gpt-6.1-sol",
		"gpt-6.1-terra",
		"gpt-6-sol",
		"gpt-6-luna",
		"gpt-6.2-cyber",
		"gpt-6-cyber",
		"gpt-5.6",
		"gpt-5.6-sol",
		"gpt-5.6-terra",
		"gpt-5.6-luna",
		"gpt-5.6-cyber",
		"gpt-daybreak-blue-latest",
		"gpt-daybreak-red-latest",
	}
)

// promptCacheClaims states that every Claude model and every OpenAI
// Responses model accepts a prompt cache request.
func promptCacheClaims() []claimSource {
	var responses []string
	for _, e := range Entries("openai") {
		if slices.Contains(e.APIs, "openai.responses") {
			responses = append(responses, e.Model)
		}
	}
	return []claimSource{
		{
			url:     anthropicPromptCaching,
			models:  claudeAll,
			feature: llm.FeaturePromptCache,
			support: llm.SupportSupported,
		},
		{
			url:     openAIPromptCaching,
			models:  responses,
			feature: llm.FeaturePromptCache,
			support: llm.SupportSupported,
		},
	}
}

func TestPromptCacheLifetimesFollowTheSourceLists(t *testing.T) {
	const minute = time.Minute
	for _, provider := range Providers() {
		for _, e := range Entries(provider) {
			var ttls []time.Duration
			keyDefault := false
			if provider == "openai" &&
				slices.Contains(e.APIs, "openai.responses") {
				switch {
				case slices.Contains(openAIGPT56Cache, e.Model):
					ttls = []time.Duration{30 * minute, 12 * time.Hour}
				case slices.Contains(openAIExtendedRetention, e.Model):
					ttls = []time.Duration{5 * minute, 24 * time.Hour}
					keyDefault = true
				default:
					ttls = []time.Duration{5 * minute}
					keyDefault = true
				}
			}
			c := e.Capabilities
			if !slices.Equal(c.CacheTTLs, ttls) ||
				c.CacheKeyDefault != keyDefault {
				t.Fatalf(
					"%s %s cache ttls %v key default %v, want %v %v",
					provider,
					e.Model,
					c.CacheTTLs,
					c.CacheKeyDefault,
					ttls,
					keyDefault,
				)
			}
		}
	}
}

// OpenAI bills 12-hour writes at 2.5x input, twice the 30-minute write rate,
// in every tier. Only models that offer 12 hours carry the rate.
func TestTwelveHourWriteRateIsTwiceTheDefaultWrite(t *testing.T) {
	for _, provider := range Providers() {
		for _, e := range Entries(provider) {
			if e.Pricing == nil {
				continue
			}
			offers := slices.Contains(e.Capabilities.CacheTTLs, 12*time.Hour)
			sets := []llm.Rates{e.Pricing.Base}
			for _, tier := range e.Pricing.Tiers {
				sets = append(sets, tier.Rates)
			}
			for _, r := range sets {
				switch {
				case !offers && r.CacheWrite12h != nil:
					t.Fatalf("%s %s prices 12h writes it cannot send", provider, e.Model)
				case offers && (r.CacheWrite12h == nil ||
					r.CacheWrite12h.Nanos() != 2*r.CacheWrite.Nanos()):
					t.Fatalf("%s %s 12h rate %v, want twice %v",
						provider, e.Model, r.CacheWrite12h, r.CacheWrite)
				}
			}
		}
	}
}

func TestAutoCacheMarksOnlyTheClaudeAPI(t *testing.T) {
	for _, provider := range Providers() {
		for _, d := range Destinations(provider) {
			want := d.API == "anthropic.messages" &&
				d.Endpoint == "https://api.anthropic.com/v1/messages"
			if d.AutoCache != want || AutoCache(d.API, d.Endpoint) != want {
				t.Fatalf("%s %s auto cache = %v, want %v",
					provider, d.Endpoint, d.AutoCache, want)
			}
		}
	}
	if AutoCache("anthropic.messages", "https://proxy.example/v1/messages") {
		t.Fatal("an undocumented endpoint caches by default")
	}
}
