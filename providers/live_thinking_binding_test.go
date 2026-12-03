//go:build live

package providers_test

import (
	"cmp"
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
	requireThinkingDropped(t, second)
	t.Logf("default behavior: reply = %q, usage = %+v", second.Message.Text(), second.Usage)
}

// requireThinkingDropped fails unless the result reports the dropped block.
func requireThinkingDropped(t *testing.T, result llm.Result) {
	t.Helper()
	for _, w := range result.Warnings {
		if w.Code == messages.WarningThinkingDropped &&
			strings.Contains(w.Message, "prefix_binding_mismatch") {
			t.Logf("warning: %s", w.Message)
			return
		}
	}
	t.Fatalf("no thinking_dropped warning: %+v", result.Warnings)
}

// Claude 5 models think with no thinking parameter, so a conversation
// without Reasoning holds signed thinking too. Run with:
// DASHI_LIVE_TEST=1 ANTHROPIC_API_KEY=... go test -tags live ./providers \
// -run TestLiveThinkingBlockBindingWithoutReasoning -v
// Three small paid calls to Fable 5.2, which rejects a changed prefix when
// no setting is sent: one that thinks, then its history under a new system
// prompt, first with PrefixMismatchBehaviorModelDefault (sends nothing, as
// before the fix: the API must return the 400), then by default (the client
// sends adaptive thinking with the binding: the API must answer).
func TestLiveThinkingBlockBindingWithoutReasoning(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid provider calls")
	}
	model := cmp.Or(os.Getenv("DASHI_LIVE_MODEL"), "claude-fable-5-2")
	settings := llm.Settings{MaxTokens: 4000}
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
	unset := liveClient(t, "ANTHROPIC", func(key string) (llm.Client, error) {
		return messages.New(messages.Config{
			APIKey:                 key,
			PrefixMismatchBehavior: messages.PrefixMismatchBehaviorModelDefault,
		})
	})
	_, err = llm.Generate(t.Context(), unset, changed, nil)
	if err == nil || !strings.Contains(err.Error(), "bound to a different conversation") {
		t.Fatalf("no setting: err = %v, want a prefix check 400", err)
	}
	t.Logf("no setting: %v", err)
	second, err := llm.Generate(t.Context(), byDefault, changed, nil)
	if err != nil {
		t.Fatalf("default behavior: %v", err)
	}
	if second.Stop.Kind != llm.StopFinished || second.Message.Text() == "" {
		t.Fatalf("stop = %+v, reply = %q", second.Stop, second.Message.Text())
	}
	requireThinkingDropped(t, second)
	t.Logf("default behavior: reply = %q, usage = %+v", second.Message.Text(), second.Usage)
}
