package realtimewire

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/realtime"
	"golang.org/x/oauth2"
)

type Config struct {
	APIKey, Endpoint string
	Client           *http.Client
	Dial             realtime.DialFunc
}
type Client struct {
	config Config
	google bool
	vertex *Vertex
	// defaultHost marks an endpoint derived from the provider's default rather
	// than explicitly supplied in Config.Endpoint.
	defaultHost bool
	// vertexHost marks an endpoint derived from the Vertex location.
	vertexHost bool
}

// Vertex selects Gemini Live on Vertex AI: a regional endpoint, an OAuth
// bearer token in place of an API key, and a project-scoped model name.
type Vertex struct {
	Project, Location string
	TokenSource       oauth2.TokenSource
}

// vertexName limits project and location to the characters Google allows,
// since the location becomes part of a host name.
var vertexName = regexp.MustCompile(`^[a-z0-9][a-z0-9.:-]{0,127}$`)

// NewVertex is New for Gemini on Vertex AI. config.Endpoint overrides the
// regional endpoint, for tests; config.APIKey must be empty.
func NewVertex(config Config, vertex Vertex) (*Client, error) {
	if vertex.TokenSource == nil || config.APIKey != "" || !vertexName.MatchString(vertex.Project) || !vertexName.MatchString(vertex.Location) || strings.ContainsAny(vertex.Location, ".:") {
		return nil, realtime.Failf(realtime.ErrorInvalidRequest, "vertex needs a project, a location and a token source, and no API key")
	}
	defaultHost := config.Endpoint == ""
	if defaultHost {
		config.Endpoint = vertexEndpoint(vertex.Location)
	}
	if !validEndpoint(config.Endpoint) {
		return nil, realtime.Fail(realtime.ErrorInvalidRequest)
	}
	if config.Dial == nil {
		config.Dial = Dial
	}
	return &Client{config: config, google: true, vertex: &vertex, vertexHost: defaultHost}, nil
}

// vertexEndpoint is the Live endpoint for a Vertex location.
func vertexEndpoint(location string) string {
	host := location + "-aiplatform.googleapis.com"
	switch location {
	case "global":
		host = "aiplatform.googleapis.com"
	case "us", "eu":
		// Multi-regions have their own host, as in the genai SDK.
		host = "aiplatform." + location + ".rep.googleapis.com"
	}
	return "wss://" + host + "/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent"
}

// WithVertexLocation returns a copy of c that targets location on Vertex,
// moving to that location's endpoint unless the caller set one. Off Vertex
// it returns c.
func WithVertexLocation(c *Client, location string) *Client {
	if c.vertex == nil || c.vertex.Location == location {
		return c
	}
	copied := *c
	vertex := *c.vertex
	vertex.Location = location
	copied.vertex = &vertex
	if c.vertexHost {
		copied.config.Endpoint = vertexEndpoint(location)
	}
	return &copied
}

func validEndpoint(endpoint string) bool {
	u, e := url.Parse(endpoint)
	return e == nil && u.Host != "" && u.Scheme == "wss" && u.User == nil && u.Fragment == "" && u.RawQuery == ""
}

func (c *Client) String() string { return "realtime.Client{credentials redacted}" }
func New(config Config, google bool) (*Client, error) {
	defaultHost := config.Endpoint == ""
	if defaultHost {
		if google {
			config.Endpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
		} else {
			config.Endpoint = "wss://api.x.ai/v1/realtime"
		}
	}
	if !validEndpoint(config.Endpoint) {
		return nil, realtime.Fail(realtime.ErrorInvalidRequest)
	}
	if config.APIKey == "" && config.Endpoint == defaultEndpoint(google) {
		if google {
			config.APIKey = os.Getenv("GEMINI_API_KEY")
			if config.APIKey == "" {
				config.APIKey = os.Getenv("GOOGLE_API_KEY")
			}
		} else {
			config.APIKey = os.Getenv("XAI_API_KEY")
		}
	}
	if config.APIKey != strings.TrimSpace(config.APIKey) {
		return nil, realtime.Fail(realtime.ErrorInvalidRequest)
	}
	if config.Dial == nil {
		config.Dial = Dial
	}
	return &Client{config: config, google: google, defaultHost: defaultHost}, nil
}
func (c *Client) Connect(ctx context.Context, in realtime.Config) (realtime.Session, error) {
	if ctx.Err() != nil {
		return nil, realtime.Fail(realtime.ErrorCanceled)
	}
	if e := in.Validate(); e != nil {
		return nil, e
	}
	if c.vertex == nil && c.config.APIKey == "" && c.config.Endpoint == defaultEndpoint(c.google) {
		return nil, realtime.Fail(realtime.ErrorAuthentication)
	}
	model, provider := "grok-voice-3.0", "grok"
	rate := 24000
	if c.google {
		model, provider = "gemini-live-1", "google"
		if c.vertex != nil {
			model = "gemini-3.8-live"
		}
		rate = 16000
	}
	if in.Model == "" {
		in.Model = model
	}
	if !supportedModel(c.google, in.Model) {
		return nil, realtime.Fail(realtime.ErrorUnsupported)
	}
	if c.vertex != nil && in.Model != "gemini-3.8-live" && in.Model != "gemini-live-1" {
		return nil, realtime.Failf(realtime.ErrorUnsupported, "Vertex serves gemini-live-1 and gemini-3.8-live, not %s", in.Model)
	}
	model = in.Model
	input := content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: rate, Channels: 1}
	output := content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 1}
	if in.InputFormat != (content.AudioFormat{}) && in.InputFormat != input || in.OutputFormat != (content.AudioFormat{}) && in.OutputFormat != output {
		return nil, realtime.Fail(realtime.ErrorUnsupported)
	}
	liveInteractions := c.google && isLiveInteractionsModel(model)
	var conn realtime.Connection
	var e error
	if c.google {
		dialClient := c
		if liveInteractions && c.defaultHost {
			copied := *c
			copied.config.Endpoint = DefaultLiveInteractionsEndpoint
			dialClient = &copied
		}
		conn, e = DialGoogle(ctx, dialClient)
	} else {
		headers := http.Header{}
		if c.config.APIKey != "" {
			headers.Set("Authorization", "Bearer "+c.config.APIKey)
		}
		conn, e = c.dial(ctx, c.config.Endpoint+"?model="+url.QueryEscape(model), headers)
	}
	if e != nil {
		return nil, e
	}
	s := NewSession(ctx, conn, realtime.SessionInfo{Provider: provider, Model: model, InputFormat: input, OutputFormat: output, NeedsResponseAfterTools: !c.google})
	s.liveInteractions = liveInteractions
	for _, t := range in.Tools {
		s.allowed[t.Name] = true
	}
	if liveInteractions {
		setupCtx, cancel := context.WithTimeout(ctx, setupTimeout)
		defer cancel()
		if e := s.setupInteractions(setupCtx, buildInteractionsCreate(model, in)); e != nil {
			if ctx.Err() == nil && setupCtx.Err() != nil {
				return nil, realtime.Failf(realtime.ErrorTransport, "no setup acknowledgment within %v", setupTimeout)
			}
			return nil, e
		}
		return s, nil
	}
	tools := []any{}
	var setup any
	ack := "session.updated"
	if c.google {
		ack = "setupComplete"
		if in.Voice == "" {
			in.Voice = "Kore"
		}
		for _, t := range in.Tools {
			tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Schema, "behavior": "NON_BLOCKING"})
		}
		body := map[string]any{"model": GoogleModelName(c, model), "generationConfig": map[string]any{"responseModalities": []string{"AUDIO"}, "speechConfig": map[string]any{"voiceConfig": map[string]any{"prebuiltVoiceConfig": map[string]any{"voiceName": in.Voice}}}}, "inputAudioTranscription": map[string]any{}, "outputAudioTranscription": map[string]any{}}
		if in.Instructions != "" {
			body["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": in.Instructions}}}
		}
		if len(tools) > 0 {
			body["tools"] = []any{map[string]any{"functionDeclarations": tools}}
		}
		if len(in.History) > 0 && model != "gemini-live-1" {
			// Without this, gemini-3.8-live and gemini-4-live treat
			// clientContent as a turn to answer. gemini-live-1 rejects
			// setup.history_config and seeds history with turnComplete: false.
			body["historyConfig"] = map[string]any{"initialHistoryInClientContent": true}
		}
		setup = map[string]any{"setup": body}
	} else {
		if in.Voice == "" {
			in.Voice = "eve"
		}
		for _, t := range in.Tools {
			tools = append(tools, map[string]any{"type": "function", "name": t.Name, "description": t.Description, "parameters": t.Schema})
		}
		format := map[string]any{"type": "audio/pcm", "rate": 24000}
		setup = map[string]any{"type": "session.update", "session": map[string]any{"instructions": in.Instructions, "voice": in.Voice, "tools": tools, "turn_detection": map[string]any{"type": "server_vad"}, "audio": map[string]any{"input": map[string]any{"format": format, "transcription": map[string]any{"model": "grok-transcribe"}}, "output": map[string]any{"format": format}}}}
	}
	setupCtx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	if e := s.Setup(setupCtx, setup, ack); e != nil {
		// The setup deadline passing while the caller's context is live is a
		// provider that never acknowledged, not a cancellation.
		if ctx.Err() == nil && setupCtx.Err() != nil {
			return nil, realtime.Failf(realtime.ErrorTransport, "no setup acknowledgment within %v", setupTimeout)
		}
		return nil, e
	}
	if e := s.seedHistory(setupCtx, in.History); e != nil {
		s.Close()
		if ctx.Err() == nil && setupCtx.Err() != nil {
			return nil, realtime.Failf(realtime.ErrorTransport, "history not sent within %v", setupTimeout)
		}
		return nil, e
	}
	return s, nil
}

// The Google helpers below are package functions, not methods, so they stay
// out of the method sets of the public clients that embed *Client.

// DialGoogle opens a Gemini Live socket at c's endpoint with its
// credentials: a fresh Vertex token per call, or the API key. Failures are
// *realtime.Error and never carry a credential.
func DialGoogle(ctx context.Context, c *Client) (realtime.Connection, error) {
	if !c.google {
		return nil, realtime.Fail(realtime.ErrorUnsupported)
	}
	if c.vertex == nil && c.config.APIKey == "" && c.config.Endpoint == defaultEndpoint(true) {
		return nil, &realtime.Error{Category: realtime.ErrorAuthentication,
			Cause: fmt.Errorf("%w: set GEMINI_API_KEY or GOOGLE_API_KEY or Config.APIKey", llm.ErrNoAPIKey)}
	}
	headers := http.Header{}
	if c.vertex != nil {
		// A fresh token per Connect; the token source caches and refreshes.
		// Only an OAuth error code passes through, never the error's text.
		token, e := c.vertex.TokenSource.Token()
		if e != nil || !token.Valid() || token.AccessToken != strings.TrimSpace(token.AccessToken) {
			fail := &realtime.Error{Category: realtime.ErrorAuthentication, Cause: errors.New("vertex token source gave no usable token")}
			var retrieve *oauth2.RetrieveError
			if errors.As(e, &retrieve) {
				fail.Code = truncate(retrieve.ErrorCode, 128)
			}
			return nil, fail
		}
		headers.Set("Authorization", "Bearer "+token.AccessToken)
	} else {
		headers.Set("x-goog-api-key", c.config.APIKey)
	}
	return c.dial(ctx, c.config.Endpoint, headers)
}

func (c *Client) dial(ctx context.Context, endpoint string, headers http.Header) (realtime.Connection, error) {
	conn, e := c.config.Dial(ctx, endpoint, headers, c.config.Client)
	if e != nil {
		if _, ok := e.(*realtime.Error); ok {
			return nil, e
		}
		return nil, realtime.Fail(realtime.ErrorTransport)
	}
	if conn == nil {
		return nil, realtime.Failf(realtime.ErrorTransport, "dialer returned no connection")
	}
	return conn, nil
}

// GoogleModelName is the setup message's model resource name: models/NAME
// on the Gemini API, the project-scoped publisher model on Vertex.
func GoogleModelName(c *Client, model string) string {
	if c.vertex != nil {
		return "projects/" + c.vertex.Project + "/locations/" + c.vertex.Location + "/publishers/google/models/" + model
	}
	return "models/" + model
}

// VertexLocation is c's Vertex location, or empty on the Gemini API.
func VertexLocation(c *Client) string {
	if c.vertex == nil {
		return ""
	}
	return c.vertex.Location
}

// CredentialHash identifies c's destination and credential without
// revealing them: a SHA-256 hash of the endpoint and API key, or of the
// endpoint, project and location on Vertex, whose tokens rotate.
func CredentialHash(c *Client) string {
	parts := []string{c.config.Endpoint, c.config.APIKey}
	if c.vertex != nil {
		parts = []string{c.config.Endpoint, c.vertex.Project, c.vertex.Location}
	}
	b, _ := json.Marshal(parts)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// supportedModel reports the Live models whose wire protocol Dashi speaks.
// gemini-live-1, gemini-4-live, and gemini-3.8-live use BidiGenerateContent;
// gemini-live-duplex-1 uses the Live Interactions WebSocket API.
func supportedModel(google bool, model string) bool {
	if google {
		return model == "gemini-live-1" || model == "gemini-live-duplex-1" ||
			model == "gemini-4-live" || model == "gemini-3.8-live"
	}
	return model == "grok-voice-3.0"
}

// setupTimeout bounds the wait for the provider to acknowledge setup.
var setupTimeout = 20 * time.Second

func defaultEndpoint(google bool) string {
	if google {
		return "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	}
	return "wss://api.x.ai/v1/realtime"
}
func (c *Client) GoString() string { return c.String() }
