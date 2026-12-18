package gemini_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

// interactionsServer serves fixture to every request and records the last
// request body.
type interactionsServer struct {
	url  string
	body []byte
}

func newInteractionsServer(t *testing.T, status int, fixture string) (*interactionsServer, *gemini.InteractionsClient) {
	t.Helper()
	s := &interactionsServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.body, _ = io.ReadAll(r.Body)
		if r.Header.Get("X-Goog-Api-Key") != "test" {
			t.Errorf("api key header = %q", r.Header.Get("X-Goog-Api-Key"))
		}
		if strings.HasSuffix(fixture, ".txt") || strings.HasPrefix(fixture, "data:") {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(status)
		_, _ = w.Write(readFixture(t, fixture))
	}))
	t.Cleanup(server.Close)
	s.url = server.URL + "/v1beta/interactions"
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{
		Provider: "google",
		APIKey:   "test",
		Endpoint: s.url,
		// Short waits keep resends fast in tests.
		Retries: llm.HTTPRetries{InitialDelay: time.Millisecond, MaxDelay: time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, client
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	if strings.ContainsAny(name, "{: ") {
		return []byte(name)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", "interactions", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func interactionsCall(t *testing.T, client llm.Client, input llm.Input) (llm.Result, []llm.Delta, error) {
	t.Helper()
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	var deltas []llm.Delta
	result, err := client.Send(t.Context(), llm.Call{
		Request: request,
		Sink:    func(d llm.Delta) { deltas = append(deltas, d) },
	})
	return result, deltas, err
}

func hello(model string, stream bool) llm.Input {
	return llm.Input{
		Model:    model,
		Stream:   stream,
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
	}
}

var weatherTool = tool.Definition{
	Name:        "get_weather",
	Description: "Get the weather for a city.",
	Schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
}

func TestInteractionsRequestBody(t *testing.T) {
	server, client := newInteractionsServer(t, 200, "text.json")
	summary := true
	input := llm.Input{
		Model:  "gemini-3.8-flash",
		System: "Be brief.",
		Messages: []llm.Message{llm.UserMessage(
			llm.Text("What is this?"),
			llm.Content{Kind: llm.ContentBlock, Block: &content.Block{
				Kind:  content.KindImage,
				Image: &content.Image{Source: content.Source{MIMEType: "image/png", Data: []byte("png")}},
			}},
		)},
		Tools: []tool.Definition{
			weatherTool,
			gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{}).Definition,
		},
		Settings: llm.Settings{
			MaxTokens:        1000,
			Reasoning:        &llm.ReasoningSettings{Effort: "low"},
			ReasoningSummary: &summary,
			ToolChoice:       &llm.ToolChoice{Mode: llm.ToolChoiceAuto},
		},
	}
	if _, _, err := interactionsCall(t, client, input); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(server.body, &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"model":              "gemini-3.8-flash",
		"store":              false,
		"stream":             false,
		"system_instruction": "Be brief.",
		"input": []any{map[string]any{"type": "user_input", "content": []any{
			map[string]any{"type": "text", "text": "What is this?"},
			map[string]any{"type": "image", "mime_type": "image/png", "data": "cG5n"},
		}}},
		"tools": []any{
			map[string]any{
				"type":        "function",
				"name":        "get_weather",
				"description": "Get the weather for a city.",
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"city": map[string]any{"type": "string"}},
					"required":   []any{"city"},
				},
			},
			map[string]any{"type": "google_search"},
		},
		// Auto with Google tools and functions sends no tool_choice.
		"generation_config": map[string]any{
			"max_output_tokens":  float64(1000),
			"thinking_level":     "low",
			"thinking_summaries": "auto",
		},
	}
	if !reflect.DeepEqual(body, want) {
		got, _ := json.MarshalIndent(body, "", " ")
		t.Fatalf("body =\n%s", got)
	}
}

func TestInteractionsToolChoice(t *testing.T) {
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		choice llm.ToolChoice
		want   string
	}{
		{llm.ToolChoice{Mode: llm.ToolChoiceAuto}, `"auto"`},
		{llm.ToolChoice{Mode: llm.ToolChoiceNone}, `"none"`},
		{llm.ToolChoice{Mode: llm.ToolChoiceAny}, `"any"`},
		{llm.ToolChoice{Mode: llm.ToolChoiceTool, Name: "get_weather"}, `{"allowed_tools":{"mode":"any","tools":["get_weather"]}}`},
	} {
		input := hello("gemini-3.8-flash", false)
		input.Tools = []tool.Definition{weatherTool}
		input.Settings.ToolChoice = &tc.choice
		request, err := client.Prepare(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			GenerationConfig struct {
				ToolChoice json.RawMessage `json:"tool_choice"`
			} `json:"generation_config"`
		}
		_ = json.Unmarshal(request.Body(), &body)
		if string(body.GenerationConfig.ToolChoice) != tc.want {
			t.Fatalf("%s: tool_choice = %s", tc.choice.Mode, body.GenerationConfig.ToolChoice)
		}
	}
}

func TestInteractionsBudgetBecomesThinkingLevel(t *testing.T) {
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		budget int
		level  string
	}{
		// gemini-4-hydrogen accepts low, medium, high, and xhigh, so
		// minimal snaps to low.
		{500, "low"},
		{2_000, "low"},
		{4_096, "low"},
		{10_000, "medium"},
		{20_000, "high"},
		{50_000, "xhigh"},
	} {
		input := hello("gemini-4-hydrogen", false)
		temperature := 0.5
		input.Settings.Temperature = &temperature
		input.Settings.Reasoning = &llm.ReasoningSettings{BudgetTokens: tc.budget}
		request, err := client.Prepare(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		if got := request.Effective().Reasoning; got == nil || got.Effort != tc.level {
			t.Fatalf("budget %d: effective = %+v, want %s", tc.budget, got, tc.level)
		}
		var reasoning, temp int
		for _, a := range request.Snapshot().Adjustments {
			switch a.Field {
			case llm.SettingReasoning:
				reasoning++
				want := `{"effort":"` + tc.level + `"}`
				if a.Action != llm.AdjustmentClamp ||
					!strings.Contains(string(a.Requested), "budget_tokens") ||
					string(a.Effective) != want {
					t.Fatalf("budget %d: adjustment = %+v", tc.budget, a)
				}
			case llm.SettingTemperature:
				temp++
				if a.Action != llm.AdjustmentOmit {
					t.Fatalf("temperature adjustment = %+v", a)
				}
			}
		}
		if reasoning != 1 || temp != 1 {
			t.Fatalf("budget %d: adjustments = %+v", tc.budget, request.Snapshot().Adjustments)
		}
		if strings.Contains(string(request.Body()), "temperature") {
			t.Fatal("temperature was sent")
		}
	}
	strict, _ := gemini.NewInteractions(gemini.InteractionsConfig{
		APIKey:           "test",
		CapabilityPolicy: llm.CapabilityStrict,
	})
	input := hello("gemini-4-hydrogen", false)
	input.Settings.Reasoning = &llm.ReasoningSettings{BudgetTokens: 2000}
	if _, err := strict.Prepare(t.Context(), input); err == nil {
		t.Fatal("strict policy accepted a reasoning budget")
	}
}

func TestInteractionsRefusesEffortWithBudget(t *testing.T) {
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	input := hello("gemini-4-hydrogen", false)
	input.Settings.Reasoning = &llm.ReasoningSettings{Effort: "high", BudgetTokens: 2000}
	if _, err := client.Prepare(t.Context(), input); err == nil ||
		!strings.Contains(err.Error(), "choose reasoning effort or token budget") {
		t.Fatalf("err = %v, want a refusal of effort with budget", err)
	}
}

// A usage object that fails its checks is dropped; the content stays.
func TestInteractionsBadUsageKeepsContent(t *testing.T) {
	const badUsage = `"usage":{"total_input_tokens":-1,"total_output_tokens":2}`
	complete := `{"id":"r1","object":"interaction","model":"m","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"Hello"}]}],` + badUsage + `}`
	stream := "data: " + strings.Join([]string{
		`{"event_type":"interaction.created","interaction":{"id":"r1","object":"interaction","model":"m"}}`,
		`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"Hel"}]}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"lo"}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"interaction.completed","interaction":{"id":"r1","object":"interaction","model":"m","status":"completed",` + badUsage + `}}`,
	}, "\n\ndata: ") + "\n\n"
	for name, tc := range map[string]struct {
		fixture string
		stream  bool
	}{
		"complete": {complete, false},
		"stream":   {stream, true},
	} {
		_, client := newInteractionsServer(t, 200, tc.fixture)
		result, _, err := interactionsCall(t, client, hello("m", tc.stream))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := result.Message.Text(); got != "Hello" {
			t.Fatalf("%s: text = %q, want Hello", name, got)
		}
		if result.Usage != nil {
			t.Fatalf("%s: usage = %+v, want none", name, result.Usage)
		}
	}
}

// A dropped usage object keeps its grounding search count, and the cost
// shows as partial because the token counts are gone.
func TestInteractionsBadUsageKeepsSearchMeters(t *testing.T) {
	_, client := newInteractionsServer(t, 200, `{"object":"interaction","model":"m","status":"completed",`+
		`"steps":[{"type":"model_output","content":[{"type":"text","text":"Argentina won."}]}],`+
		`"usage":{"total_input_tokens":-1,"total_output_tokens":2,"grounding_tool_count":[{"type":"google_search","count":2}]}}`)
	result, _, err := interactionsCall(t, client, hello("m", false))
	if err != nil {
		t.Fatal(err)
	}
	u := result.Usage
	if u == nil || u.Requests[llm.MeterWebSearch] != 2 || u.Requests[llm.MeterGroundedPrompt] != 1 {
		t.Fatalf("usage = %+v, want the search meters", u)
	}
	if u.InputTokens != 0 || u.OutputTokens != 0 || u.RequestsComplete {
		t.Fatalf("usage = %+v, want no tokens and incomplete requests", u)
	}
}

// Null fields on interaction.completed keep the values earlier events set:
// the status_update usage, live and in the result, and the created model.
func TestInteractionsNullUsageKeepsLiveUsage(t *testing.T) {
	stream := "data: " + strings.Join([]string{
		`{"event_type":"interaction.created","interaction":{"id":"r1","object":"interaction","model":"m"}}`,
		`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"Hello"}]}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"interaction.status_update","status":"in_progress","usage":{"total_input_tokens":3,"total_output_tokens":2}}`,
		`{"event_type":"interaction.completed","interaction":{"id":"r1","object":"interaction","model":null,"status":"completed","usage":null}}`,
	}, "\n\ndata: ") + "\n\n"
	_, client := newInteractionsServer(t, 200, stream)
	result, deltas, err := interactionsCall(t, client, hello("m", true))
	if err != nil {
		t.Fatal(err)
	}
	var last *llm.Usage
	for _, d := range deltas {
		if d.Kind == llm.DeltaUsage {
			last = d.Usage
		}
	}
	if last == nil || last.OutputTokens != 2 {
		t.Fatalf("last usage delta = %+v, want the status_update usage", last)
	}
	if u := result.Usage; u == nil || u.InputTokens != 3 || u.OutputTokens != 2 {
		t.Fatalf("result usage = %+v, want the status_update usage", u)
	}
	if result.Served.Model != "m" {
		t.Fatalf("served model = %q, want m", result.Served.Model)
	}
}

func TestInteractionsDecodeText(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "text.json")
	result, _, err := interactionsCall(t, client, hello("gemini-3.1-flash-lite", false))
	if err != nil {
		t.Fatal(err)
	}
	parts := result.Message.Content
	if len(parts) != 2 || parts[0].Kind != llm.ContentReasoning || parts[0].Reasoning.Text != "" ||
		result.Message.Text() != "Hello, how are?" {
		t.Fatalf("content = %+v", parts)
	}
	if result.Stop.Kind != llm.StopFinished || result.Served.Model != "gemini-3.1-flash-lite" ||
		result.Message.Source == nil || result.Message.Source.API != gemini.InteractionsAPI {
		t.Fatalf("result = %+v", result)
	}
	if u := result.Usage; u == nil || u.InputTokens != 7 || u.OutputTokens != 5 || !u.RequestsComplete {
		t.Fatalf("usage = %+v", result.Usage)
	}
}

func TestInteractionsStreamToolCall(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "tool-stream.txt")
	input := hello("gemini-3.8-flash", true)
	input.Tools = []tool.Definition{weatherTool}
	result, deltas, err := interactionsCall(t, client, input)
	if err != nil {
		t.Fatal(err)
	}
	parts := result.Message.Content
	if len(parts) != 2 || parts[0].Kind != llm.ContentReasoning || parts[1].ToolCall == nil {
		t.Fatalf("content = %+v", parts)
	}
	call := parts[1].ToolCall
	if call.Name != "get_weather" || string(call.Args) != `{"city":"Paris"}` ||
		call.ID != "call_18257193982644219457" || result.Stop.Kind != llm.StopToolUse {
		t.Fatalf("call = %+v stop = %+v", call, result.Stop)
	}
	sawArgs := false
	for _, d := range deltas {
		if d.Kind == llm.DeltaToolArguments {
			sawArgs = true
			if d.Index != 1 {
				t.Fatalf("argument delta index = %d, want 1", d.Index)
			}
		}
	}
	if !sawArgs {
		t.Fatal("no argument delta")
	}
	if u := result.Usage; u == nil || u.InputTokens != 56 || u.OutputTokens != 52 || u.ReasoningTokens != 36 {
		t.Fatalf("usage = %+v", result.Usage)
	}
}

func TestInteractionsGoogleSearchStepsAndMeters(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "search-tool-call.json")
	result, _, err := interactionsCall(t, client, hello("gemini-3.8-flash", false))
	if err != nil {
		t.Fatal(err)
	}
	parts := result.Message.Content
	if len(parts) != 4 {
		t.Fatalf("content = %+v", parts)
	}
	use, res := parts[0].ProviderToolUse, parts[1].ProviderToolResult
	if use == nil || use.Name != "google_search" || use.Type != "google_search_call" ||
		!strings.Contains(string(use.Input), "winner 2022 FIFA World Cup") {
		t.Fatalf("use = %+v", use)
	}
	if res == nil || res.CallID != use.ID || res.Type != "google_search_result" {
		t.Fatalf("result = %+v", res)
	}
	if parts[3].ToolCall == nil || result.Stop.Kind != llm.StopToolUse {
		t.Fatalf("stop = %+v", result.Stop)
	}
	requests := result.Usage.Requests
	if requests[llm.MeterWebSearch] != 1 || requests[llm.MeterGroundedPrompt] != 1 {
		t.Fatalf("meters = %v", requests)
	}
}

func TestInteractionsCitations(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "search-answer.json")
	result, _, err := interactionsCall(t, client, hello("gemini-3.8-flash", false))
	if err != nil {
		t.Fatal(err)
	}
	text := result.Message.Content[1].Block.Text
	if len(text.Citations) != 1 || text.Citations[0].Title != "wikipedia.org" ||
		!strings.HasPrefix(text.Citations[0].URL, "https://vertexaisearch") {
		t.Fatalf("citations = %+v", text.Citations)
	}
}

func TestInteractionsStreamSearchMatchesLiveDeltas(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "search-stream.txt")
	input := hello("gemini-3.8-flash", true)
	input.Tools = []tool.Definition{gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{}).Definition}
	result, deltas, err := interactionsCall(t, client, input)
	if err != nil {
		t.Fatal(err)
	}
	parts := result.Message.Content
	if len(parts) != 4 || parts[0].ProviderToolUse == nil || parts[1].ProviderToolResult == nil ||
		parts[2].Reasoning == nil || parts[3].Block == nil {
		t.Fatalf("content = %+v", parts)
	}
	streamed := ""
	for _, d := range deltas {
		if d.Kind == llm.DeltaText {
			if d.Index != 3 {
				t.Fatalf("text delta index = %d, want 3", d.Index)
			}
			streamed += d.Text
		}
	}
	if streamed != parts[3].Block.Text.Text || len(parts[3].Block.Text.Citations) == 0 {
		t.Fatalf("streamed %q, final %+v", streamed, parts[3].Block.Text)
	}
	if result.Usage.Requests[llm.MeterWebSearch] != 1 {
		t.Fatalf("meters = %v", result.Usage.Requests)
	}
	// The assembled search call carries the signature from its delta.
	var step map[string]any
	_ = json.Unmarshal(parts[0].Replay.Raw, &step)
	if sig, _ := step["signature"].(string); !strings.HasPrefix(sig, "CAIS6gUB") {
		t.Fatalf("search call step = %v", step)
	}
}

// A model_output step with two blocks beside another model_output step, as
// a complete call and as a stream.
const twoOutputs = `{"id":"r2","object":"interaction","model":"m","status":"completed","steps":[{"type":"thought","signature":"sig-1","summary":[{"type":"text","text":"Plan <a>"}]},{"type":"model_output","content":[{"type":"text","text":"One"},{"type":"text","text":"Two"}]},{"type":"model_output","content":[{"type":"text","text":"Three"}]}],"usage":{"total_input_tokens":3,"total_output_tokens":3}}`

var twoOutputsStream = strings.Join([]string{
	`{"event_type":"interaction.created","interaction":{"id":"r2","object":"interaction","model":"m"}}`,
	`{"event_type":"step.start","index":0,"step":{"type":"thought","signature":""}}`,
	`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"Plan "}}}`,
	`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"<a>"}}}`,
	`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig-1"}}`,
	`{"event_type":"step.stop","index":0}`,
	`{"event_type":"step.start","index":1,"step":{"type":"model_output","content":[{"type":"text","text":"On"}]}}`,
	`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"e"}}`,
	`{"event_type":"step.delta","index":1,"delta":{"type":"image","mime_type":"image/png","data":"cG5n"}}`,
	`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"Two"}}`,
	`{"event_type":"step.stop","index":1}`,
	`{"event_type":"step.start","index":2,"step":{"type":"model_output"}}`,
	`{"event_type":"step.delta","index":2,"delta":{"type":"text","text":"Three"}}`,
	`{"event_type":"step.stop","index":2}`,
	`{"event_type":"interaction.completed","interaction":{"id":"r2","object":"interaction","model":"m","status":"completed","usage":{"total_input_tokens":3,"total_output_tokens":3}}}`,
}, "\n\ndata: ")

func replaySteps(t *testing.T, client llm.Client, result llm.Result) []json.RawMessage {
	t.Helper()
	request, err := client.Prepare(t.Context(), llm.Input{
		Model: "m",
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("hello")),
			result.Message,
			llm.UserMessage(llm.Text("more")),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if changes := request.Snapshot().ContentChanges; len(changes) != 0 {
		t.Fatalf("unedited replay recorded changes: %+v", changes)
	}
	var body struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(request.Body(), &body); err != nil {
		t.Fatal(err)
	}
	return body.Input[1 : len(body.Input)-1]
}

func TestInteractionsReplayKeepsStepBoundaries(t *testing.T) {
	_, client := newInteractionsServer(t, 200, twoOutputs)
	result, _, err := interactionsCall(t, client, hello("m", false))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Message.Content) != 4 {
		t.Fatalf("content = %+v", result.Message.Content)
	}
	var response struct {
		Steps []json.RawMessage `json:"steps"`
	}
	_ = json.Unmarshal([]byte(twoOutputs), &response)
	steps := replaySteps(t, client, result)
	if len(steps) != 3 {
		t.Fatalf("replayed %d steps", len(steps))
	}
	// Steps from a complete call go back as Google's bytes.
	for i := range steps {
		if !bytes.Equal(steps[i], response.Steps[i]) {
			t.Fatalf("step %d = %s, want %s", i, steps[i], response.Steps[i])
		}
	}
}

func TestInteractionsStreamedReplayIsJSONEqual(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "data: "+twoOutputsStream+"\n\n")
	result, deltas, err := interactionsCall(t, client, hello("m", true))
	if err != nil {
		t.Fatal(err)
	}
	parts := result.Message.Content
	if len(parts) != 5 || parts[0].Reasoning.Text != "Plan <a>" ||
		parts[1].Block.Text.Text != "One" || parts[2].Block.Kind != content.KindImage ||
		parts[3].Block.Text.Text != "Two" || parts[4].Block.Text.Text != "Three" {
		t.Fatalf("content = %+v", parts)
	}
	for _, d := range deltas {
		if d.Kind == llm.DeltaText {
			if want := map[string]int{"On": 1, "e": 1, "Two": 3, "Three": 4}[d.Text]; d.Index != want {
				t.Fatalf("delta %q index = %d, want %d", d.Text, d.Index, want)
			}
		}
	}
	want := []string{
		`{"type":"thought","signature":"sig-1","summary":[{"type":"text","text":"Plan <a>"}]}`,
		`{"type":"model_output","content":[{"type":"text","text":"One"},{"type":"image","mime_type":"image/png","data":"cG5n"},{"type":"text","text":"Two"}]}`,
		`{"type":"model_output","content":[{"type":"text","text":"Three"}]}`,
	}
	steps := replaySteps(t, client, result)
	if len(steps) != len(want) {
		t.Fatalf("replayed %d steps", len(steps))
	}
	for i := range steps {
		var got, expected any
		_ = json.Unmarshal(steps[i], &got)
		_ = json.Unmarshal([]byte(want[i]), &expected)
		if !reflect.DeepEqual(got, expected) {
			t.Fatalf("step %d = %s, want %s", i, steps[i], want[i])
		}
	}
	if !strings.Contains(string(steps[0]), "Plan <a>") {
		t.Fatalf("replayed step escaped HTML: %s", steps[0])
	}
}

func TestInteractionsEditedTextDropsReplay(t *testing.T) {
	_, client := newInteractionsServer(t, 200, twoOutputs)
	result, _, err := interactionsCall(t, client, hello("m", false))
	if err != nil {
		t.Fatal(err)
	}
	message := result.Message.Clone()
	edited := content.TextBlock("Uno")
	message.Content[1].Block = &edited
	request, err := client.Prepare(t.Context(), llm.Input{
		Model:    "m",
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello")), message, llm.UserMessage(llm.Text("more"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Input []json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal(request.Body(), &body)
	if got := string(body.Input[2]); got != `{"content":[{"text":"Uno","type":"text"},{"type":"text","text":"Two"}],"type":"model_output"}` {
		t.Fatalf("edited step = %s", got)
	}

}

// A session with a tool call from gemini.New continues on Interactions: the
// reasoning is omitted and the unsigned call carries Google's skip value,
// which the live check showed Interactions requires.
func TestInteractionsForeignHistory(t *testing.T) {
	server, client := newInteractionsServer(t, 200, "foreign-call-answer.json")
	source := llm.Message{Role: llm.RoleAssistant}
	generate := func(kind, raw string) *llm.Opaque {
		return &llm.Opaque{
			Version: 1,
			Origin:  content.Origin{Provider: "google", API: gemini.API, Model: "gemini-3.8-flash", Scope: "s"},
			Type:    kind,
			Unit:    llm.OpaqueUnitContentBlock,
			Raw:     json.RawMessage(raw),
		}
	}
	source.Content = []llm.Content{
		{Kind: llm.ContentReasoning, Reasoning: &llm.Reasoning{Text: "think"}, Replay: generate("thinking", `{"text":"think","thought":true,"thoughtSignature":"c2ln"}`)},
		{Kind: llm.ContentBlock, Block: new(content.TextBlock("Let me check.")), Replay: generate("text", `{"text":"Let me check."}`)},
		{Kind: llm.ContentToolCall, ToolCall: &tool.Call{ID: "call_abc", Name: "get_weather", Args: json.RawMessage(`{"city":"Paris"}`)}, Replay: generate("function_call", `{"functionCall":{"id":"call_abc","name":"get_weather","args":{"city":"Paris"}},"thoughtSignature":"c2ln"}`)},
	}
	input := llm.Input{
		Model:         "gemini-3.8-flash",
		Tools:         []tool.Definition{weatherTool},
		ContentPolicy: llm.ContentPolicy{UnreplayableReasoning: llm.ReasoningOmit, ForeignProviderToolActivity: llm.ProviderToolOmit},
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("What is the weather in Paris? Use the tool.")),
			source,
			llm.UserMessage(llm.Content{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResult{CallID: "call_abc", Output: tool.TextOutput(`{"temp_c":18,"sky":"sunny"}`)}}),
		},
	}
	result, _, err := interactionsCall(t, client, input)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Message.Text(), "sunny") {
		t.Fatalf("answer = %q", result.Message.Text())
	}
	var body struct {
		Input []json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal(server.body, &body)
	want := []string{
		`{"content":[{"text":"What is the weather in Paris? Use the tool.","type":"text"}],"type":"user_input"}`,
		`{"content":[{"text":"Let me check.","type":"text"}],"type":"model_output"}`,
		`{"arguments":{"city":"Paris"},"id":"call_abc","name":"get_weather","signature":"skip_thought_signature_validator","type":"function_call"}`,
		`{"call_id":"call_abc","name":"get_weather","result":[{"text":"{\"temp_c\":18,\"sky\":\"sunny\"}","type":"text"}],"type":"function_result"}`,
	}
	if len(body.Input) != len(want) {
		t.Fatalf("input = %s", server.body)
	}
	for i := range want {
		if string(body.Input[i]) != want[i] {
			t.Fatalf("step %d = %s\nwant %s", i, body.Input[i], want[i])
		}
	}
}

const textAndCall = `{"object":"interaction","model":"gemini-3.8-flash","status":"requires_action","steps":[{"type":"thought","signature":"sig-1","summary":[{"type":"text","text":"Check the weather."}]},{"type":"model_output","content":[{"type":"text","text":"Let me check."}]},{"type":"function_call","id":"call_abc","name":"get_weather","arguments":{"city":"Paris"},"signature":"sig-2"}],"usage":{"total_input_tokens":3,"total_output_tokens":3}}`

// A session leaves Interactions in the middle of a tool loop. gemini.New and
// OpenAI Responses both accept the text and the open tool call; gemini.New
// sends the call with Google's skip value, which Gemini 3 requires.
func TestInteractionsHandoffToOtherClients(t *testing.T) {
	_, source := newInteractionsServer(t, 200, textAndCall)
	input := hello("gemini-3.8-flash", false)
	input.Tools = []tool.Definition{weatherTool}
	result, _, err := interactionsCall(t, source, input)
	if err != nil {
		t.Fatal(err)
	}
	next := llm.Input{
		Model:         "gemini-3.8-flash",
		Tools:         []tool.Definition{weatherTool},
		ContentPolicy: llm.ContentPolicy{UnreplayableReasoning: llm.ReasoningOmit, ForeignProviderToolActivity: llm.ProviderToolOmit},
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("hello")),
			result.Message,
			llm.UserMessage(llm.Content{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResult{CallID: "call_abc", Output: tool.TextOutput("sunny")}}),
		},
	}

	var sent []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Sunny."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`)
	}))
	t.Cleanup(server.Close)
	generate, err := gemini.New(gemini.Config{
		Provider: "google",
		APIKey:   "test",
		Endpoint: server.URL + "/v1beta/models/{model}:generateContent",
	})
	if err != nil {
		t.Fatal(err)
	}
	answer, _, err := interactionsCall(t, generate, next)
	if err != nil {
		t.Fatal(err)
	}
	if answer.Message.Text() != "Sunny." {
		t.Fatalf("answer = %q", answer.Message.Text())
	}
	var body struct {
		Contents []struct {
			Parts []json.RawMessage `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(sent, &body); err != nil || len(body.Contents) != 3 {
		t.Fatalf("body = %s", sent)
	}
	want := []string{
		`{"text":"Let me check."}`,
		`{"functionCall":{"args":{"city":"Paris"},"id":"call_abc","name":"get_weather"},"thoughtSignature":"skip_thought_signature_validator"}`,
	}
	model := body.Contents[1].Parts
	if len(model) != len(want) {
		t.Fatalf("model parts = %s", sent)
	}
	for i := range want {
		if string(model[i]) != want[i] {
			t.Fatalf("model part %d = %s\nwant %s", i, model[i], want[i])
		}
	}
	if !strings.Contains(string(body.Contents[2].Parts[0]), `"functionResponse"`) {
		t.Fatalf("tool result = %s", body.Contents[2].Parts[0])
	}

	other, err := responses.New(responses.Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	next.Model = "gpt-5.5"
	request, err := other.Prepare(t.Context(), next)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`"Let me check."`, `"type":"function_call"`, `"type":"function_call_output"`, `"call_id":"call_abc"`} {
		if !strings.Contains(string(request.Body()), part) {
			t.Fatalf("Responses body lacks %s: %s", part, request.Body())
		}
	}
	if strings.Contains(string(request.Body()), "sig-") {
		t.Fatalf("Responses body carries a Gemini signature: %s", request.Body())
	}
}

const unknownSteps = `{"object":"interaction","model":"gemini-4-hydrogen","status":"completed","steps":[{"type":"future_tool_call","id":"ts1","arguments":{"q":"x"},"signature":"s1"},{"type":"future_tool_result","call_id":"ts1","result":[{"type":"text","text":"y"}],"signature":"s2"},{"type":"weird_step","payload":1},{"type":"model_output","content":[{"type":"text","text":"ok"}]}],"usage":{"total_input_tokens":3,"total_output_tokens":1}}`

func TestInteractionsUnknownSteps(t *testing.T) {
	_, client := newInteractionsServer(t, 200, unknownSteps)
	result, _, err := interactionsCall(t, client, hello("gemini-4-hydrogen", false))
	if err != nil {
		t.Fatal(err)
	}
	parts := result.Message.Content
	use, res := parts[0].ProviderToolUse, parts[1].ProviderToolResult
	if use == nil || use.Name != "future_tool" || use.Type != "future_tool_call" ||
		res == nil || res.CallID != "ts1" || parts[2].Kind != llm.ContentOpaque ||
		parts[2].Opaque.Type != "weird_step" {
		t.Fatalf("content = %+v", parts)
	}
	if result.Usage.Requests[llm.UnrecognizedMeter("future_tool_call")] != 1 {
		t.Fatalf("meters = %v", result.Usage.Requests)
	}
	history := []llm.Message{llm.UserMessage(llm.Text("hello")), result.Message, llm.UserMessage(llm.Text("more"))}
	request, err := client.Prepare(t.Context(), llm.Input{Model: "gemini-4-hydrogen", Messages: history})
	if err != nil {
		t.Fatal(err)
	}
	var response, body struct {
		Steps []json.RawMessage `json:"steps"`
		Input []json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal([]byte(unknownSteps), &response)
	_ = json.Unmarshal(request.Body(), &body)
	for i := range response.Steps {
		if !bytes.Equal(body.Input[i+1], response.Steps[i]) {
			t.Fatalf("step %d = %s", i, body.Input[i+1])
		}
	}
	// Another provider omits the tool activity but refuses the unknown step,
	// naming it.
	other, err := responses.New(responses.Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = other.Prepare(t.Context(), llm.Input{
		Model:         "gpt-5.5",
		ContentPolicy: llm.ContentPolicy{UnreplayableReasoning: llm.ReasoningOmit, ForeignProviderToolActivity: llm.ProviderToolOmit},
		Messages:      history,
	})
	if err == nil || !strings.Contains(err.Error(), "weird_step") {
		t.Fatalf("handoff error = %v", err)
	}
}

func TestInteractionsErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		category llm.ErrorCategory
		reason   llm.ErrorReason
	}{
		{"context", 400, `{"error":{"code":"invalid_request","message":"The input token count (2000000) exceeds the maximum number of tokens allowed (1048576)."}}`, llm.ErrorInvalidRequest, llm.ReasonContextWindowExceeded},
		{"signature", 400, "error-missing-signature.json", llm.ErrorInvalidRequest, ""},
		{"rate", 429, `{"error":{"code":"rate_limit_exceeded","message":"slow down"}}`, llm.ErrorRateLimited, ""},
		{"precondition", 400, `{"error":{"code":"failed_precondition","message":"The input token count (2000000) exceeds the maximum number of tokens allowed (1048576)."}}`, llm.ErrorInvalidRequest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client := newInteractionsServer(t, tc.status, tc.body)
			result, _, err := interactionsCall(t, client, hello("m", false))
			e, ok := errors.AsType[*llm.Error](err)
			if !ok || e.Category != tc.category || e.Reason != tc.reason {
				t.Fatalf("error = %#v", err)
			}
			if result.Stop.Kind != llm.StopIncomplete {
				t.Fatalf("stop = %+v", result.Stop)
			}
		})
	}
}

func TestInteractionsStatuses(t *testing.T) {
	for _, tc := range []struct {
		body string
		stop llm.StopKind
		raw  string
		fail bool
	}{
		{`{"status":"incomplete","steps":[]}`, llm.StopOutputLimit, "incomplete", false},
		{`{"status":"requires_continuation","steps":[]}`, llm.StopOutputLimit, "requires_continuation", false},
		{`{"status":"cancelled","steps":[]}`, llm.StopOther, "cancelled", false},
		{`{"status":"failed","errors":[{"code":"safety","message":"blocked"}]}`, llm.StopRefusal, "safety", false},
		{`{"status":"failed","errors":[{"code":"api_error","message":"boom"}]}`, llm.StopIncomplete, "", true},
	} {
		_, client := newInteractionsServer(t, 200, tc.body)
		result, _, err := interactionsCall(t, client, hello("m", false))
		if (err != nil) != tc.fail || result.Stop.Kind != tc.stop || (!tc.fail && result.Stop.Raw != tc.raw) {
			t.Fatalf("%s: stop = %+v err = %v", tc.body, result.Stop, err)
		}
	}
}

func TestInteractionsCutStreamKeepsPartialMessage(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "cut-stream.txt")
	result, _, err := interactionsCall(t, client, hello("gemini-3.8-flash", true))
	if err == nil {
		t.Fatal("cut stream succeeded")
	}
	if result.Stop.Kind != llm.StopIncomplete || len(result.Message.Content) != 2 ||
		result.Message.Content[1].ToolCall == nil {
		t.Fatalf("result = %+v", result)
	}
}

func TestInteractionsRefusesUnsupportedInput(t *testing.T) {
	client, _ := gemini.NewInteractions(gemini.InteractionsConfig{APIKey: "test"})
	parallel := false
	input := hello("gemini-3.8-flash", false)
	input.Settings.ParallelTools = &parallel
	if _, err := client.Prepare(t.Context(), input); err == nil {
		t.Fatal("parallel tools were accepted")
	}
	if _, err := gemini.NewInteractions(gemini.InteractionsConfig{Endpoint: "https://proxy.example/v1beta/interactions"}); err == nil {
		t.Fatal("custom endpoint without a provider was accepted")
	}
}

// The url_context, code_execution, and file_search steps and the file and
// place citations follow the shapes in Google's Interactions API reference
// (UrlContextCallStep, UrlContextResultStep, CodeExecutionCallStep,
// CodeExecutionResultStep, FileSearchCallStep, FileSearchResultStep,
// FileCitation, PlaceCitation; read 2026-12-02), not a recorded call. Google
// documents no file_search_result fields beyond call_id and signature.
func TestInteractionsGoogleToolResultsAndMeters(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "google-tools.json")
	result, _, err := interactionsCall(t, client, hello("gemini-3.8-flash", false))
	if err != nil {
		t.Fatal(err)
	}
	parts := result.Message.Content
	if len(parts) != 7 || result.Stop.Kind != llm.StopFinished {
		t.Fatalf("stop = %+v content = %+v", result.Stop, parts)
	}
	for i, want := range []struct{ name, id string }{
		{"url_context", "url_call_10219"},
		{"code_execution", "code_call_71021"},
		{"file_search", "file_call_1"},
	} {
		use, res := parts[2*i].ProviderToolUse, parts[2*i+1].ProviderToolResult
		if use == nil || use.Name != want.name || use.ID != want.id || use.Type != want.name+"_call" {
			t.Fatalf("use %d = %+v", i, use)
		}
		if res == nil || res.CallID != want.id || res.Type != want.name+"_result" || parts[2*i+1].Replay == nil {
			t.Fatalf("result %d = %+v", i, res)
		}
	}
	if !strings.Contains(string(parts[0].ProviderToolUse.Input), "https://www.example.org") {
		t.Fatalf("url_context input = %s", parts[0].ProviderToolUse.Input)
	}
	if out := parts[3].ProviderToolResult.Output; len(out) != 1 || out[0].Text.Text != "55\n" {
		t.Fatalf("code result output = %+v", out)
	}
	want := map[string]int{llm.MeterURLContext: 2, llm.MeterCodeExecution: 1, llm.MeterFileSearch: 1}
	if got := result.Usage.Requests; !maps.Equal(got, want) {
		t.Fatalf("meters = %v, want %v", got, want)
	}
	if u := result.Usage; u.InputTokens != 50 || u.ToolUseInputTokens != 30 {
		t.Fatalf("usage = %+v", u)
	}
}

func TestInteractionsFileAndPlaceCitations(t *testing.T) {
	_, client := newInteractionsServer(t, 200, "google-tools.json")
	result, _, err := interactionsCall(t, client, hello("gemini-3.8-flash", false))
	if err != nil {
		t.Fatal(err)
	}
	text := result.Message.Content[6].Block.Text
	if len(text.Citations) != 2 {
		t.Fatalf("citations = %+v", text.Citations)
	}
	file, place := text.Citations[0], text.Citations[1]
	if file.URL != "fileSearchStores/a/documents/manual" || file.Title != "manual.pdf" ||
		!strings.Contains(string(file.Raw), `"page_number":3`) {
		t.Fatalf("file citation = %+v", file)
	}
	if place.URL != "https://maps.google.com/?cid=123" || place.Title != "Corner Cafe" ||
		!strings.Contains(string(place.Raw), `"place_id":"places/ChIJ123"`) {
		t.Fatalf("place citation = %+v", place)
	}
}

// Quota exhaustion is a rate limit that keeps Google's code, and a media
// message counts as media only when the request carried media.
func TestInteractionsQuotaAndMediaErrors(t *testing.T) {
	withImage := hello("m", false)
	withImage.Messages = []llm.Message{llm.UserMessage(
		llm.Text("describe"),
		llm.Block(content.ImageBlock(content.Source{MIMEType: "image/png", Data: []byte("png")})),
	)}
	media := `{"error":{"code":"invalid_request","message":"Unable to process input image. Please retry or report in https://developers.generativeai.google/guide/troubleshooting"}}`
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		input    llm.Input
		category llm.ErrorCategory
		reason   llm.ErrorReason
		code     string
	}{
		{"quota", 429, `{"error":{"code":"quota_exceeded","message":"You exceeded your current quota, please check your plan and billing details."}}`, hello("m", false), llm.ErrorRateLimited, "", "quota_exceeded"},
		{"media", 400, media, withImage, llm.ErrorInvalidRequest, llm.ReasonMediaRejected, "invalid_request"},
		{"media message without media", 400, media, hello("m", false), llm.ErrorInvalidRequest, "", "invalid_request"},
		{"payload too large", 413, `{"error":{"code":"invalid_request","message":"Request payload size exceeds the limit: 20971520 bytes."}}`, withImage, llm.ErrorInvalidRequest, llm.ReasonMediaRejected, "invalid_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, client := newInteractionsServer(t, tc.status, tc.body)
			_, _, err := interactionsCall(t, client, tc.input)
			e, ok := errors.AsType[*llm.Error](err)
			if !ok || e.Category != tc.category || e.Reason != tc.reason || e.Code != tc.code {
				t.Fatalf("error = %#v", err)
			}
		})
	}
}

// A completed event without a status still ends the interaction as
// completed.
func TestInteractionsStreamCompletedWithoutStatus(t *testing.T) {
	stream := "data: " + `{"event_type":"interaction.created","interaction":{"object":"interaction","model":"m","status":"in_progress"}}` + "\n\n" +
		"data: " + `{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"Hi"}]}}` + "\n\n" +
		"data: " + `{"event_type":"step.stop","index":0}` + "\n\n" +
		"data: " + `{"event_type":"interaction.completed","interaction":{"object":"interaction","usage":{"total_input_tokens":3,"total_output_tokens":1,"total_tokens":4}}}` + "\n\n"
	_, client := newInteractionsServer(t, 200, stream)
	result, _, err := interactionsCall(t, client, hello("m", true))
	if err != nil {
		t.Fatal(err)
	}
	if result.Stop.Kind != llm.StopFinished || result.Message.Text() != "Hi" ||
		result.Usage == nil || !result.Usage.RequestsComplete {
		t.Fatalf("result = %+v", result)
	}
}

func TestInteractionsMultimodalFunctionResultAndVideo(t *testing.T) {
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := client.Prepare(t.Context(), llm.Input{
		Model: "gemini-helium",
		Tools: []tool.Definition{{
			Name:   "load_media",
			Schema: json.RawMessage(`{"type":"object"}`),
		}},
		Messages: []llm.Message{
			llm.UserMessage(
				llm.Block(content.VideoBlock(content.Source{URL: "https://www.youtube.com/watch?v=9hE5-98ZeCg"})),
				llm.Block(content.DocumentBlock(content.Source{Data: []byte("PK\x03\x04xlsx")}, "budget.xlsx")),
				llm.Text("Analyze these."),
			),
			llm.AssistantMessage(llm.Content{
				Kind:     llm.ContentToolCall,
				ToolCall: &tool.Call{ID: "call_1", Name: "load_media", Args: json.RawMessage(`{}`)},
			}),
			llm.UserMessage(llm.Content{
				Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResult{
					CallID: "call_1",
					Output: tool.Output{Content: []content.Block{
						content.TextBlock("here are the files"),
						content.ImageBlock(content.Source{Data: []byte("\x89PNG\r\n\x1a\n")}),
						content.DocumentBlock(content.Source{Data: []byte("PK\x03\x04docx")}, "memo.docx"),
						content.VideoBlock(content.Source{Data: []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm'}}),
					}},
				},
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(req.Body(), &body); err != nil {
		t.Fatal(err)
	}
	userContent := body.Input[0]["content"].([]any)
	yt := userContent[0].(map[string]any)
	if yt["type"] != "video" || yt["uri"] != "https://www.youtube.com/watch?v=9hE5-98ZeCg" {
		t.Fatalf("youtube block = %v", yt)
	}
	xlsx := userContent[1].(map[string]any)
	if xlsx["type"] != "document" || xlsx["mime_type"] != "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet" {
		t.Fatalf("xlsx block = %v", xlsx)
	}
	fr := body.Input[2]
	if fr["type"] != "function_result" || fr["call_id"] != "call_1" {
		t.Fatalf("function_result = %v", fr)
	}
	results := fr["result"].([]any)
	if len(results) != 4 {
		t.Fatalf("function_result items = %v", results)
	}
	if results[1].(map[string]any)["type"] != "image" || results[1].(map[string]any)["mime_type"] != "image/png" {
		t.Fatalf("image result = %v", results[1])
	}
	if results[2].(map[string]any)["type"] != "document" || results[2].(map[string]any)["mime_type"] != "application/vnd.openxmlformats-officedocument.wordprocessingml.document" {
		t.Fatalf("docx result = %v", results[2])
	}
	if results[3].(map[string]any)["type"] != "video" || results[3].(map[string]any)["mime_type"] != "video/mp4" {
		t.Fatalf("video result = %v", results[3])
	}
}
