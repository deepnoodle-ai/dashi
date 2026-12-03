package gemini_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/tool"
)

var placeSchema = json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"},"country":{"type":"string"}},"required":["city","country"],"additionalProperties":false}`)

func structuredHello(stream bool) llm.Input {
	input := hello("gemini-3.1-flash-lite", stream)
	input.OutputSchema = placeSchema
	return input
}

func TestInteractionsStructuredOutputRequestBody(t *testing.T) {
	server, client := newInteractionsServer(t, 200, "structured-output.json")
	input := structuredHello(false)
	input.Tools = []tool.Definition{weatherTool, gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{}).Definition}
	if _, _, err := interactionsCall(t, client, input); err != nil {
		t.Fatal(err)
	}
	var body struct {
		ResponseFormat struct {
			Type     string          `json:"type"`
			MIMEType string          `json:"mime_type"`
			Schema   json.RawMessage `json:"schema"`
		} `json:"response_format"`
		Tools []any `json:"tools"`
	}
	if err := json.Unmarshal(server.body, &body); err != nil {
		t.Fatal(err)
	}
	if body.ResponseFormat.Type != "text" || body.ResponseFormat.MIMEType != "application/json" ||
		string(body.ResponseFormat.Schema) != string(placeSchema) || len(body.Tools) != 2 {
		t.Fatalf("body = %s", server.body)
	}
}

// The fixtures are live responses from gemini-3.1-flash-lite, captured
// 2026-12-03: a thought step, then a model_output step holding the JSON.
func TestInteractionsStructuredOutputFixtures(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		stream  bool
	}{
		{"structured-output.json", false},
		{"structured-output-stream.txt", true},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			_, client := newInteractionsServer(t, 200, tc.fixture)
			result, _, err := interactionsCall(t, client, structuredHello(tc.stream))
			if err != nil {
				t.Fatal(err)
			}
			var place struct{ City, Country string }
			if json.Unmarshal(result.Output, &place) != nil || place.City != "Paris" || place.Country != "France" {
				t.Fatalf("output = %q", result.Output)
			}
		})
	}
}

func TestInteractionsStructuredOutputResponses(t *testing.T) {
	cases := []struct {
		name    string
		fixture string
		stream  bool
		output  string
		fail    bool
	}{
		{
			name:   "partial JSON across deltas and steps",
			stream: true,
			fixture: "data: " + `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}` + "\n\n" +
				"data: " + `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"{\"city\":\"Pa"}}` + "\n\n" +
				"data: " + `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"ris\","}}` + "\n\n" +
				"data: " + `{"event_type":"step.stop","index":0}` + "\n\n" +
				"data: " + `{"event_type":"step.start","index":1,"step":{"type":"model_output"}}` + "\n\n" +
				"data: " + `{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"\"country\":\"France\"}"}}` + "\n\n" +
				"data: " + `{"event_type":"step.stop","index":1}` + "\n\n" +
				"data: " + `{"event_type":"interaction.completed","interaction":{"status":"completed","object":"interaction","model":"m"}}` + "\n\n",
			output: `{"city":"Paris","country":"France"}`,
		},
		{
			name:    "function call has no answer yet",
			fixture: `{"status":"requires_action","object":"interaction","model":"m","steps":[{"type":"function_call","id":"c1","name":"get_weather","arguments":{"city":"Paris"}}]}`,
		},
		{
			name:    "Google Search beside the answer",
			fixture: `{"status":"completed","object":"interaction","model":"m","steps":[{"type":"google_search_call","id":"s1","arguments":{"queries":["eiffel tower city"]}},{"type":"google_search_result","call_id":"s1","result":[{"url":"https://example.test","title":"t"}]},{"type":"model_output","content":[{"type":"text","text":"{\"city\":\"Paris\",\"country\":\"France\"}"}]}]}`,
			output:  `{"city":"Paris","country":"France"}`,
		},
		{
			name:    "remark before Google Search is not the answer",
			fixture: `{"status":"completed","object":"interaction","model":"m","steps":[{"type":"model_output","content":[{"type":"text","text":"Let me search."}]},{"type":"google_search_call","id":"s1","arguments":{"queries":["eiffel tower city"]}},{"type":"google_search_result","call_id":"s1","result":[{"url":"https://example.test","title":"t"}]},{"type":"model_output","content":[{"type":"text","text":"{\"city\":\"Paris\",\"country\":\"France\"}"}]}]}`,
			output:  `{"city":"Paris","country":"France"}`,
		},
		{
			name:    "missing required property",
			fixture: `{"status":"completed","object":"interaction","model":"m","steps":[{"type":"model_output","content":[{"type":"text","text":"{\"city\":\"Paris\"}"}]}]}`,
			fail:    true,
		},
		{
			name:    "no text",
			fixture: `{"status":"completed","object":"interaction","model":"m","steps":[{"type":"thought","signature":"c2ln"}]}`,
			fail:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, client := newInteractionsServer(t, 200, tc.fixture)
			input := structuredHello(tc.stream)
			input.Tools = []tool.Definition{weatherTool}
			result, _, err := interactionsCall(t, client, input)
			if tc.fail {
				failure, ok := errors.AsType[*llm.Error](err)
				if !ok || failure.Category != llm.ErrorProtocol || result.Output != nil {
					t.Fatalf("err = %v, output = %s", err, result.Output)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(result.Output) != tc.output {
				t.Fatalf("output = %q, want %q (stop %+v)", result.Output, tc.output, result.Stop)
			}
		})
	}
}
