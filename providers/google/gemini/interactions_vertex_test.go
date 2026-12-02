package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cloud.google.com/go/auth"

	"github.com/deepnoodle-ai/dashi/llm"
)

func TestInteractionsVertexEndpoint(t *testing.T) {
	for _, tc := range []struct {
		location, want string
	}{
		{"", "https://aiplatform.googleapis.com/v1/projects/proj/locations/global/interactions"},
		{"global", "https://aiplatform.googleapis.com/v1/projects/proj/locations/global/interactions"},
		{"us", "https://aiplatform.us.rep.googleapis.com/v1/projects/proj/locations/us/interactions"},
		{"eu", "https://aiplatform.eu.rep.googleapis.com/v1/projects/proj/locations/eu/interactions"},
	} {
		t.Run(tc.location, func(t *testing.T) {
			clearVertexEnv(t)
			p, err := NewInteractions(InteractionsConfig{Vertex: true, Project: "proj", Location: tc.location})
			if err != nil {
				t.Fatal(err)
			}
			if p.client.Endpoint != tc.want || p.Provider() != "google-vertex" || p.auth == nil {
				t.Fatalf("endpoint %s, provider %s, auth %v", p.client.Endpoint, p.Provider(), p.auth != nil)
			}
			if _, ok := p.ModelInfo("gemini-3.8-flash"); ok {
				t.Fatal("Vertex took catalog facts")
			}
		})
	}
	clearVertexEnv(t)
	t.Setenv("GOOGLE_CLOUD_PROJECT", "env-proj")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "eu")
	p, err := NewInteractions(InteractionsConfig{Vertex: true})
	if err != nil || !strings.HasPrefix(p.client.Endpoint, "https://aiplatform.eu.rep.googleapis.com/v1/projects/env-proj/locations/eu/") {
		t.Fatalf("environment: %v", err)
	}
}

func TestInteractionsVertexRegionMapping(t *testing.T) {
	for name, tc := range map[string]struct {
		location string
		env      map[string]string
		want     string
		source   string
	}{
		"field us":         {location: "us-central1", want: "us", source: "Location"},
		"field europe":     {location: "europe-west4", want: "eu", source: "Location"},
		"location env":     {env: map[string]string{"GOOGLE_CLOUD_LOCATION": "us-east5"}, want: "us", source: "GOOGLE_CLOUD_LOCATION"},
		"region env":       {env: map[string]string{"GOOGLE_CLOUD_REGION": "europe-west1"}, want: "eu", source: "GOOGLE_CLOUD_REGION"},
		"field beats env":  {location: "us-west1", env: map[string]string{"GOOGLE_CLOUD_LOCATION": "eu"}, want: "us", source: "Location"},
		"multi-region env": {env: map[string]string{"GOOGLE_CLOUD_LOCATION": "eu"}, want: "eu"},
	} {
		t.Run(name, func(t *testing.T) {
			clearVertexEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			p, err := NewInteractions(InteractionsConfig{Vertex: true, Project: "proj", Location: tc.location})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(p.client.Endpoint, "/locations/"+tc.want+"/interactions") ||
				!strings.Contains(p.client.Endpoint, "aiplatform."+tc.want+".rep.") {
				t.Fatalf("endpoint %s", p.client.Endpoint)
			}
			request, err := p.Prepare(t.Context(), llm.Input{
				Model:    "gemini-3.8-flash",
				Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
			})
			if err != nil {
				t.Fatal(err)
			}
			var found []llm.Adjustment
			for _, a := range request.Adjustments() {
				if a.Field == llm.SettingLocation {
					found = append(found, a)
				}
			}
			warnings := request.Warnings()
			if tc.source == "" {
				if len(found) != 0 || len(warnings) != 0 {
					t.Fatalf("adjustments %+v, warnings %+v", found, warnings)
				}
				return
			}
			if len(found) != 1 || found[0].Action != llm.AdjustmentClamp ||
				string(found[0].Effective) != `"`+tc.want+`"` ||
				!strings.Contains(found[0].Reason, tc.source) {
				t.Fatalf("adjustments %+v", found)
			}
			if len(warnings) != 1 || warnings[0].Field != llm.SettingLocation {
				t.Fatalf("warnings %+v", warnings)
			}
		})
	}
}

func TestInteractionsVertexLocationRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		location string
		env      map[string]string
		want     string
	}{
		"field":        {location: "asia-northeast1", want: `Location is "asia-northeast1"`},
		"location env": {env: map[string]string{"GOOGLE_CLOUD_LOCATION": "me-central2"}, want: `GOOGLE_CLOUD_LOCATION is "me-central2"`},
		"region env":   {env: map[string]string{"GOOGLE_CLOUD_REGION": "northamerica-northeast1"}, want: `GOOGLE_CLOUD_REGION is "northamerica-northeast1"`},
	} {
		t.Run(name, func(t *testing.T) {
			clearVertexEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := NewInteractions(InteractionsConfig{Vertex: true, Project: "proj", Location: tc.location})
			if err == nil || !strings.Contains(err.Error(), tc.want) ||
				!strings.Contains(err.Error(), "global, us, and eu") {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestInteractionsVertexRefusals(t *testing.T) {
	clearVertexEnv(t)
	t.Setenv("GEMINI_API_KEY", "ambient")
	for name, tc := range map[string]struct {
		config InteractionsConfig
		want   string
	}{
		"api key":    {InteractionsConfig{Vertex: true, Project: "proj", APIKey: "k"}, "remove APIKey"},
		"no project": {InteractionsConfig{Vertex: true}, "requires a project"},
		"other host": {InteractionsConfig{Vertex: true, Project: "proj", Provider: "v", Endpoint: "https://proxy.example/v1/projects/proj/locations/global/interactions"}, "requires a Client"},
		"other path": {InteractionsConfig{Vertex: true, Project: "proj", Provider: "v", Endpoint: "https://aiplatform.googleapis.com/v1/projects/other/locations/global/interactions"}, "does not match"},
		"no name":    {InteractionsConfig{Vertex: true, Project: "proj", Endpoint: "https://aiplatform.googleapis.com/v1beta1/projects/proj/locations/global/interactions"}, "provider identity"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewInteractions(tc.config)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	// A custom host with its own Client is allowed, and Dashi adds no token.
	p, err := NewInteractions(InteractionsConfig{
		Vertex: true, Project: "proj", Provider: "v",
		Endpoint: "https://proxy.example/v1/projects/proj/locations/global/interactions",
		Client:   &http.Client{},
	})
	if err != nil || p.auth != nil {
		t.Fatalf("custom client: %v, auth %v", err, p != nil && p.auth != nil)
	}
}

func TestInteractionsVertexCredentials(t *testing.T) {
	clearVertexEnv(t)
	t.Setenv("GEMINI_API_KEY", "ambient")
	var requests []*http.Request
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requests = append(requests, r.Clone(context.Background()))
		bodies = append(bodies, string(raw))
		_, _ = w.Write(interactionsFixture(t, "text.json"))
	}))
	defer server.Close()
	target, _ := url.Parse(server.URL)

	p, err := NewInteractions(InteractionsConfig{Vertex: true, Project: "proj", Location: "us"})
	if err != nil {
		t.Fatal(err)
	}
	p.client.HTTP = &http.Client{Transport: rewriteTransport{target}}
	detections := 0
	p.auth.detect = func() (*auth.Credentials, error) {
		detections++
		if detections == 1 {
			return nil, errors.New("no ADC")
		}
		return auth.NewCredentials(&auth.CredentialsOptions{
			TokenProvider: &fakeTokenProvider{},
			QuotaProjectIDProvider: auth.CredentialsPropertyFunc(
				func(context.Context) (string, error) { return "quota-proj", nil },
			),
		}), nil
	}
	request, err := p.Prepare(t.Context(), llm.Input{
		Model:    "gemini-3.8-flash",
		Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	// No ADC: an authentication failure, with nothing sent.
	result, err := p.Send(t.Context(), llm.Call{Request: request})
	failure, ok := errors.AsType[*llm.Error](err)
	if !ok || failure.Category != llm.ErrorAuthentication ||
		failure.SendStatus != llm.SendStatusNotSent ||
		result.Stop.Kind == llm.StopIncomplete || len(requests) != 0 {
		t.Fatalf("no ADC: %v, stop %q, %d sent", err, result.Stop.Kind, len(requests))
	}
	result, err = p.Send(t.Context(), llm.Call{Request: request})
	if err != nil || result.Message.Text() == "" {
		t.Fatalf("send: %v", err)
	}
	r := requests[0]
	if r.Host != "aiplatform.us.rep.googleapis.com" ||
		r.URL.Path != "/v1/projects/proj/locations/us/interactions" ||
		r.Header.Get("Authorization") != "Bearer fake-token" ||
		r.Header.Get("X-Goog-User-Project") != "quota-proj" ||
		r.Header.Get("X-Goog-Api-Key") != "" {
		t.Fatalf("request %s %s headers %v", r.Host, r.URL.Path, r.Header)
	}
	var body map[string]any
	if json.Unmarshal([]byte(bodies[0]), &body) != nil ||
		body["model"] != "gemini-3.8-flash" || body["store"] != false {
		t.Fatalf("body = %s", bodies[0])
	}
}

// TestInteractionsVertexReplayScope checks that history from the API-key
// route is foreign on Vertex: its signed steps are not sent as same-origin
// replay, as with gemini.New's two backends.
func TestInteractionsVertexReplayScope(t *testing.T) {
	clearVertexEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(interactionsFixture(t, "text.json"))
	}))
	defer server.Close()
	public, err := NewInteractions(InteractionsConfig{Provider: "google", APIKey: "k", Endpoint: server.URL + "/v1beta/interactions"})
	if err != nil {
		t.Fatal(err)
	}
	vertex, err := NewInteractions(InteractionsConfig{Vertex: true, Project: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	eu, err := NewInteractions(InteractionsConfig{Vertex: true, Project: "proj", Location: "eu"})
	if err != nil {
		t.Fatal(err)
	}
	model := "gemini-3.8-flash"
	if public.client.Origin(model) == vertex.client.Origin(model) ||
		vertex.client.Origin(model) == eu.client.Origin(model) {
		t.Fatal("API-key and Vertex routes share a replay origin")
	}
	input := llm.Input{Model: model, Messages: []llm.Message{llm.UserMessage(llm.Text("hello"))}}
	request, err := public.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	result, err := public.Send(t.Context(), llm.Call{Request: request})
	if err != nil {
		t.Fatal(err)
	}
	input.Messages = append(input.Messages, result.Message, llm.UserMessage(llm.Text("more")))
	// Foreign reasoning needs an omission policy, as for any other provider.
	if _, err := vertex.Prepare(t.Context(), input); err == nil ||
		!strings.Contains(err.Error(), "original destination") {
		t.Fatalf("API-key reasoning replayed on Vertex: %v", err)
	}
	input.ContentPolicy.UnreplayableReasoning = llm.ReasoningOmit
	request, err = vertex.Prepare(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if len(request.Snapshot().ContentChanges) == 0 || strings.Contains(string(request.Body()), `"type":"thought"`) {
		t.Fatalf("API-key replay sent as same origin: %s", request.Body())
	}
}

func interactionsFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "interactions", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
