//go:build live

package gemini_test

import (
	"cmp"
	"encoding/json"
	"os"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/tool"
)

// TestLiveNativeStructuredOutput: DASHI_LIVE_TEST=1 with GEMINI_API_KEY;
// GEMINI_MODEL defaults to gemini-4-hydrogen. Per client: one blocking and
// one streamed call, then a two-call tool leg (the model calls get_weather,
// then answers in the schema), and one call with Google Search. Ten small
// paid calls. With
// DASHI_LIVE_VERTEX_TEST=1 and GOOGLE_CLOUD_PROJECT it adds one blocking call
// on each Vertex client.
func TestLiveNativeStructuredOutput(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" || os.Getenv("GEMINI_API_KEY") == "" {
		t.Skip("set DASHI_LIVE_TEST=1 and GEMINI_API_KEY to make paid calls")
	}
	model := cmp.Or(os.Getenv("GEMINI_MODEL"), "gemini-4-hydrogen")
	clients := map[string]func() (llm.Client, error){
		"generate_content": func() (llm.Client, error) { return gemini.New(gemini.Config{}) },
		"interactions":     func() (llm.Client, error) { return gemini.NewInteractions(gemini.InteractionsConfig{}) },
	}
	for name, newClient := range clients {
		t.Run(name, func(t *testing.T) {
			client, err := newClient()
			if err != nil {
				t.Fatal(err)
			}
			for _, stream := range []bool{false, true} {
				liveStructuredCall(t, client, model, stream)
			}
			liveStructuredToolLeg(t, client, model)
			liveStructuredSearch(t, client, model)
		})
	}
	if os.Getenv("DASHI_LIVE_VERTEX_TEST") == "1" {
		vertex := map[string]func() (llm.Client, error){
			"vertex_generate_content": func() (llm.Client, error) { return gemini.New(gemini.Config{Vertex: true}) },
			"vertex_interactions":     func() (llm.Client, error) { return gemini.NewInteractions(gemini.InteractionsConfig{Vertex: true}) },
		}
		for name, newClient := range vertex {
			t.Run(name, func(t *testing.T) {
				client, err := newClient()
				if err != nil {
					t.Fatal(err)
				}
				liveStructuredCall(t, client, model, false)
			})
		}
	}
}

var liveCitySchema = json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"},"temp_c":{"type":"number"}},"required":["city","temp_c"],"additionalProperties":false}`)

func liveStructuredCall(t *testing.T, client llm.Client, model string, stream bool) {
	t.Helper()
	result, err := llm.Generate(t.Context(), client, llm.Input{
		Model:        model,
		Stream:       stream,
		Messages:     []llm.Message{llm.UserMessage(llm.Text("Paris is 18.5 C today. Report the city and temperature."))},
		OutputSchema: liveCitySchema,
	}, nil)
	if err != nil {
		t.Fatalf("stream=%t: %v", stream, err)
	}
	var value struct {
		City  string  `json:"city"`
		TempC float64 `json:"temp_c"`
	}
	if json.Unmarshal(result.Output, &value) != nil || value.City == "" || value.TempC != 18.5 {
		t.Fatalf("stream=%t output=%s", stream, result.Output)
	}
	t.Logf("model=%s stream=%t output=%s usage=%+v", result.Served.Model, stream, result.Output, result.Usage)
}

func liveStructuredToolLeg(t *testing.T, client llm.Client, model string) {
	t.Helper()
	weather := tool.Definition{
		Name:        "get_weather",
		Description: "Get the current temperature in Celsius for a city.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
	}
	input := llm.Input{
		Model:        model,
		Messages:     []llm.Message{llm.UserMessage(llm.Text("What is the temperature in Paris right now?"))},
		Tools:        []tool.Definition{weather},
		OutputSchema: liveCitySchema,
	}
	first, err := llm.Generate(t.Context(), client, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	var call *tool.Call
	for _, part := range first.Message.Content {
		if part.ToolCall != nil {
			call = part.ToolCall
		}
	}
	if call == nil || first.Output != nil {
		t.Fatalf("first call: no tool call or early output: %+v", first.Message)
	}
	input.Messages = append(input.Messages, first.Message, llm.UserMessage(llm.Content{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResult{CallID: call.ID, Output: tool.TextOutput("The temperature in Paris is 17.5 C.")},
	}))
	second, err := llm.Generate(t.Context(), client, input, nil)
	if err != nil {
		t.Fatal(err)
	}
	var value struct {
		TempC float64 `json:"temp_c"`
	}
	if json.Unmarshal(second.Output, &value) != nil || value.TempC != 17.5 {
		t.Fatalf("second call output=%s message=%+v", second.Output, second.Message)
	}
	t.Logf("tool leg: call=%s(%s) output=%s", call.Name, call.Args, second.Output)
}

// liveStructuredSearch: Google Search runs beside a schema; its steps may sit
// before the answer.
func liveStructuredSearch(t *testing.T, client llm.Client, model string) {
	t.Helper()
	schema := json.RawMessage(`{"type":"object","properties":{"winner":{"type":"string"},"year":{"type":"integer"}},"required":["winner","year"],"additionalProperties":false}`)
	result, err := llm.Generate(t.Context(), client, llm.Input{
		Model:        model,
		Messages:     []llm.Message{llm.UserMessage(llm.Text("Search the web: who won the most recent men's FIFA World Cup, and in what year?"))},
		Tools:        []tool.Definition{gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{}).Definition},
		OutputSchema: schema,
	}, nil)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	var value struct {
		Winner string `json:"winner"`
		Year   int    `json:"year"`
	}
	if json.Unmarshal(result.Output, &value) != nil || value.Winner == "" || value.Year == 0 {
		t.Fatalf("search output=%s", result.Output)
	}
	kinds := []llm.ContentKind{}
	for _, part := range result.Message.Content {
		kinds = append(kinds, part.Kind)
	}
	t.Logf("search: output=%s content=%v usage=%+v", result.Output, kinds, result.Usage)
}
