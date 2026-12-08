package gemini_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/catalog"
	"github.com/deepnoodle-ai/dashi/internal/providertest"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

// These are the cross-provider contract cases for the Interactions client,
// beside the generateContent cases in contract_test.go.

func newInteractionsClient(t *testing.T, config gemini.InteractionsConfig) *gemini.InteractionsClient {
	t.Helper()
	client, err := gemini.NewInteractions(config)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestInteractionsReminders(t *testing.T) {
	client := newInteractionsClient(t, gemini.InteractionsConfig{APIKey: "test"})
	providertest.ReminderRendered(t, client, llm.RoleUser)
	providertest.ReminderEscaped(t, client)
	providertest.ForgedTagInToolResult(t, client)
}

func TestInteractionsFinalFactsAgreeAcrossTransports(t *testing.T) {
	const complete = `{"id":"r1","object":"interaction","model":"served","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"Hello"}]}],"usage":{"total_input_tokens":3,"total_output_tokens":2,"total_tokens":5}}`
	providertest.FinalFactsAgree(t, providertest.TransportFixture{
		Complete: complete,
		Stream: providertest.Events(
			`{"event_type":"interaction.created","interaction":{"id":"r1","object":"interaction","model":"served","status":"in_progress"}}`,
			`{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Hel"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"lo"}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"r1","object":"interaction","model":"served","status":"completed","usage":{"total_input_tokens":3,"total_output_tokens":2,"total_tokens":5}}}`,
			`[DONE]`,
		),
		New: func(url string) llm.Client {
			return newInteractionsClient(t, gemini.InteractionsConfig{
				Provider: "google",
				APIKey:   "test",
				Endpoint: url + "/v1beta/interactions",
			})
		},
	})
}

func TestInteractionsCatalog(t *testing.T) {
	client := newInteractionsClient(t, gemini.InteractionsConfig{APIKey: "k"})
	model, _ := catalog.Default("google")
	providertest.CatalogDefaults(t, client, model)
	providertest.CatalogModelsPrepare(t, "google", client)
	// Both APIs price a model the same.
	interactions, _ := client.ModelInfo("gemini-3.8-flash")
	generate, _ := newGenerateClient(t).ModelInfo("gemini-3.8-flash")
	if interactions.Pricing == nil || generate.Pricing == nil ||
		interactions.Pricing.Base != generate.Pricing.Base {
		t.Fatalf("pricing differs: %+v vs %+v", interactions.Pricing, generate.Pricing)
	}
	custom := newInteractionsClient(t, gemini.InteractionsConfig{
		Provider: "proxy",
		Endpoint: "https://proxy.example/v1beta/interactions",
	})
	if _, ok := custom.ModelInfo("gemini-3.8-flash"); ok {
		t.Fatal("catalog facts applied to a custom endpoint")
	}
}

func newGenerateClient(t *testing.T) *gemini.Client {
	t.Helper()
	client, err := gemini.New(gemini.Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestInteractionsMissingKeyFailsAtSend(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	client := newInteractionsClient(t, gemini.InteractionsConfig{})
	request, err := client.Prepare(t.Context(), hello("gemini-3.8-flash", false))
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.Send(t.Context(), llm.Call{Request: request})
	e, ok := errors.AsType[*llm.Error](err)
	if !errors.Is(err, llm.ErrNoAPIKey) || !ok || e.SendStatus != llm.SendStatusNotSent ||
		result.Stop.Kind != "" {
		t.Fatalf("Send error = %v, stop = %q", err, result.Stop.Kind)
	}
}

func TestInteractionsKeyStaysWithGoogle(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "gemini-secret")
	t.Setenv("GOOGLE_API_KEY", "")
	var sent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = r.Header.Get("X-Goog-Api-Key")
		_, _ = w.Write(readFixture(t, "text.json"))
	}))
	defer server.Close()
	proxy := newInteractionsClient(t, gemini.InteractionsConfig{
		Provider: "proxy",
		Endpoint: server.URL + "/v1beta/interactions",
	})
	if _, _, err := interactionsCall(t, proxy, hello("m", false)); err != nil {
		t.Fatal(err)
	}
	if sent != "" {
		t.Fatalf("a non-Google destination sent key %q", sent)
	}
	google := newInteractionsClient(t, gemini.InteractionsConfig{
		Provider: "google",
		Endpoint: server.URL + "/v1beta/interactions",
	})
	if _, _, err := interactionsCall(t, google, hello("m", false)); err != nil {
		t.Fatal(err)
	}
	if sent != "gemini-secret" {
		t.Fatalf("the Google destination sent key %q", sent)
	}
}

func TestInteractionsRemapsToolIDAndSendsFrozenBody(t *testing.T) {
	server, client := newInteractionsServer(t, 200, "text.json")
	input := llm.Input{
		Model: "m",
		Tools: []tool.Definition{weatherTool},
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("weather?")),
			llm.AssistantMessage(llm.Content{
				Kind:     llm.ContentToolCall,
				ToolCall: &tool.Call{ID: "call / 東京", Name: "get_weather", Args: json.RawMessage(`{"city":"Tokyo"}`)},
			}),
			llm.UserMessage(llm.Content{
				Kind:       llm.ContentToolResult,
				ToolResult: &llm.ToolResult{CallID: "call / 東京", Output: tool.TextOutput("sunny")},
			}),
		},
	}
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	changes := request.Snapshot().ContentChanges
	if len(changes) != 2 || changes[0].Action != llm.ContentChangeRemapToolID {
		t.Fatalf("changes = %+v", changes)
	}
	if strings.Contains(string(request.Body()), "東京") {
		t.Fatalf("unportable ID was sent: %s", request.Body())
	}
	if _, err := client.Send(t.Context(), llm.Call{Request: request}); err != nil {
		t.Fatal(err)
	}
	if string(server.body) != string(request.Body()) {
		t.Fatal("Send did not dispatch the frozen body")
	}
}

func TestInteractionsTimeouts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer server.Close()
	client := newInteractionsClient(t, gemini.InteractionsConfig{
		Provider: "google",
		APIKey:   "test",
		Endpoint: server.URL + "/v1beta/interactions",
		Timeouts: llm.HTTPTimeouts{ResponseStart: 50 * time.Millisecond},
		Retries:  llm.HTTPRetries{InitialDelay: time.Millisecond, MaxDelay: time.Millisecond},
	})
	result, _, err := interactionsCall(t, client, hello("m", false))
	e, ok := errors.AsType[*llm.Error](err)
	if !ok || e.Reason != llm.ReasonResponseStartTimeout || result.Stop.Kind != llm.StopIncomplete {
		t.Fatalf("error = %v, stop = %q", err, result.Stop.Kind)
	}
}

// The Interactions client resends a transient failure once per failure.
func TestInteractionsResendsTransientFailure(t *testing.T) {
	const complete = `{"id":"r1","object":"interaction","model":"served","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"Hello"}]}]}`
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Write([]byte(complete))
	}))
	defer server.Close()
	client := newInteractionsClient(t, gemini.InteractionsConfig{
		Provider: "google",
		APIKey:   "test",
		Endpoint: server.URL + "/v1beta/interactions",
		Retries:  llm.HTTPRetries{InitialDelay: time.Millisecond, MaxDelay: time.Millisecond},
	})
	result, _, err := interactionsCall(t, client, hello("m", false))
	if err != nil || result.Message.Text() != "Hello" || requests.Load() != 2 {
		t.Fatalf("text=%q err=%v requests=%d, want 2", result.Message.Text(), err, requests.Load())
	}
}

func TestInteractionsSharedProviderTools(t *testing.T) {
	client := newInteractionsClient(t, gemini.InteractionsConfig{APIKey: "test"})
	fileSearch, err := gemini.NewFileSearchTool(gemini.FileSearchToolOptions{
		StoreNames: []string{"fileSearchStores/a"},
		TopK:       3,
	})
	if err != nil {
		t.Fatal(err)
	}
	input := hello("gemini-3.8-flash", false)
	input.Tools = []tool.Definition{
		gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{}).Definition,
		gemini.NewURLContextTool(gemini.URLContextToolOptions{}).Definition,
		gemini.NewCodeExecutionTool(gemini.CodeExecutionToolOptions{}).Definition,
		fileSearch.Definition,
	}
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Tools json.RawMessage `json:"tools"`
	}
	_ = json.Unmarshal(request.Body(), &body)
	want := `[{"type":"google_search"},{"type":"url_context"},{"type":"code_execution"},{"file_search_store_names":["fileSearchStores/a"],"top_k":3,"type":"file_search"}]`
	if string(body.Tools) != want {
		t.Fatalf("tools = %s", body.Tools)
	}
	// An Interactions-only tool is refused by generateContent.
	only := tool.Definition{
		Name: "google_search",
		Kind: tool.KindProviderTool,
		ProviderTool: &tool.ProviderToolSpec{
			Provider: "google", API: gemini.InteractionsAPI, Type: "googleSearch",
		},
	}
	generate := newGenerateClient(t)
	input.Tools = []tool.Definition{only}
	if _, err := generate.Prepare(t.Context(), input); err == nil {
		t.Fatal("generateContent accepted an Interactions-only tool")
	}
	if _, err := client.Prepare(t.Context(), input); err != nil {
		t.Fatalf("Interactions refused its own tool: %v", err)
	}
}

// A Google Search answer carries citations. The session moves to Anthropic
// and to OpenAI with the text kept and the citations dropped, each drop
// recorded, and replays to Interactions itself unchanged.
func TestInteractionsCitedTextHandsOff(t *testing.T) {
	_, source := newInteractionsServer(t, 200, "search-answer.json")
	result, _, err := interactionsCall(t, source, hello("gemini-3.8-flash", false))
	if err != nil {
		t.Fatal(err)
	}
	answer := result.Message.Content[1]
	if len(answer.Block.Text.Citations) == 0 {
		t.Fatal("fixture answer has no citations")
	}
	input := func(model string) llm.Input {
		return llm.Input{
			Model: model,
			ContentPolicy: llm.ContentPolicy{
				UnreplayableReasoning:       llm.ReasoningOmit,
				ForeignProviderToolActivity: llm.ProviderToolOmit,
				UnreplayableCitations:       llm.CitationOmit,
			},
			Messages: []llm.Message{
				llm.UserMessage(llm.Text("hello")),
				result.Message,
				llm.UserMessage(llm.Text("And the weather tomorrow?")),
			},
		}
	}
	anthropic, err := messages.New(messages.Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	openai, err := responses.New(responses.Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		client llm.Client
		model  string
	}{
		{"anthropic", anthropic, "claude-haiku-5-5"},
		{"openai", openai, "gpt-5.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := tc.client.Prepare(t.Context(), input(tc.model))
			if err != nil {
				t.Fatal(err)
			}
			body := string(request.Body())
			if !strings.Contains(body, "Buenos Aires") {
				t.Fatalf("body lost the answer text: %s", body)
			}
			for _, leak := range []string{"vertexaisearch", "url_citation", "annotations\":[{"} {
				if strings.Contains(body, leak) {
					t.Fatalf("body carries a Gemini citation (%s): %s", leak, body)
				}
			}
			omitted := false
			for _, change := range request.Snapshot().ContentChanges {
				if change.Action == llm.ContentChangeOmitCitations {
					omitted = change.MessageIndex == 1 && change.ContentIndex == 1
				}
			}
			if !omitted {
				t.Fatalf("citation omission not recorded: %+v", request.Snapshot().ContentChanges)
			}
		})
	}

	t.Run("same client and model", func(t *testing.T) {
		request, err := source.Prepare(t.Context(), input("gemini-3.8-flash"))
		if err != nil {
			t.Fatal(err)
		}
		if changes := request.Snapshot().ContentChanges; len(changes) != 0 {
			t.Fatalf("same-destination replay changed content: %+v", changes)
		}
		var response, body struct {
			Steps []json.RawMessage `json:"steps"`
			Input []json.RawMessage `json:"input"`
		}
		_ = json.Unmarshal(readFixture(t, "search-answer.json"), &response)
		_ = json.Unmarshal(request.Body(), &body)
		for i := range response.Steps {
			if !sameJSON(body.Input[i+1], response.Steps[i]) {
				t.Fatalf("step %d = %s\nwant %s", i, body.Input[i+1], response.Steps[i])
			}
		}
	})
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
