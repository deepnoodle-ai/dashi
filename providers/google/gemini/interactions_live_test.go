//go:build live

package gemini_test

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/internal/providertest"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/tool"
)

// These are the Interactions cases of the live provider and agent probes,
// plus two Interactions-only probes. Each names its gate and its calls.

func newLiveInteractions(key string) (llm.Client, error) {
	return gemini.NewInteractions(gemini.InteractionsConfig{
		APIKey:           key,
		CapabilityPolicy: llm.CapabilityAdjust,
	})
}

// DASHI_LIVE_TEST=1 with GEMINI_API_KEY and GEMINI_MODEL; two paid requests.
func TestLiveInteractionsFinalFacts(t *testing.T) {
	providertest.LiveFinalFacts(t, os.Getenv("GEMINI_API_KEY"), os.Getenv("GEMINI_MODEL"), newLiveInteractions)
}

// DASHI_LIVE_TEST=1 with GEMINI_API_KEY. The context probe uploads more than
// a million tokens of text, which Google rejects before inference.
func TestLiveInteractionsErrorReasons(t *testing.T) {
	providertest.LiveErrorReasons(t, providertest.ErrorProbe{
		KeyEnv: "GEMINI_API_KEY",
		Model:  "gemini-3.1-flash-lite",
		Window: 1_048_576,
		Media:  true,
		New: func() (llm.Client, error) {
			return gemini.NewInteractions(gemini.InteractionsConfig{CapabilityPolicy: llm.CapabilityAdjust})
		},
	})
}

func liveInteractionsAgent(t *testing.T) (llm.Client, string) {
	t.Helper()
	key, modelName := providertest.AgentCredentials(t, "GEMINI")
	client, err := newLiveInteractions(key)
	if err != nil {
		t.Fatal(err)
	}
	return client, modelName
}

// DASHI_LIVE_AGENT_TEST=1 with GEMINI_API_KEY and GEMINI_MODEL; three paid
// calls.
func TestLiveInteractionsAgentTurn(t *testing.T) {
	client, modelName := liveInteractionsAgent(t)
	providertest.AgentTurn(t, "gemini-interactions", client, modelName)
}

// One paid call.
func TestLiveInteractionsStructuredOutput(t *testing.T) {
	client, modelName := liveInteractionsAgent(t)
	providertest.StructuredOutput(t, client, modelName)
}

var liveWeather = tool.Definition{
	Name:        "get_weather",
	Description: "Get the current weather for a city.",
	Schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
}

// liveCall sends one request and appends the reply to messages, then a
// canned result for each tool call.
func liveCall(t *testing.T, client llm.Client, input llm.Input) (llm.Result, []llm.Message) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	request, err := client.Prepare(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Send(ctx, llm.Call{Request: request})
	if err != nil {
		t.Fatalf("%s: %v", client.API(), err)
	}
	messages := append(input.Messages, result.Message)
	for _, part := range result.Message.Content {
		if part.ToolCall != nil {
			messages = append(messages, llm.UserMessage(llm.Content{
				Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResult{
					CallID: part.ToolCall.ID,
					Output: tool.TextOutput(`{"temp_c":21,"sky":"cloudy"}`),
				},
			}))
		}
	}
	return result, messages
}

var liveHandoff = llm.ContentPolicy{
	UnreplayableReasoning:       llm.ReasoningOmit,
	ForeignProviderToolActivity: llm.ProviderToolOmit,
	UnreplayableCitations:       llm.CitationOmit,
}

// MultiTurnReplay: a Google Search, a local tool call with reasoning, and a
// follow-up, each request carrying the whole history. No call may fail.
// DASHI_LIVE_AGENT_TEST=1; three or four small paid calls.
func TestLiveInteractionsMultiTurnReplay(t *testing.T) {
	client, modelName := liveInteractionsAgent(t)
	summary := true
	input := llm.Input{
		Model: modelName,
		Tools: []tool.Definition{
			liveWeather,
			gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{}).Definition,
		},
		Settings: llm.Settings{
			MaxTokens:        4096,
			Reasoning:        &llm.ReasoningSettings{Effort: "low"},
			ReasoningSummary: &summary,
		},
		Messages: []llm.Message{llm.UserMessage(llm.Text(
			"Search the web for which country won the 2022 FIFA World Cup, then call get_weather for its capital.",
		))},
	}
	sawSearch, sawCall := false, false
	for call := 0; call < 4; call++ {
		result, messages := liveCall(t, client, input)
		for _, part := range result.Message.Content {
			sawSearch = sawSearch || part.ProviderToolUse != nil
			sawCall = sawCall || part.ToolCall != nil
		}
		input.Messages = messages
		if result.Stop.Kind != llm.StopToolUse {
			break
		}
	}
	input.Messages = append(input.Messages, llm.UserMessage(llm.Text("In one sentence, repeat the temperature you found.")))
	result, _ := liveCall(t, client, input)
	if !sawSearch || !sawCall || !strings.Contains(result.Message.Text(), "21") {
		t.Fatalf("search=%t call=%t final=%q", sawSearch, sawCall, result.Message.Text())
	}
}

// ForeignHistory: a tool call made on gemini.New continues on Interactions,
// and a tool call made on Interactions continues on gemini.New, which sends
// it with Google's skip value. DASHI_LIVE_AGENT_TEST=1; four small paid calls.
func TestLiveInteractionsForeignHistory(t *testing.T) {
	interactions, modelName := liveInteractionsAgent(t)
	generate, err := gemini.New(gemini.Config{CapabilityPolicy: llm.CapabilityAdjust})
	if err != nil {
		t.Fatal(err)
	}
	input := llm.Input{
		Model:         modelName,
		Tools:         []tool.Definition{liveWeather},
		ContentPolicy: liveHandoff,
		Settings:      llm.Settings{MaxTokens: 2048, ToolChoice: &llm.ToolChoice{Mode: llm.ToolChoiceAny}},
		Messages: []llm.Message{llm.UserMessage(llm.Text(
			"What is the weather in Paris? Use the tool.",
		))},
	}
	first, messages := liveCall(t, generate, input)
	if len(messages) != 3 {
		t.Fatalf("gemini.New did not call the tool: %+v", first.Message.Content)
	}
	input.Messages = messages
	input.Settings.ToolChoice = nil
	result, _ := liveCall(t, interactions, input)
	if !strings.Contains(result.Message.Text(), "21") {
		t.Fatalf("answer = %q", result.Message.Text())
	}

	// The reverse: the tool call is still open when the session moves.
	input.Settings.ToolChoice = &llm.ToolChoice{Mode: llm.ToolChoiceAny}
	input.Messages = []llm.Message{llm.UserMessage(llm.Text(
		"What is the weather in Rome? Use the tool.",
	))}
	first, messages = liveCall(t, interactions, input)
	if len(messages) != 3 {
		t.Fatalf("Interactions did not call the tool: %+v", first.Message.Content)
	}
	input.Messages = messages
	input.Settings.ToolChoice = nil
	result, _ = liveCall(t, generate, input)
	if !strings.Contains(result.Message.Text(), "21") {
		t.Fatalf("answer on gemini.New = %q", result.Message.Text())
	}
}

// CitedHandoff: a Google Search answer on Interactions carries citations; the
// next call goes to Anthropic, which gets the text without them.
// DASHI_LIVE_AGENT_TEST=1 with ANTHROPIC_API_KEY (ANTHROPIC_MODEL defaults to
// claude-haiku-5-5); two small paid calls.
func TestLiveInteractionsCitedHandoff(t *testing.T) {
	interactions, modelName := liveInteractionsAgent(t)
	key := os.Getenv("ANTHROPIC_API_KEY")
	if key == "" {
		t.Fatal("ANTHROPIC_API_KEY is required")
	}
	anthropic, err := messages.New(messages.Config{APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	input := llm.Input{
		Model:         modelName,
		Tools:         []tool.Definition{gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{}).Definition},
		ContentPolicy: liveHandoff,
		Settings:      llm.Settings{MaxTokens: 2048},
		Messages: []llm.Message{llm.UserMessage(llm.Text(
			"Search the web: which country won the 2022 FIFA World Cup? Answer in one sentence.",
		))},
	}
	first, history := liveCall(t, interactions, input)
	cited := false
	for _, part := range first.Message.Content {
		cited = cited || part.Block != nil && part.Block.Text != nil && len(part.Block.Text.Citations) > 0
	}
	if !cited {
		t.Fatalf("Interactions answer has no citations: %+v", first.Message.Content)
	}
	input.Model = cmp.Or(os.Getenv("ANTHROPIC_MODEL"), "claude-haiku-5-5")
	input.Tools = nil
	input.Messages = append(history, llm.UserMessage(llm.Text("Name that country's capital in one word.")))
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	request, err := anthropic.Prepare(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	omitted := 0
	for _, change := range request.Snapshot().ContentChanges {
		if change.Action == llm.ContentChangeOmitCitations {
			omitted++
		}
	}
	if omitted == 0 {
		t.Fatalf("no citation omission recorded: %+v", request.Snapshot().ContentChanges)
	}
	result, err := anthropic.Send(ctx, llm.Call{Request: request})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("omitted citations on %d blocks; Anthropic answered %q", omitted, result.Message.Text())
	if !strings.Contains(result.Message.Text(), "Buenos Aires") {
		t.Fatalf("answer = %q", result.Message.Text())
	}
}

// DASHI_LIVE_VERTEX_TEST=1 with GOOGLE_CLOUD_PROJECT and ADC (gcloud auth
// application-default login); GOOGLE_CLOUD_LOCATION (global, us, eu, or a
// us-* or europe-* region) and GEMINI_MODEL are optional. One small streamed call on Vertex AI.
func TestLiveInteractionsVertex(t *testing.T) {
	if os.Getenv("DASHI_LIVE_VERTEX_TEST") != "1" {
		t.Skip("set DASHI_LIVE_VERTEX_TEST=1 to make a paid Vertex Interactions call")
	}
	if os.Getenv("GOOGLE_CLOUD_PROJECT") == "" {
		t.Fatal("GOOGLE_CLOUD_PROJECT is required")
	}
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{Vertex: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	request, err := client.Prepare(ctx, llm.Input{
		Model:    cmp.Or(os.Getenv("GEMINI_MODEL"), "gemini-3.8-flash"),
		Stream:   true,
		Messages: []llm.Message{llm.UserMessage(llm.Text("Reply with the single word: ready"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Send(ctx, llm.Call{Request: request})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(result.Message.Text()), "ready") || result.Usage.InputTokens == 0 {
		t.Fatalf("result = %q, usage %+v", result.Message.Text(), result.Usage)
	}
}

// VertexToolSearch: Vertex has no Google tool search, so a Turn with deferred
// tools uses Dashi's: the model calls dashi_search_tools, the tool loads,
// and the model calls it. Gated like TestLiveInteractionsVertex; two or three
// small calls.
func TestLiveInteractionsVertexToolSearch(t *testing.T) {
	if os.Getenv("DASHI_LIVE_VERTEX_TEST") != "1" {
		t.Skip("set DASHI_LIVE_VERTEX_TEST=1 to make paid Vertex Interactions calls")
	}
	if os.Getenv("GOOGLE_CLOUD_PROJECT") == "" {
		t.Fatal("GOOGLE_CLOUD_PROJECT is required")
	}
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{Vertex: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	out, err := (&dashi.Runner{Client: client, Tools: liveShopTools(t)}).Run(ctx, dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{
			Model:        cmp.Or(os.Getenv("GEMINI_MODEL"), "gemini-3.8-flash"),
			Instructions: "Use tools for facts; never guess. Keep answers to one sentence.",
			Limits:       dashi.Limits{ModelCalls: 5},
		},
		Input: []llm.Message{llm.UserMessage(llm.Text("What is the weather in Paris right now?"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	starts, ran := liveSearchReport(t, out)
	if out.Stop.Kind != dashi.StopCompleted || len(starts) == 0 {
		t.Fatalf("stop = %+v", out.Stop)
	}
	last := starts[len(starts)-1]
	if starts[0].ToolSearch != dashi.ToolSearchModeDashi || !slices.Contains(ran, dashi.SearchToolsTool) ||
		!slices.Contains(ran, "get_weather") || !slices.Contains(last.LoadedTools, "get_weather") {
		t.Fatalf("mode %q ran %v loaded %v", starts[0].ToolSearch, ran, last.LoadedTools)
	}
}

// StreamedReplay: the first two calls stream, so their thought and
// function_call steps are rebuilt from deltas; the third, complete call
// replays that history, signatures included, and must not be refused.
// DASHI_LIVE_AGENT_TEST=1 with GEMINI_API_KEY and GEMINI_MODEL; three small
// paid calls.
func TestLiveInteractionsStreamedReplay(t *testing.T) {
	client, modelName := liveInteractionsAgent(t)
	summary := true
	input := llm.Input{
		Model:  modelName,
		Stream: true,
		Tools:  []tool.Definition{liveWeather},
		Settings: llm.Settings{
			MaxTokens:        2048,
			Reasoning:        &llm.ReasoningSettings{Effort: "low"},
			ReasoningSummary: &summary,
			ToolChoice:       &llm.ToolChoice{Mode: llm.ToolChoiceAny},
		},
		Messages: []llm.Message{llm.UserMessage(llm.Text("What is the weather in Paris? Use the tool."))},
	}
	first, messages := liveCall(t, client, input)
	signed := false
	for _, part := range first.Message.Content {
		if part.Replay != nil && strings.Contains(string(part.Replay.Raw), `"signature"`) {
			signed = true
		}
	}
	if len(messages) != 3 || !signed {
		t.Fatalf("streamed call: signed=%t content %+v", signed, first.Message.Content)
	}
	input.Messages = messages
	input.Settings.ToolChoice = nil
	second, messages := liveCall(t, client, input)
	if !strings.Contains(second.Message.Text(), "21") {
		t.Fatalf("streamed answer = %q", second.Message.Text())
	}
	input.Stream = false
	input.Messages = append(messages, llm.UserMessage(llm.Text("In one word, was it cloudy or sunny?")))
	third, _ := liveCall(t, client, input)
	t.Logf("first %d parts, answer %q, follow-up %q", len(first.Message.Content), second.Message.Text(), third.Message.Text())
	if !strings.Contains(strings.ToLower(third.Message.Text()), "cloudy") {
		t.Fatalf("follow-up = %q", third.Message.Text())
	}
}
