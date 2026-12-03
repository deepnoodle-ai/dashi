package gemini

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

var labelSchema = json.RawMessage(`{"type":"object","properties":{"label":{"type":"string","maxLength":8}},"required":["label"],"additionalProperties":false}`)

func structuredInput(stream bool) llm.Input {
	return llm.Input{
		Model:        "gemini-test",
		Stream:       stream,
		Messages:     []llm.Message{llm.UserMessage(llm.Text("Classify"))},
		OutputSchema: labelSchema,
	}
}

func TestStructuredOutputRequestBody(t *testing.T) {
	client, err := New(Config{APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	input := structuredInput(false)
	input.Tools = []tool.Definition{{
		Name:   "lookup",
		Schema: json.RawMessage(`{"type":"object","properties":{}}`),
	}}
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		GenerationConfig struct {
			ResponseMIMEType   string          `json:"responseMimeType"`
			ResponseJSONSchema json.RawMessage `json:"responseJsonSchema"`
		} `json:"generationConfig"`
		Tools []any `json:"tools"`
	}
	if err := json.Unmarshal(request.Body(), &body); err != nil {
		t.Fatal(err)
	}
	if body.GenerationConfig.ResponseMIMEType != "application/json" ||
		!jsonEqual(body.GenerationConfig.ResponseJSONSchema, labelSchema) || len(body.Tools) != 1 {
		t.Fatalf("body = %s", request.Body())
	}
}

// Each case is one generateContent response; stream cases split it into
// SSE chunks the way Google streams partial JSON.
func TestStructuredOutputResponses(t *testing.T) {
	cases := []struct {
		name   string
		stream bool
		chunks []string
		output string
		fail   bool
	}{
		{
			name:   "complete answer",
			chunks: []string{`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\n  \"label\": \"ok\"\n}","thoughtSignature":"c2ln"}]},"finishReason":"STOP"}]}`},
			output: `{
  "label": "ok"
}`,
		},
		{
			name:   "partial JSON in a stream",
			stream: true,
			chunks: []string{
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"la"}]}}]}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"bel\": \"o"}]}}]}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"k\"}"}]},"finishReason":"STOP"}]}`,
			},
			output: `{"label": "ok"}`,
		},
		{
			name:   "thought beside the answer",
			chunks: []string{`{"candidates":[{"content":{"role":"model","parts":[{"text":"weighing","thought":true},{"text":"{\"label\":\"ok\"}"}]},"finishReason":"STOP"}]}`},
			output: `{"label":"ok"}`,
		},
		{
			name:   "remark before code execution is not the answer",
			chunks: []string{`{"candidates":[{"content":{"role":"model","parts":[{"text":"Let me compute."},{"executableCode":{"language":"PYTHON","code":"print('ok')"}},{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":"ok\n"}},{"text":"{\"label\":\"ok\"}"}]},"finishReason":"STOP"}]}`},
			output: `{"label":"ok"}`,
		},
		{
			name:   "function call has no answer yet",
			chunks: []string{`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"c1","name":"lookup","args":{}}}]},"finishReason":"STOP"}]}`},
		},
		{
			name:   "output limit keeps output absent",
			chunks: []string{`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"label\":"}]},"finishReason":"MAX_TOKENS"}]}`},
		},
		{
			// Google does not enforce maxLength; Dashi does.
			name:   "unenforced keyword fails validation",
			chunks: []string{`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"label\":\"far too long\"}"}]},"finishReason":"STOP"}]}`},
			fail:   true,
		},
		{
			name:   "prose is not an object",
			chunks: []string{`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`},
			fail:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, chunk := range tc.chunks {
						io.WriteString(w, "data: "+chunk+"\n\n")
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, tc.chunks[0])
			}))
			defer server.Close()
			client := newTestClient(t, server)
			input := structuredInput(tc.stream)
			input.Tools = []tool.Definition{{Name: "lookup", Schema: json.RawMessage(`{"type":"object","properties":{}}`)}}
			request, err := client.Prepare(t.Context(), input)
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.Send(t.Context(), llm.Call{Request: request})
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
				t.Fatalf("output = %q, want %q", result.Output, tc.output)
			}
		})
	}
}
