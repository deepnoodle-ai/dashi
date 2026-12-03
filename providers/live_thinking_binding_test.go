//go:build live

package providers_test

import (
	"os"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
)

// Thinking block binding qualification. Run with:
// DASHI_LIVE_TEST=1 ANTHROPIC_API_KEY=... go test -tags live ./providers \
// -run TestLiveThinkingBlockBinding -v
// Three small paid calls to Haiku 5.5: one that thinks, then the same history
// sent again after the system prompt changed, which fails Anthropic's prefix
// check. With "error" the API must reject it, which shows the setting and
// beta header arrived; with the default the API must drop the stale block
// and answer.
func TestLiveThinkingBlockBinding(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	const model = "claude-haiku-5-5"
	settings := llm.Settings{
		MaxTokens: 4000,
		Reasoning: &llm.ReasoningSettings{Effort: "medium"},
	}
	question := llm.UserMessage(llm.Text(
		"How many positive integers below 200 have exactly 6 positive divisors? " +
			"Answer with just the number.",
	))
	byDefault := liveClient(t, "ANTHROPIC", func(key string) (llm.Client, error) {
		return messages.New(messages.Config{APIKey: key})
	})
	first, err := llm.Generate(t.Context(), byDefault, llm.Input{
		Model:    model,
		Messages: []llm.Message{question},
		Settings: settings,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	signed := false
	for _, b := range first.Message.Content {
		signed = signed || b.Reasoning != nil
	}
	if !signed {
		t.Skip("the model answered without thinking; nothing to bind")
	}
	changed := llm.Input{
		Model:  model,
		System: "Answer briefly.",
		Messages: []llm.Message{
			question,
			first.Message,
			llm.UserMessage(llm.Text("And below 300? Just the number.")),
		},
		Settings: settings,
	}
	strict := liveClient(t, "ANTHROPIC", func(key string) (llm.Client, error) {
		return messages.New(messages.Config{
			APIKey:                 key,
			PrefixMismatchBehavior: messages.PrefixMismatchBehaviorError,
		})
	})
	_, err = llm.Generate(t.Context(), strict, changed, nil)
	if err == nil || !strings.Contains(err.Error(), "bound to a different conversation") {
		t.Fatalf("error behavior: err = %v, want a prefix check 400", err)
	}
	t.Logf("error behavior: %v", err)
	second, err := llm.Generate(t.Context(), byDefault, changed, nil)
	if err != nil {
		t.Fatalf("default behavior: %v", err)
	}
	if second.Stop.Kind != llm.StopFinished || second.Message.Text() == "" {
		t.Fatalf("stop = %+v, reply = %q", second.Stop, second.Message.Text())
	}
	t.Logf("default behavior: reply = %q, usage = %+v", second.Message.Text(), second.Usage)
}
