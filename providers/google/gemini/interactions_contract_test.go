package gemini_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/catalog"
	"github.com/deepnoodle-ai/dashi/internal/providertest"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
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
	})
	result, _, err := interactionsCall(t, client, hello("m", false))
	e, ok := errors.AsType[*llm.Error](err)
	if !ok || e.Reason != llm.ReasonResponseStartTimeout || result.Stop.Kind != llm.StopIncomplete {
		t.Fatalf("error = %v, stop = %q", err, result.Stop.Kind)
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
