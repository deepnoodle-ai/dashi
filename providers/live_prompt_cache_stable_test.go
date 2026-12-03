//go:build live

package providers_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
)

// StableTTL qualification (docs/prds/prompt-cache-stable-ttl.md). Run with:
// DASHI_LIVE_TEST=1 ANTHROPIC_API_KEY=... go test -tags live ./providers \
// -run TestLivePromptCacheStableTTL -v
// Two small paid calls to Haiku 5.5 with a long system prompt under a
// one-hour StableTTL and the default TTL. The first must write the system
// prompt for one hour and the messages for five minutes; the second, with one
// more turn, must read the system prompt.
func TestLivePromptCacheStableTTL(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	client := liveClient(t, "ANTHROPIC", func(key string) (llm.Client, error) {
		return messages.New(messages.Config{APIKey: key})
	})
	// A nonce keeps earlier runs' cache entries from answering this one.
	var system strings.Builder
	fmt.Fprintf(&system, "Run %d. You answer in one short sentence.\n", time.Now().UnixNano())
	for i := range 600 {
		fmt.Fprintf(&system, "Rule %d: keep answers brief, plain, and accurate.\n", i)
	}
	settings := llm.Settings{
		MaxTokens:   200,
		PromptCache: llm.PromptCache{StableTTL: time.Hour},
	}
	history := []llm.Message{llm.UserMessage(llm.Text(
		strings.Repeat("Here is some context about the weather today. ", 60) +
			"What color is the sky on a clear day?",
	))}
	first, err := llm.Generate(t.Context(), client, llm.Input{
		Model:    "claude-haiku-5-5",
		System:   system.String(),
		Messages: history,
		Settings: settings,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	u := first.Usage
	t.Logf("first: input %d, 1h writes %d, all writes %d, reads %d",
		u.InputTokens, u.CacheCreation1hInputTokens, u.CacheCreationInputTokens, u.CacheReadInputTokens)
	if u.CacheCreation1hInputTokens == 0 ||
		u.CacheCreationInputTokens <= u.CacheCreation1hInputTokens {
		t.Fatalf("first call did not write the system prompt for 1h and the messages for 5m: %+v", u)
	}
	history = append(history, first.Message, llm.UserMessage(llm.Text("And at sunset?")))
	second, err := llm.Generate(t.Context(), client, llm.Input{
		Model:    "claude-haiku-5-5",
		System:   system.String(),
		Messages: history,
		Settings: settings,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	u2 := second.Usage
	t.Logf("second: input %d, 1h writes %d, all writes %d, reads %d",
		u2.InputTokens, u2.CacheCreation1hInputTokens, u2.CacheCreationInputTokens, u2.CacheReadInputTokens)
	if u2.CacheReadInputTokens < u.CacheCreation1hInputTokens || u2.CacheCreation1hInputTokens != 0 {
		t.Fatalf("second call did not read the stable part: %+v", u2)
	}
}
