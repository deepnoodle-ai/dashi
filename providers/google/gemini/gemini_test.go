package gemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// fastRetries keeps resends, with waits short enough for tests.
var fastRetries = llm.HTTPRetries{
	InitialDelay: time.Millisecond,
	MaxDelay:     time.Millisecond,
}

func newTestClient(t *testing.T, server *httptest.Server) *Client {
	t.Helper()
	client, err := New(Config{
		Provider:         "google",
		APIKey:           "test",
		Endpoint:         server.URL + "/v1beta/models/{model}:generateContent",
		CapabilityPolicy: llm.CapabilityAdjust,
		Retries:          fastRetries,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func sampleInput(stream bool) llm.Input {
	return llm.Input{
		Model:    "gemini-test",
		Stream:   stream,
		System:   "Be concise.",
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
		Tools: []tool.Definition{
			{Name: "search", Schema: json.RawMessage(`{"type":"object"}`)},
		},
	}
}

func TestClientFunctionCallingUsesV1Beta(t *testing.T) {
	stable, err := New(Config{
		Provider:         "google",
		APIKey:           "test",
		Endpoint:         strings.Replace(DefaultEndpoint, "/v1beta/", "/v1/", 1),
		CapabilityPolicy: llm.CapabilityAdjust,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stable.Prepare(
		t.Context(),
		sampleInput(false),
	); err == nil ||
		!strings.Contains(err.Error(), "v1beta") {
		t.Fatalf(
			"v1 client function calling was not rejected before dispatch: %v",
			err,
		)
	}
	history := geminiToolHistory("call-1")
	history.Tools = nil
	if _, err := stable.Prepare(t.Context(), history); err == nil ||
		!strings.Contains(err.Error(), "v1beta") {
		t.Fatalf(
			"v1 client function history was not rejected before dispatch: %v",
			err,
		)
	}
	client, err := New(Config{
		APIKey:           "test",
		CapabilityPolicy: llm.CapabilityAdjust,
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := client.Prepare(t.Context(), sampleInput(false))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(client.endpoint("gemini-test"), "/v1beta/") ||
		!bytes.Contains(request.Body(), []byte(`"parametersJsonSchema"`)) {
		t.Fatalf("v1beta request lost JSON Schema: %s", request.Body())
	}
}

func TestPrepareSendAndReplaySignedParts(t *testing.T) {
	var attempts atomic.Int32
	var sent []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.URL.Path != "/v1beta/models/gemini-test:generateContent" ||
			r.Header.Get("X-Goog-Api-Key") != "test" {
			t.Errorf("wrong Gemini route or key: %s %+v", r.URL, r.Header)
		}
		sent, _ = io.ReadAll(r.Body)
		io.WriteString(
			w,
			`{"responseId":"r1","modelVersion":"served","candidates":[{"content":{"role":"model","parts":[{"text":"Hello","thoughtSignature":"c2ln"},{"functionCall":{"id":"call-1","name":"search","args":{"q":"yes"}},"thoughtSignature":"c2ln"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"cachedContentTokenCount":5,"candidatesTokenCount":4,"thoughtsTokenCount":2,"totalTokenCount":18}}`,
		)
	}))
	defer server.Close()
	p := newTestClient(t, server)
	prepared, err := p.Prepare(t.Context(), sampleInput(false))
	if err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 0 || !strings.Contains(
		string(prepared.Body()),
		`"functionDeclarations"`,
	) {
		t.Fatalf("preparation sent or lost tools: %s", prepared.Body())
	}
	result, err := p.Send(t.Context(), llm.Call{Request: prepared})
	if err != nil {
		t.Fatal(err)
	}
	if attempts.Load() != 1 ||
		string(sent) != string(prepared.Body()) ||
		result.ID != "r1" ||
		result.Served.Model != "served" ||
		result.Stop.Kind != llm.StopFinished ||
		result.Message.Text() != "Hello" ||
		result.Message.Source == nil || result.Message.Source.ResponseID != "r1" ||
		len(result.Message.Content) != 2 ||
		result.Message.Content[0].Replay == nil ||
		result.Message.Content[1].ToolCall.ID != "call-1" || result.Usage == nil ||
		result.Usage.InputTokens != 7 || result.Usage.CacheReadInputTokens != 5 ||
		result.Usage.OutputTokens != 6 || result.Usage.ReasoningTokens != 2 {
		t.Fatalf("Gemini response lost data: %+v", result)
	}
	replay := sampleInput(false)
	replay.Messages = append(
		replay.Messages,
		result.Message,
		llm.UserMessage(llm.Content{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResult{
				CallID: "call-1",
				Output: tool.Output{Content: []content.Block{content.TextBlock("found")}},
			},
		}),
	)
	preparedReplay, err := p.Prepare(t.Context(), replay)
	if err != nil {
		t.Fatalf("signed Gemini turn did not replay: %v", err)
	}
	if !strings.Contains(
		string(preparedReplay.Body()),
		`"thoughtSignature":"c2ln"`,
	) ||
		!strings.Contains(string(preparedReplay.Body()), `"functionResponse"`) ||
		!strings.Contains(string(preparedReplay.Body()), `"name":"search"`) {
		t.Fatalf(
			"signed part or named tool result was lost: %s",
			preparedReplay.Body(),
		)
	}
}

func TestStreamCollectsTextSignatureAndUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/gemini-test:streamGenerateContent" ||
			r.URL.Query().Get("alt") != "sse" {
			t.Errorf("wrong Gemini stream route: %s", r.URL)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, chunk := range []string{
			`{"responseId":"r1","modelVersion":"served","candidates":[{"content":{"parts":[{"text":"Hel"}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"lo"},{"thoughtSignature":"c2ln"},{"functionCall":{"id":"call-1","name":"search","args":{"q":"yes"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`,
		} {
			io.WriteString(w, "data: "+chunk+"\n\n")
		}
	}))
	defer server.Close()
	p := newTestClient(t, server)
	prepared, err := p.Prepare(t.Context(), sampleInput(true))
	if err != nil {
		t.Fatal(err)
	}
	var deltas []llm.Delta
	result, err := p.Send(
		t.Context(),
		llm.Call{
			Request: prepared,
			Sink: func(d llm.Delta) {
				deltas = append(deltas, d)
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.Message.Text() != "Hello" || len(result.Message.Content) != 2 ||
		result.Message.Content[0].Replay == nil ||
		result.Message.Content[1].ToolCall.ID != "call-1" ||
		result.Usage == nil || result.Usage.InputTokens != 3 || len(deltas) < 3 {
		t.Fatalf(
			"Gemini stream lost final data: result=%+v deltas=%+v",
			result,
			deltas,
		)
	}
}

func TestVertexUsesSDKRouteAndFrozenBody(t *testing.T) {
	var sent []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/project/locations/global/publishers/google/models/gemini-test:generateContent" {
			t.Errorf("wrong Vertex route: %s", r.URL)
		}
		sent, _ = io.ReadAll(r.Body)
		io.WriteString(
			w,
			`{"responseId":"vertex-1","modelVersion":"served","candidates":[{"content":{"role":"model","parts":[{"text":"Hello"}]},"finishReason":"STOP"}]}`,
		)
	}))
	defer server.Close()
	p, err := New(Config{
		Provider:         "vertex-test",
		Vertex:           true,
		Project:          "project",
		Location:         "global",
		CredentialScope:  "test-principal",
		Endpoint:         server.URL + "/v1/projects/project/locations/global/publishers/google/models/{model}:generateContent",
		Client:           &http.Client{Transport: http.DefaultTransport},
		CapabilityPolicy: llm.CapabilityAdjust,
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := p.Prepare(t.Context(), sampleInput(false))
	if err != nil {
		t.Fatal(err)
	}
	if sent != nil {
		t.Fatal("Vertex preparation made a real request")
	}
	result, err := p.Send(t.Context(), llm.Call{Request: prepared})
	if err != nil {
		t.Fatal(err)
	}
	if string(sent) != string(prepared.Body()) ||
		result.ID != "vertex-1" ||
		result.Message.Text() != "Hello" {
		t.Fatalf("Vertex SDK call lost frozen body or response: %+v", result)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(
	request *http.Request,
) (*http.Response, error) {
	return f(request)
}

func TestSDKGuardRejectsDriftBeforeDispatch(t *testing.T) {
	var dispatched bool
	guard := &sdkGuard{
		url:  "https://example.test/v1/models/m:generateContent",
		body: []byte(`{"contents":[]}`),
		base: roundTripFunc(func(*http.Request) (*http.Response, error) {
			dispatched = true
			return nil, nil
		}),
	}
	request, err := http.NewRequest(
		http.MethodPost,
		guard.url,
		bytes.NewBufferString(`{"contents":[1]}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guard.RoundTrip(request); err == nil || dispatched {
		t.Fatalf(
			"SDK body drift reached transport: err=%v dispatched=%v",
			err,
			dispatched,
		)
	}
}

func TestVertexCredentialScopesPrivateReplay(t *testing.T) {
	first, err := New(Config{
		Vertex:          true,
		Project:         "project",
		CredentialScope: "principal-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(Config{
		Vertex:          true,
		Project:         "project",
		CredentialScope: "principal-b",
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := first.httpClient("gemini-test")
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.httpClient("gemini-test")
	if err != nil {
		t.Fatal(err)
	}
	if a.Origin("gemini-test") == b.Origin("gemini-test") {
		t.Fatal("different Vertex principals share private replay scope")
	}
}

func TestSDKAPIErrorPreservesStatusAndBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(
			w,
			`{"error":{"code":429,"message":"slow down","status":"RESOURCE_EXHAUSTED"}}`,
		)
	}))
	defer server.Close()
	p := newTestClient(t, server)
	prepared, err := p.Prepare(t.Context(), sampleInput(false))
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Send(t.Context(), llm.Call{Request: prepared})
	failure, ok := errors.AsType[*llm.Error](err)
	if !ok ||
		failure.Category != llm.ErrorRateLimited ||
		failure.Status != 429 ||
		!failure.Retryable ||
		!bytes.Contains(failure.Body, []byte("slow down")) ||
		result.Stop.Kind != llm.StopIncomplete {
		t.Fatalf("SDK API error was misclassified: result=%+v err=%v", result, err)
	}
}

// A model known only from the built-in catalog is fitted to the catalog's
// limits, as a model supplied in Config.Models is.
func TestPrepareFitsCatalogModel(t *testing.T) {
	client, err := New(Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := client.ModelInfo("gemini-4-argon"); !ok {
		t.Fatal("catalog lacks gemini-4-argon")
	}
	input := sampleInput(false)
	input.Model = "gemini-4-argon"
	input.Settings.Temperature = new(0.5)
	input.Settings.MaxTokens = 100_000
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		t.Fatalf("default policy rejected fittable settings: %v", err)
	}
	effective := request.Effective()
	if effective.Temperature != nil {
		t.Fatalf("temperature = %g, want it removed", *effective.Temperature)
	}
	if effective.MaxTokens != 65_536 {
		t.Fatalf("max tokens = %d, want 65536", effective.MaxTokens)
	}
	if bytes.Contains(request.Body(), []byte(`"temperature"`)) {
		t.Fatalf("body kept an unsupported temperature: %s", request.Body())
	}
	if len(request.Warnings()) != 2 {
		t.Fatalf("warnings = %+v, want one per fitted setting", request.Warnings())
	}
}

// The default Vertex host follows the Google GenAI SDK for each location.
func TestVertexDefaultEndpointForLocation(t *testing.T) {
	for location, host := range map[string]string{
		"global":      "https://aiplatform.googleapis.com/",
		"us":          "https://aiplatform.us.rep.googleapis.com/",
		"eu":          "https://aiplatform.eu.rep.googleapis.com/",
		"us-central1": "https://us-central1-aiplatform.googleapis.com/",
		"US-CENTRAL1": "https://US-CENTRAL1-aiplatform.googleapis.com/",
	} {
		p, err := New(Config{
			Vertex:          true,
			Project:         "project",
			Location:        location,
			CredentialScope: "principal",
		})
		if err != nil {
			t.Fatal(err)
		}
		want := host + "v1/projects/project/locations/" + location + "/"
		if !strings.HasPrefix(p.config.Endpoint, want) {
			t.Fatalf("%s: endpoint = %s", location, p.config.Endpoint)
		}
	}
}

// Vertex model calls keep their "global" default; only the Veo video client
// defaults to, and adjusts global to, us-central1.
func TestVertexModelCallsDefaultToGlobal(t *testing.T) {
	for _, name := range []string{"GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_REGION"} {
		t.Setenv(name, "")
	}
	p, err := New(Config{Vertex: true, Project: "project", CredentialScope: "principal"})
	if err != nil {
		t.Fatal(err)
	}
	want := "https://aiplatform.googleapis.com/v1/projects/project/locations/global/"
	if p.config.Location != "global" || !strings.HasPrefix(p.config.Endpoint, want) {
		t.Fatalf("location = %q, endpoint = %s", p.config.Location, p.config.Endpoint)
	}
}

// An empty Vertex CredentialScope defaults to the project, as on
// NewInteractions and VertexVideoConfig; a missing project still fails.
func TestVertexCredentialScopeDefaultsToProject(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	p, err := New(Config{Vertex: true, Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if p.config.CredentialScope != "project:p" {
		t.Fatalf("credential scope = %q", p.config.CredentialScope)
	}
	scoped, err := New(Config{Vertex: true, Project: "p", CredentialScope: "project:p"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := p.httpClient("gemini-test")
	if err != nil {
		t.Fatal(err)
	}
	b, err := scoped.httpClient("gemini-test")
	if err != nil {
		t.Fatal(err)
	}
	if a.Origin("gemini-test") != b.Origin("gemini-test") {
		t.Fatal("default scope differs from an explicit project:p scope")
	}
	_, err = New(Config{Vertex: true})
	if err == nil || !strings.Contains(err.Error(), "GOOGLE_CLOUD_PROJECT") {
		t.Fatalf("missing project error = %v", err)
	}
	_, err = New(Config{Vertex: true, Project: "p", APIKey: "k"})
	if err == nil || !strings.Contains(err.Error(), "APIKey") {
		t.Fatalf("API key error = %v", err)
	}
}

// Gemini needs each function call answered before the next model turn.
func TestPrepareRejectsCallsUnansweredBeforeNextModelTurn(t *testing.T) {
	call := llm.Content{
		Kind:     llm.ContentToolCall,
		ToolCall: &tool.Call{ID: "c1", Name: "search", Args: json.RawMessage(`{}`)},
	}
	result := llm.Content{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResult{CallID: "c1"},
	}
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	p := newTestClient(t, server)
	input := sampleInput(false)
	input.Messages = []llm.Message{
		llm.UserMessage(llm.Text("hi")),
		llm.AssistantMessage(call),
		llm.AssistantMessage(llm.Text("wait")),
		llm.UserMessage(result),
	}
	_, err := p.Prepare(t.Context(), input)
	if err == nil || !strings.Contains(err.Error(), "unanswered function calls") {
		t.Fatalf("model turn before the answer: err = %v", err)
	}
}

// Gemini refuses a request unless one content answers all of a turn's parallel
// calls and holds nothing else. Dashi records one user message per result, and a
// message can have text beside its result.
func TestPrepareAnswersParallelCallsInOneContent(t *testing.T) {
	call := func(id string) llm.Content {
		return llm.Content{
			Kind:     llm.ContentToolCall,
			ToolCall: &tool.Call{ID: id, Name: "search", Args: json.RawMessage(`{}`)},
		}
	}
	result := func(id string) llm.Content {
		return llm.Content{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResult{CallID: id}}
	}
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	input := sampleInput(false)
	input.Messages = []llm.Message{
		llm.UserMessage(llm.Text("hi")),
		llm.AssistantMessage(call("c1"), call("c2")),
		llm.UserMessage(result("c1"), llm.Text("one")),
		llm.UserMessage(result("c2")),
		llm.UserMessage(llm.Text("two")),
		llm.AssistantMessage(call("c3")),
		llm.UserMessage(result("c3")),
	}
	request, err := newTestClient(t, server).Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Contents []struct {
			Role  string
			Parts []struct {
				Text             string
				FunctionCall     *struct{ ID string }
				FunctionResponse *struct{ ID string }
			}
		}
	}
	if err := json.Unmarshal(request.Body(), &body); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range body.Contents {
		line := c.Role + ":"
		for _, p := range c.Parts {
			switch {
			case p.FunctionCall != nil:
				line += " call " + p.FunctionCall.ID
			case p.FunctionResponse != nil:
				line += " answer " + p.FunctionResponse.ID
			default:
				line += " " + p.Text
			}
		}
		got = append(got, line)
	}
	want := []string{
		"user: hi",
		"model: call c1 call c2",
		"user: answer c1 answer c2",
		"user: one",
		"user: two",
		"model: call c3",
		"user: answer c3",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("contents:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Dashi attaches its own ADC token only on an https Vertex AI host. Any other
// Vertex endpoint needs a caller Client, so a mistyped host never receives
// the token.
func TestVertexCustomEndpointHostNeedsClient(t *testing.T) {
	const path = "/v1/projects/p/locations/us-central1/publishers/google/models/{model}:generateContent"
	config := func(endpoint string, client *http.Client) Config {
		return Config{
			Vertex:          true,
			Project:         "p",
			Location:        "us-central1",
			CredentialScope: "principal",
			Provider:        "google-vertex",
			Endpoint:        endpoint,
			Client:          client,
		}
	}
	for _, endpoint := range []string{
		"https://example.com" + path,
		"http://us-central1-aiplatform.googleapis.com" + path,
		"https://storage.googleapis.com" + path,
		"https://us-central1-aiplatform.googleapis.com:8443" + path,
		"https://evil.com/us-central1-aiplatform.googleapis.com" + path,
	} {
		if _, err := New(config(endpoint, nil)); err == nil ||
			!strings.Contains(err.Error(), "requires a Client") {
			t.Fatalf("%s: err = %v", endpoint, err)
		}
		if _, err := New(config(endpoint, &http.Client{})); err != nil {
			t.Fatalf("%s with Client: %v", endpoint, err)
		}
	}
	for _, host := range []string{
		"aiplatform.googleapis.com",
		"us-central1-aiplatform.googleapis.com",
		"aiplatform.us.rep.googleapis.com",
		"aiplatform.eu.rep.googleapis.com",
	} {
		if _, err := New(config("https://"+host+path, nil)); err != nil {
			t.Fatalf("%s: %v", host, err)
		}
	}
}

// prepareThinking prepares a reasoning request and returns it with its wire
// thinkingConfig. The public endpoint gives catalog models their documented
// thinking levels; another endpoint gets no catalog facts.
func prepareThinking(
	t *testing.T,
	endpoint string,
	model string,
	reasoning llm.ReasoningSettings,
) (llm.Request, map[string]any, error) {
	t.Helper()
	client, err := New(Config{
		Provider: "google",
		APIKey:   "test",
		Endpoint: endpoint,
	})
	if err != nil {
		t.Fatal(err)
	}
	input := sampleInput(false)
	input.Model = model
	input.Settings.Reasoning = &reasoning
	request, err := client.Prepare(t.Context(), input)
	if err != nil {
		return request, nil, err
	}
	var body struct {
		GenerationConfig struct {
			ThinkingConfig map[string]any `json:"thinkingConfig"`
		} `json:"generationConfig"`
	}
	if err := json.Unmarshal(request.Body(), &body); err != nil {
		t.Fatal(err)
	}
	return request, body.GenerationConfig.ThinkingConfig, nil
}

func TestPrepareSendsEffortAsThinkingLevel(t *testing.T) {
	for _, test := range []struct {
		model  string
		effort string
	}{
		{"gemini-helium", "minimal"},
		{"gemini-helium", "low"},
		{"gemini-helium", "medium"},
		{"gemini-helium", "high"},
		{"gemini-helium", "xhigh"},
		{"gemini-4-hydrogen", "low"},
		{"gemini-4-hydrogen", "medium"},
		{"gemini-4-hydrogen", "high"},
		{"gemini-4-hydrogen", "xhigh"},
		{"gemini-4-carbon", "high"},
		{"gemini-3.6-flash", "minimal"},
	} {
		t.Run(test.model+"/"+test.effort, func(t *testing.T) {
			request, thinking, err := prepareThinking(
				t,
				DefaultEndpoint,
				test.model,
				llm.ReasoningSettings{Effort: test.effort},
			)
			if err != nil {
				t.Fatal(err)
			}
			if thinking["thinkingLevel"] != test.effort {
				t.Fatalf("thinkingConfig = %v, want level %q", thinking, test.effort)
			}
			if _, ok := thinking["thinkingBudget"]; ok {
				t.Fatalf("thinkingConfig = %v sends a budget beside the level", thinking)
			}
			if warnings := request.Warnings(); len(warnings) != 0 {
				t.Fatalf("documented level warned: %+v", warnings)
			}
		})
	}
}

// An effort the model does not list is sent as the nearest listed level with
// a warning, as on the other providers.
func TestPrepareFitsUnlistedEffortToNearestThinkingLevel(t *testing.T) {
	for _, test := range []struct {
		model  string
		effort string
		want   string
	}{
		{"gemini-helium", "max", "xhigh"},
		{"gemini-4-hydrogen", "minimal", "low"},
		{"gemini-4-hydrogen", "max", "xhigh"},
		{"gemini-4-carbon", "xhigh", "high"},
		{"gemini-3.8-flash", "minimal", "low"},
	} {
		t.Run(test.model+"/"+test.effort, func(t *testing.T) {
			request, thinking, err := prepareThinking(
				t,
				DefaultEndpoint,
				test.model,
				llm.ReasoningSettings{Effort: test.effort},
			)
			if err != nil {
				t.Fatal(err)
			}
			if thinking["thinkingLevel"] != test.want {
				t.Fatalf("thinkingConfig = %v, want level %q", thinking, test.want)
			}
			warnings := request.Warnings()
			if len(warnings) != 1 ||
				warnings[0].Code != llm.WarningSettingClamped ||
				warnings[0].Field != llm.SettingReasoning {
				t.Fatalf("unlisted level recorded as %+v", warnings)
			}
		})
	}
}

func TestPrepareRejectsEffortOnGemini25(t *testing.T) {
	_, _, err := prepareThinking(
		t,
		DefaultEndpoint,
		"gemini-2.5-flash-lite",
		llm.ReasoningSettings{Effort: "high"},
	)
	failure, ok := errors.AsType[*llm.Error](err)
	if !ok || failure.Category != llm.ErrorUnsupported ||
		!strings.Contains(err.Error(), "reasoning budget") {
		t.Fatalf("Gemini 2.5 effort error = %v", err)
	}
}

// A model with no evidence, such as one at a custom endpoint, gets the level
// it asked for, recorded as unverified.
func TestPrepareSendsUnverifiedThinkingLevelForUnknownModel(t *testing.T) {
	request, thinking, err := prepareThinking(
		t,
		"https://example.test/v1beta/models/{model}:generateContent",
		"gemini-4-hydrogen",
		llm.ReasoningSettings{Effort: "xhigh"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if thinking["thinkingLevel"] != "xhigh" {
		t.Fatalf("thinkingConfig = %v", thinking)
	}
	if !slices.Contains(request.Snapshot().Unverified, llm.FeatureReasoningEffort) {
		t.Fatalf("unverified = %v", request.Snapshot().Unverified)
	}
}

// Gemini 4 still accepts a budget alone and maps it to a level itself.
func TestPrepareSendsBudgetWithoutThinkingLevelOnGemini4(t *testing.T) {
	_, thinking, err := prepareThinking(
		t,
		DefaultEndpoint,
		"gemini-4-hydrogen",
		llm.ReasoningSettings{BudgetTokens: 2048},
	)
	if err != nil {
		t.Fatal(err)
	}
	if thinking["thinkingBudget"] != float64(2048) {
		t.Fatalf("thinkingConfig = %v", thinking)
	}
	if _, ok := thinking["thinkingLevel"]; ok {
		t.Fatalf("thinkingConfig = %v sends a level beside the budget", thinking)
	}
}

func TestPrepareEncodesVideoBlocks(t *testing.T) {
	client, err := New(Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	httpClient, err := client.httpClient("gemini-helium")
	if err != nil {
		t.Fatal(err)
	}
	req, err := client.Prepare(t.Context(), llm.Input{
		Model: "gemini-helium",
		Messages: []llm.Message{llm.UserMessage(
			llm.Block(content.VideoBlock(content.Source{
				Data:     []byte{0x00, 0x01, 0x02},
				MIMEType: "video/mp4",
			})),
			llm.Block(content.VideoBlock(content.Source{
				URI:      "gs://bucket/clip.mp4",
				MIMEType: "video/mp4",
				Origin:   httpClient.Origin("gemini-helium"),
			})),
			llm.Text("Summarize the clip."),
		)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Snapshot().Unverified) != 0 {
		t.Fatalf("unexpected unverified features for gemini-helium video: %v", req.Snapshot().Unverified)
	}
	var body struct {
		Contents []struct {
			Parts []map[string]any `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(req.Body(), &body); err != nil {
		t.Fatal(err)
	}
	parts := body.Contents[0].Parts
	inline := parts[0]["inlineData"].(map[string]any)
	if inline["mimeType"] != "video/mp4" || inline["data"] != "AAEC" {
		t.Fatalf("inline video part = %v", parts[0])
	}
	file := parts[1]["fileData"].(map[string]any)
	if file["mimeType"] != "video/mp4" || file["fileUri"] != "gs://bucket/clip.mp4" {
		t.Fatalf("file video part = %v", parts[1])
	}
}

func TestPrepareMultimodalURLOfficeAndFunctionResponse(t *testing.T) {
	client, err := New(Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := client.Prepare(t.Context(), llm.Input{
		Model: "gemini-helium",
		Tools: []tool.Definition{{
			Name:   "fetch_attachment",
			Schema: json.RawMessage(`{"type":"object"}`),
		}},
		Messages: []llm.Message{
			llm.UserMessage(
				llm.Block(content.VideoBlock(content.Source{URL: "https://www.youtube.com/watch?v=9hE5-98ZeCg"})),
				llm.Block(content.DocumentBlock(content.Source{Data: []byte("PK\x03\x04docx")}, "brief.docx")),
				llm.Block(content.ImageBlock(content.Source{Data: []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'h', 'e', 'i', 'c'}})),
				llm.Text("Inspect these."),
			),
			llm.AssistantMessage(llm.Content{
				Kind:     llm.ContentToolCall,
				ToolCall: &tool.Call{ID: "c1", Name: "fetch_attachment", Args: json.RawMessage(`{}`)},
			}),
			llm.UserMessage(llm.Content{
				Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResult{
					CallID: "c1",
					Output: tool.Output{Content: []content.Block{
						content.TextBlock("loaded attachment"),
						content.DocumentBlock(content.Source{Data: []byte("PK\x03\x04pptx")}, "slides.pptx"),
						content.ImageBlock(content.Source{Data: []byte("\x89PNG\r\n\x1a\n")}),
					}},
				},
			}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Contents []struct {
			Parts []map[string]any `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(req.Body(), &body); err != nil {
		t.Fatal(err)
	}
	// Public video URL omits empty mimeType.
	yt := body.Contents[0].Parts[0]["fileData"].(map[string]any)
	if yt["fileUri"] != "https://www.youtube.com/watch?v=9hE5-98ZeCg" {
		t.Fatalf("youtube part = %v", yt)
	}
	if _, hasMIME := yt["mimeType"]; hasMIME {
		t.Fatalf("youtube URL should omit empty mimeType: %v", yt)
	}
	// Office document MIME detected from title.
	docx := body.Contents[0].Parts[1]["inlineData"].(map[string]any)
	if docx["mimeType"] != "application/vnd.openxmlformats-officedocument.wordprocessingml.document" {
		t.Fatalf("docx part = %v", docx)
	}
	// HEIC image MIME detected from container bytes.
	heic := body.Contents[0].Parts[2]["inlineData"].(map[string]any)
	if heic["mimeType"] != "image/heic" {
		t.Fatalf("heic part = %v", heic)
	}
	// Multimodal FunctionResponse carries parts alongside text output.
	fr := body.Contents[2].Parts[0]["functionResponse"].(map[string]any)
	frParts := fr["parts"].([]any)
	if len(frParts) != 2 {
		t.Fatalf("functionResponse parts = %v", frParts)
	}
	pptx := frParts[0].(map[string]any)["inlineData"].(map[string]any)
	if pptx["mimeType"] != "application/vnd.openxmlformats-officedocument.presentationml.presentation" || pptx["displayName"] != "slides.pptx" {
		t.Fatalf("pptx functionResponse part = %v", pptx)
	}
	png := frParts[1].(map[string]any)["inlineData"].(map[string]any)
	if png["mimeType"] != "image/png" {
		t.Fatalf("png functionResponse part = %v", png)
	}
}
