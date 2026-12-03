package messages

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
)

// Fixtures, captured live from claude-haiku-5-5 on 2026-12-03: the reply in
// thinking-signed.json sent back under a new system prompt, with
// prefix_mismatch_behavior drop_block and the thinking-binding-controls beta.
//   - thinking-dropped.json: the reply, whose input_transformations names
//     the dropped block messages.1.content.0.
//   - thinking-dropped-stream.sse: the same request streamed; message_start
//     carries the array.

// fixtureClient is a Messages client that answers every request with the
// given response body, as an event stream when stream is set.
func fixtureClient(t *testing.T, response string, stream bool) *Client {
	t.Helper()
	contentType := "application/json"
	if stream {
		contentType = "text/event-stream"
	}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {contentType}},
			Body:       io.NopCloser(strings.NewReader(response)),
			Request:    r,
		}, nil
	})
	client, err := New(Config{
		APIKey:   "test",
		Provider: "anthropic",
		Client:   &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// droppedResult sends a Haiku 5.5 request with an unsupported temperature,
// which the adjust policy omits with a warning, and returns the result.
func droppedResult(t *testing.T, response string, stream bool) llm.Result {
	t.Helper()
	temperature := 0.5
	result, err := llm.Generate(t.Context(), fixtureClient(t, response, stream), llm.Input{
		Model:    "claude-haiku-5-5",
		Messages: []llm.Message{llm.UserMessage(llm.Text("And below 200?"))},
		Settings: llm.Settings{MaxTokens: 2000, Temperature: &temperature},
		Stream:   stream,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// A dropped thinking block is reported after the request's own warnings,
// whether the call streamed or not.
func TestThinkingDroppedWarning(t *testing.T) {
	for _, test := range []struct {
		fixture string
		stream  bool
	}{
		{"thinking-dropped.json", false},
		{"thinking-dropped-stream.sse", true},
	} {
		result := droppedResult(t, readFixture(t, test.fixture), test.stream)
		want := "prefix_binding_mismatch: Anthropic dropped 1 thinking block " +
			"(messages.1.content.0): the system prompt, tools, or an earlier " +
			"message changed after the model wrote each block"
		if len(result.Warnings) != 2 ||
			result.Warnings[0].Code != llm.WarningSettingOmitted ||
			result.Warnings[1] != (llm.Warning{Code: WarningThinkingDropped, Message: want}) {
			t.Fatalf("%s: warnings = %+v", test.fixture, result.Warnings)
		}
	}
}

// After a mid-stream fallback the final message_delta carries the serving
// model's entries, which replace those of message_start.
func TestThinkingDroppedWarningFromMessageDelta(t *testing.T) {
	stream := strings.Replace(
		readFixture(t, "thinking-dropped-stream.sse"),
		`{"type":"message_delta",`,
		`{"type":"message_delta","input_transformations":[`+
			`{"type":"thinking_dropped","path":"messages.1.content.0","reason":"model_binding_mismatch"}],`,
		1,
	)
	result := droppedResult(t, stream, true)
	if len(result.Warnings) != 2 ||
		!strings.HasPrefix(result.Warnings[1].Message, "model_binding_mismatch:") {
		t.Fatalf("warnings = %+v", result.Warnings)
	}
}

func TestDroppedThinkingWarnings(t *testing.T) {
	got := droppedThinkingWarnings([]inputTransformation{
		{"thinking_dropped", "messages.1.content.0", "prefix_binding_mismatch"},
		{"thinking_dropped", "messages.3.content.0", "organization_binding_mismatch"},
		{"thinking_dropped", "messages.5.content.0", "prefix_binding_mismatch"},
		// Read as sent, not dropped: not a warning.
		{"thinking_mismatch_allowed", "messages.7.content.0", "prefix_binding_mismatch"},
		// Unknown types and reasons are ignored, as Anthropic asks.
		{"thinking_rewritten", "messages.9.content.0", "prefix_binding_mismatch"},
		{"thinking_dropped", "messages.9.content.0", "new_reason"},
	})
	want := []string{
		"prefix_binding_mismatch: Anthropic dropped 2 thinking blocks " +
			"(messages.1.content.0, messages.5.content.0): the system prompt, " +
			"tools, or an earlier message changed after the model wrote each block",
		"organization_binding_mismatch: Anthropic dropped 1 thinking block " +
			"(messages.3.content.0): another organization wrote each block",
	}
	var messages []string
	for _, w := range got {
		if w.Code != WarningThinkingDropped || w.Field != "" {
			t.Fatalf("warning = %+v", w)
		}
		messages = append(messages, w.Message)
	}
	if !slices.Equal(messages, want) {
		t.Fatalf("messages = %q", messages)
	}
	if droppedThinkingWarnings(nil) != nil {
		t.Fatal("no entries gave warnings")
	}
}
