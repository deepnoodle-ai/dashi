package bedrock

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/deepnoodle-ai/dashi/internal/providertest"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

const okResponse = `{"object":"response","id":"r","model":"served","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`

var static = credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", "")

// isolate clears every variable and file the AWS SDK and this package read,
// so the host's AWS setup cannot change a test.
func isolate(t *testing.T) {
	t.Helper()
	for _, v := range []string{
		"AWS_BEARER_TOKEN_BEDROCK", "AWS_REGION", "AWS_DEFAULT_REGION",
		"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "OPENAI_API_KEY",
	} {
		t.Setenv(v, "")
	}
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	dir := t.TempDir()
	for _, name := range []string{"AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, path)
	}
}

func input(model string) llm.Input {
	return llm.Input{
		Model:    model,
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
	}
}

// received is one request as the server saw it.
type received struct {
	header http.Header
	body   []byte
}

// serve starts a server that records requests and answers okResponse.
func serve(t *testing.T) (*httptest.Server, *[]received) {
	t.Helper()
	var got []received
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, received{r.Header.Clone(), body})
		io.WriteString(w, okResponse)
	}))
	t.Cleanup(server.Close)
	return server, &got
}

// call prepares and sends one request with client.
func call(t *testing.T, client *Client, model string) (llm.Result, error) {
	t.Helper()
	request, err := client.Prepare(t.Context(), input(model))
	if err != nil {
		t.Fatal(err)
	}
	return client.Send(t.Context(), llm.Call{Request: request})
}

// only returns the single request the server received.
func only(t *testing.T, got *[]received) received {
	t.Helper()
	if len(*got) != 1 {
		t.Fatalf("requests received = %d, want 1", len(*got))
	}
	return (*got)[0]
}

func TestSigV4SignsForBedrock(t *testing.T) {
	isolate(t)
	server, got := serve(t)
	client, err := New(Config{Credentials: static, Region: "us-west-2", Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := call(t, client, "global.amazon.ergo-1.0")
	if err != nil {
		t.Fatal(err)
	}
	if result.Message.Text() != "ok" {
		t.Fatalf("reply = %q", result.Message.Text())
	}
	r := only(t, got)
	auth := r.header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") ||
		!strings.Contains(auth, "Credential=AKIDEXAMPLE/") ||
		!strings.Contains(auth, "/us-west-2/bedrock/aws4_request") {
		t.Fatalf("Authorization = %q", auth)
	}
	if r.header.Get("X-Amz-Date") == "" {
		t.Fatal("X-Amz-Date is missing")
	}
	sum := sha256.Sum256(r.body)
	if r.header.Get("X-Amz-Content-Sha256") != hex.EncodeToString(sum[:]) {
		t.Fatalf("content hash = %q", r.header.Get("X-Amz-Content-Sha256"))
	}
	var body map[string]any
	if err := json.Unmarshal(r.body, &body); err != nil || body["model"] != "global.amazon.ergo-1.0" {
		t.Fatalf("body = %s", r.body)
	}
}

func TestSigV4UsesDefaultChainAndEndpointRegion(t *testing.T) {
	isolate(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_REGION", "us-west-2")
	var auth string
	client, err := New(Config{
		Endpoint: Endpoint("eu-west-1"),
		Retries:  llm.HTTPRetries{Max: -1},
		Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			auth = r.Header.Get("Authorization")
			return nil, errors.New("fixture transport")
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = call(t, client, "global.amazon.ergo-1.0")
	// The endpoint's Region wins over AWS_REGION for signing.
	if !strings.Contains(auth, "Credential=AKIDENV/") ||
		!strings.Contains(auth, "/eu-west-1/bedrock/aws4_request") {
		t.Fatalf("Authorization = %q", auth)
	}
}

// Bedrock inherits the Responses client's resends; nothing beneath it, such
// as the AWS SDK, retries again, so each failure costs one more request.
func TestTransientFailureIsResentOncePerFailure(t *testing.T) {
	isolate(t)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client, err := New(Config{
		Credentials: static,
		Region:      "us-west-2",
		Endpoint:    server.URL,
		Retries:     llm.HTTPRetries{Max: 2, InitialDelay: time.Millisecond, MaxDelay: time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, client, "m"); err == nil || requests != 3 {
		t.Fatalf("err=%v requests=%d, want Max+1 = 3", err, requests)
	}
}

func TestAPIKeyIsSentAsBearerAndWinsOverSigV4(t *testing.T) {
	for _, tt := range []struct {
		name, env string
		config    Config
		want      string
	}{
		{"Config.APIKey over credentials", "", Config{APIKey: "k", Credentials: static}, "Bearer k"},
		{"environment variable", "env-key", Config{}, "Bearer env-key"},
		{"Config.APIKey over environment", "env-key", Config{APIKey: "k"}, "Bearer k"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			t.Setenv("AWS_BEARER_TOKEN_BEDROCK", tt.env)
			t.Setenv("OPENAI_API_KEY", "sk-openai-secret")
			server, got := serve(t)
			tt.config.Endpoint = server.URL
			client, err := New(tt.config)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := call(t, client, "m"); err != nil {
				t.Fatal(err)
			}
			r := only(t, got)
			if r.header.Get("Authorization") != tt.want ||
				r.header.Get("X-Amz-Date") != "" {
				t.Fatalf("headers = %v", r.header)
			}
		})
	}
}

func TestMissingCredentialsFailBeforeDispatch(t *testing.T) {
	isolate(t)
	for _, config := range []Config{{}, {Region: "eu-west-1"}} {
		client, err := New(config)
		if err != nil {
			t.Fatal(err)
		}
		result, err := call(t, client, "global.amazon.ergo-1.0")
		e, ok := errors.AsType[*llm.Error](err)
		if !errors.Is(err, llm.ErrNoAPIKey) || !ok ||
			e.Category != llm.ErrorAuthentication ||
			e.SendStatus != llm.SendStatusNotSent ||
			!strings.Contains(err.Error(), "AWS_BEARER_TOKEN_BEDROCK or AWS credentials") {
			t.Fatalf("Send error = %v", err)
		}
		if result.Requested.Provider != "bedrock" || result.Message.Role != llm.RoleAssistant {
			t.Fatalf("Send result = %+v", result)
		}
	}
	// A custom endpoint may be a proxy that authenticates itself, so the
	// request goes out unsigned.
	server, got := serve(t)
	client, err := New(Config{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, client, "m"); err != nil {
		t.Fatal(err)
	}
	if auth := only(t, got).header.Get("Authorization"); auth != "" {
		t.Fatalf("Authorization = %q", auth)
	}
}

func TestEndpointFollowsRegionSettings(t *testing.T) {
	tests := []struct {
		name, region, awsRegion, defaultRegion, want string
	}{
		{"default", "", "", "", DefaultEndpoint},
		{"AWS_DEFAULT_REGION", "", "", "eu-west-1", Endpoint("eu-west-1")},
		{"AWS_REGION first", "", "us-west-2", "eu-west-1", Endpoint("us-west-2")},
		{"Config.Region first", "us-east-2", "us-west-2", "eu-west-1", Endpoint("us-east-2")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolate(t)
			t.Setenv("AWS_REGION", tt.awsRegion)
			t.Setenv("AWS_DEFAULT_REGION", tt.defaultRegion)
			var url string
			client, err := New(Config{
				APIKey:  "k",
				Region:  tt.region,
				Retries: llm.HTTPRetries{Max: -1},
				Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					url = r.URL.String()
					return nil, errors.New("fixture transport")
				})},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = call(t, client, "m")
			if url != tt.want {
				t.Fatalf("endpoint = %s, want %s", url, tt.want)
			}
		})
	}
	if DefaultEndpoint != Endpoint(DefaultRegion) {
		t.Fatalf("DefaultEndpoint = %s", DefaultEndpoint)
	}
}

func TestClientIdentityAndCatalog(t *testing.T) {
	isolate(t)
	for _, region := range []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2"} {
		client, err := New(Config{APIKey: "k", Region: region})
		if err != nil {
			t.Fatal(err)
		}
		if client.Provider() != "bedrock" || client.API() != responses.API {
			t.Fatalf("identity = %s %s", client.Provider(), client.API())
		}
		for _, model := range []string{"global.amazon.ergo-1.0", "us.amazon.ergo-1.0"} {
			providertest.CatalogDefaults(t, client, model)
			info, _ := client.ModelInfo(model)
			if info.Evidence.Endpoint != Endpoint(region) || info.Pricing == nil {
				t.Fatalf("%s %s: catalog facts missing", region, model)
			}
		}
		providertest.CatalogModelsPrepare(t, "bedrock", client)
	}
}

func TestNativeStructuredOutputIsNotQualified(t *testing.T) {
	isolate(t)
	client, err := New(Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	in := input("global.amazon.ergo-1.0")
	in.OutputSchema = json.RawMessage(`{"type":"object","properties":{"label":{"type":"string"}},"required":["label"],"additionalProperties":false}`)
	_, err = client.Prepare(t.Context(), in)
	if e, ok := errors.AsType[*llm.Error](err); !ok || e.Category != llm.ErrorUnsupported {
		t.Fatalf("Prepare error = %v", err)
	}
}

func TestRejectionCarriesReason(t *testing.T) {
	isolate(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"This model's maximum context length is 1048568 tokens.","type":"invalid_request_error"}}`)
	}))
	defer server.Close()
	client, err := New(Config{APIKey: "k", Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = call(t, client, "m")
	e, ok := errors.AsType[*llm.Error](err)
	if !ok || e.Category != llm.ErrorInvalidRequest || e.Reason != llm.ReasonContextWindowExceeded {
		t.Fatalf("error = %#v", err)
	}
}

// Bedrock documents no Responses tool search, so even configured model
// knowledge that claims it sends a deferred tool in full and names it.
func TestConfiguredToolSearchIsIgnored(t *testing.T) {
	isolate(t)
	server, _ := serve(t)
	features := map[llm.Feature]llm.Support{
		llm.FeatureText: llm.SupportSupported, llm.FeatureTools: llm.SupportSupported,
		llm.FeatureToolSearch: llm.SupportSupported,
	}
	client, err := New(Config{
		APIKey: "k", Endpoint: server.URL, CapabilityPolicy: llm.CapabilityAdjust,
		Models: map[string]llm.ModelInfo{"fixture": {
			Capabilities: llm.Capabilities{Features: features},
			Evidence: llm.ModelEvidence{
				Model: "fixture", API: responses.API, Endpoint: server.URL, Owner: "test",
				Source: "tool search fixture", Method: llm.EvidenceFixture,
				QualifiedAt: time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := client.ModelInfo("fixture"); info.Capabilities.Features[llm.FeatureToolSearch] != llm.SupportUnsupported {
		t.Fatalf("tool search %q", info.Capabilities.Features[llm.FeatureToolSearch])
	}
	in := input("fixture")
	in.Tools = []tool.Definition{{Name: "refund", Description: "Refund.", Schema: json.RawMessage(`{"type":"object"}`), DeferLoading: true}}
	req, err := client.Prepare(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	body := string(req.Body())
	if got := req.Snapshot().DeferLoadingIgnoredTools; !slices.Equal(got, []string{"refund"}) ||
		strings.Contains(body, "defer_loading") || strings.Contains(body, `"tool_search"`) {
		t.Fatalf("ignored %v body %s", got, body)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
