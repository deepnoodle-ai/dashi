// Package live implements OpenAI's GPT-Live full-duplex voice and delegation
// API over WebSockets (wss://api.openai.com/v1/live/sessions).
//
// Supported models are gpt-live-1.2 (DefaultModel), gpt-live-1.1, and
// gpt-live-1 (deprecated). Audio uses one format for both input and output:
// mono 16-bit signed little-endian PCM (pcm_s16le) at 24000 Hz (default) or
// 16000 Hz. G.711 audio/pcmu and audio/pcma are not exposed because
// realtime.Command.Validate currently requires 16-bit (even-byte) audio frames.
// GPT-Live-1.2 live video input is WebRTC-only and is not available over
// WebSockets.
//
// Over WebSockets, callers should stream continuous audio (or zero-PCM silence
// chunks during pauses) so full-duplex inference keeps advancing. Closing a
// session sends session.close so OpenAI can finalize duration billing cleanly.
//
// Use Connect for client delegation with default options, or ConnectWithOptions
// to configure reply timing (SpeechEagerness), client delegation options,
// managed Responses delegation (including IncludeInputAudio), session storage,
// or startup developer messages.
package live

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/realtimewire"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/realtime"
)

const (
	// DefaultModel is the GPT-Live model used when realtime.Config.Model is empty.
	DefaultModel = "gpt-live-1.2"
	// DefaultEndpoint is OpenAI's primary WebSocket endpoint for GPT-Live sessions.
	DefaultEndpoint = "wss://api.openai.com/v1/live/sessions"
	// DefaultVoice is the output voice used when realtime.Config.Voice is empty.
	DefaultVoice = "marin"
	// ClientDelegationToolName is the ToolCall.Name emitted for client
	// delegation requests (session.delegation.created with target "client").
	ClientDelegationToolName = "delegate"
)

// maxInputMessages is OpenAI's documented limit on messages in session.input.
const maxInputMessages = 128

// setupTimeout bounds how long Connect waits for OpenAI's session.started ack.
var setupTimeout = 20 * time.Second

// closeWriteTimeout bounds the best-effort session.close write during Close.
var closeWriteTimeout = 250 * time.Millisecond

// DelegationType selects which backend handles delegated reasoning and tools.
type DelegationType string

const (
	// DelegationTypeClient hands delegated tasks to the application via
	// session.delegation.created events.
	DelegationTypeClient DelegationType = "client"
	// DelegationTypeResponses lets OpenAI run a managed Responses API backend
	// for the session.
	DelegationTypeResponses DelegationType = "responses"
)

// SpeechEagerness controls how quickly GPT-Live starts replying during a pause.
type SpeechEagerness string

const (
	// SpeechEagernessLow gives callers more time to finish before replying.
	SpeechEagernessLow SpeechEagerness = "low"
	// SpeechEagernessMedium is OpenAI's default reply timing when omitted.
	SpeechEagernessMedium SpeechEagerness = "medium"
	// SpeechEagernessHigh encourages earlier replies during pauses.
	SpeechEagernessHigh SpeechEagerness = "high"
)

// Config configures a GPT-Live client.
type Config struct {
	// APIKey authenticates with OpenAI. When empty and Endpoint is empty or
	// DefaultEndpoint, New reads OPENAI_API_KEY from the environment. Custom
	// endpoints never read OPENAI_API_KEY so credentials never reach another
	// destination.
	APIKey, Endpoint string
	// Client supplies optional HTTP transport settings for the WebSocket dial.
	Client *http.Client
	// Dial overrides the WebSocket dialer, primarily for tests.
	Dial realtime.DialFunc
}

// Options configures GPT-Live-specific session settings for ConnectWithOptions.
// Its zero value uses client delegation, default speech eagerness ("medium"),
// and Store disabled.
type Options struct {
	// Delegation selects client delegation (default when nil) or managed
	// Responses delegation.
	Delegation *DelegationOptions
	// SpeechEagerness sets session.speech_eagerness ("low", "medium", or
	// "high"). Empty omits the field and uses OpenAI's default ("medium").
	SpeechEagerness SpeechEagerness
	// Store requests that OpenAI store the session recording for later forking.
	// Defaults to false.
	Store bool
	// DeveloperInput appends developer-role text messages to session.input at
	// startup, for example greeting instructions to speak before the caller.
	DeveloperInput []string
}

// DelegationOptions configures GPT-Live task delegation.
type DelegationOptions struct {
	// Type selects DelegationTypeClient (default when empty) or
	// DelegationTypeResponses.
	Type DelegationType
	// AcknowledgementDelayMS sets delegation.acknowledgement_delay_ms for
	// client delegation, giving the application time to send a quiet update
	// before GPT-Live speaks an automatic acknowledgement.
	AcknowledgementDelayMS *int
	// Responses configures the managed Responses backend when Type is
	// DelegationTypeResponses.
	Responses *ResponsesDelegation
}

// ResponsesDelegation configures OpenAI's managed Responses backend under
// session.delegation.responses.
type ResponsesDelegation struct {
	// Model is the backend model ID (required, for example "gpt-6-luna").
	Model string
	// Instructions sets the backend prompt.
	Instructions string
	// Tools adds raw Responses API tool objects (such as hosted tools like
	// {"type": "web_search"}, file_search, code_interpreter, or MCP configs)
	// alongside any function tools declared in realtime.Config.Tools.
	Tools []map[string]any
	// ToolChoice sets delegation.responses.tool_choice ("auto", "required",
	// "none", or an object selecting a named tool).
	ToolChoice any
	// ParallelToolCalls sets delegation.responses.parallel_tool_calls.
	ParallelToolCalls *bool
	// MaxOutputTokens sets delegation.responses.max_output_tokens (at least 16
	// when positive).
	MaxOutputTokens int
	// ServiceTier sets delegation.responses.service_tier (for example "auto",
	// "default", "flex", or "priority").
	ServiceTier string
	// ReasoningEffort sets delegation.responses.reasoning.effort (for example
	// "low", "medium", or "high").
	ReasoningEffort string
	// IncludeInputAudio sets delegation.responses.include_input_audio so each
	// delegated request includes up to 15 seconds of audio from the caller's
	// latest turn alongside the transcript. Requires an audio-capable backend
	// model. Defaults to false.
	IncludeInputAudio bool
}

// Client opens GPT-Live sessions against one configured endpoint.
type Client struct {
	config Config
}

var _ realtime.Client = (*Client)(nil)

// New validates config and returns a GPT-Live client.
func New(config Config) (*Client, error) {
	if config.Endpoint == "" {
		config.Endpoint = DefaultEndpoint
	}
	if !validEndpoint(config.Endpoint) {
		return nil, realtime.Fail(realtime.ErrorInvalidRequest)
	}
	if config.APIKey == "" && config.Endpoint == DefaultEndpoint {
		config.APIKey = os.Getenv("OPENAI_API_KEY")
	}
	if config.APIKey != strings.TrimSpace(config.APIKey) {
		return nil, realtime.Fail(realtime.ErrorInvalidRequest)
	}
	if config.Dial == nil {
		config.Dial = realtimewire.Dial
	}
	return &Client{config: config}, nil
}

func (c *Client) String() string   { return "openai/live.Client{credentials redacted}" }
func (c *Client) GoString() string { return c.String() }

// Connect opens a GPT-Live session with default options (client delegation,
// Store false).
func (c *Client) Connect(ctx context.Context, cfg realtime.Config) (realtime.Session, error) {
	return c.ConnectWithOptions(ctx, cfg, Options{})
}

// ConnectWithOptions opens a GPT-Live session with explicit GPT-Live options.
func (c *Client) ConnectWithOptions(ctx context.Context, cfg realtime.Config, opts Options) (realtime.Session, error) {
	if ctx.Err() != nil {
		return nil, realtime.Fail(realtime.ErrorCanceled)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	mode, allowedTools, err := validateOptions(cfg, opts)
	if err != nil {
		return nil, err
	}
	if c.config.APIKey == "" && c.config.Endpoint == DefaultEndpoint {
		return nil, &realtime.Error{
			Category: realtime.ErrorAuthentication,
			Cause:    fmt.Errorf("%w: set OPENAI_API_KEY or Config.APIKey", llm.ErrNoAPIKey),
		}
	}
	model := cfg.Model
	if model == "" {
		model = DefaultModel
	}
	if !supportedModel(model) {
		return nil, realtime.Failf(realtime.ErrorUnsupported, "openai live supports gpt-live-1.2, gpt-live-1.1, and gpt-live-1, not %q", model)
	}
	format, err := resolveAudioFormat(cfg.InputFormat, cfg.OutputFormat)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	if c.config.APIKey != "" {
		headers.Set("Authorization", "Bearer "+c.config.APIKey)
	}
	conn, err := c.dial(ctx, headers)
	if err != nil {
		return nil, err
	}
	info := realtime.SessionInfo{
		Provider:                "openai",
		Model:                   model,
		InputFormat:             format,
		OutputFormat:            format,
		NeedsResponseAfterTools: mode == DelegationTypeResponses,
	}
	s := newSession(ctx, conn, info, mode, allowedTools)
	setupCtx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	if err := s.setup(setupCtx, buildSessionStart(model, format, cfg, opts, mode)); err != nil {
		if ctx.Err() == nil && setupCtx.Err() != nil {
			return nil, realtime.Failf(realtime.ErrorTransport, "no session.started acknowledgment within %v", setupTimeout)
		}
		return nil, err
	}
	return s, nil
}

func (c *Client) dial(ctx context.Context, headers http.Header) (realtime.Connection, error) {
	conn, err := c.config.Dial(ctx, c.config.Endpoint, headers, c.config.Client)
	if err != nil {
		if _, ok := err.(*realtime.Error); ok {
			return nil, err
		}
		return nil, realtime.Fail(realtime.ErrorTransport)
	}
	if conn == nil {
		return nil, realtime.Failf(realtime.ErrorTransport, "dialer returned no connection")
	}
	return conn, nil
}

func validEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Host != "" && u.Scheme == "wss" && u.User == nil && u.Fragment == "" && u.RawQuery == ""
}

func supportedModel(model string) bool {
	return model == "gpt-live-1.2" || model == "gpt-live-1.1" || model == "gpt-live-1"
}

func resolveAudioFormat(in, out content.AudioFormat) (content.AudioFormat, error) {
	zero := content.AudioFormat{}
	format := content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 1}
	switch {
	case in == zero && out == zero:
		return format, nil
	case in != zero && out != zero:
		if in != out {
			return zero, realtime.Failf(realtime.ErrorUnsupported, "openai live requires matching input and output audio formats")
		}
		format = in
	case in != zero:
		format = in
	default:
		format = out
	}
	if format.Encoding != "pcm_s16le" || format.Channels != 1 || (format.SampleRateHz != 24000 && format.SampleRateHz != 16000) {
		return zero, realtime.Failf(realtime.ErrorUnsupported, "openai live supports mono pcm_s16le at 24000 or 16000 Hz")
	}
	return format, nil
}

func validateOptions(cfg realtime.Config, opts Options) (DelegationType, map[string]bool, error) {
	if len(cfg.History)+len(opts.DeveloperInput) > maxInputMessages {
		return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "startup input has %d messages, over the limit of %d", len(cfg.History)+len(opts.DeveloperInput), maxInputMessages)
	}
	totalInputBytes := 0
	for _, h := range cfg.History {
		totalInputBytes += len(h.Text)
	}
	for i, msg := range opts.DeveloperInput {
		if msg == "" {
			return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "developer input %d is empty", i)
		}
		totalInputBytes += len(msg)
	}
	if totalInputBytes > realtime.MaxHistoryBytes {
		return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "startup input is %d bytes, over the limit of %d", totalInputBytes, realtime.MaxHistoryBytes)
	}
	switch opts.SpeechEagerness {
	case "", SpeechEagernessLow, SpeechEagernessMedium, SpeechEagernessHigh:
	default:
		return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "unknown speech eagerness %q", opts.SpeechEagerness)
	}

	mode := DelegationTypeClient
	var del *DelegationOptions
	if opts.Delegation != nil {
		del = opts.Delegation
		if del.Type != "" {
			mode = del.Type
		}
	}
	allowed := map[string]bool{}
	switch mode {
	case DelegationTypeClient:
		if del != nil {
			if del.Responses != nil {
				return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses delegation config requires DelegationTypeResponses")
			}
			if del.AcknowledgementDelayMS != nil && *del.AcknowledgementDelayMS < 0 {
				return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "acknowledgement_delay_ms must not be negative")
			}
		}
		if len(cfg.Tools) > 0 {
			return "", nil, realtime.Failf(realtime.ErrorUnsupported, "client delegation does not accept Config.Tools; use Responses delegation or run tools in your backend on delegation events")
		}
		return mode, allowed, nil

	case DelegationTypeResponses:
		if del == nil || del.Responses == nil {
			return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses delegation requires Responses configuration")
		}
		if del.AcknowledgementDelayMS != nil {
			return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "acknowledgement_delay_ms applies only to client delegation")
		}
		r := del.Responses
		if r.Model == "" || r.Model != strings.TrimSpace(r.Model) || len(r.Model) > 256 {
			return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses delegation requires a valid backend model")
		}
		maxInstructions := cfg.MaxInstructionBytes
		if maxInstructions == 0 {
			maxInstructions = realtime.DefaultMaxInstructionBytes
		}
		if len(r.Instructions) > maxInstructions {
			return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses instructions are %d bytes, over the limit of %d", len(r.Instructions), maxInstructions)
		}
		if r.MaxOutputTokens < 0 || (r.MaxOutputTokens > 0 && r.MaxOutputTokens < 16) {
			return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses max_output_tokens must be at least 16 when set")
		}
		if r.ServiceTier != strings.TrimSpace(r.ServiceTier) || len(r.ServiceTier) > 64 {
			return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "invalid responses service_tier")
		}
		if r.ReasoningEffort != strings.TrimSpace(r.ReasoningEffort) || len(r.ReasoningEffort) > 64 {
			return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "invalid responses reasoning effort")
		}
		maxTools := cfg.MaxTools
		if maxTools == 0 {
			maxTools = realtime.DefaultMaxTools
		}
		if len(cfg.Tools)+len(r.Tools) > maxTools {
			return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "%d tools, over the limit of %d", len(cfg.Tools)+len(r.Tools), maxTools)
		}
		for _, t := range cfg.Tools {
			allowed[t.Name] = true
		}
		for i, rawTool := range r.Tools {
			if rawTool == nil {
				return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses tool %d is nil", i)
			}
			kind, _ := rawTool["type"].(string)
			if kind == "" {
				return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses tool %d requires a type", i)
			}
			if kind == "function" {
				name, _ := rawTool["name"].(string)
				if name == "" || len(name) > 256 {
					return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses function tool %d requires a valid name", i)
				}
				if allowed[name] {
					return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "duplicate function tool %q", name)
				}
				allowed[name] = true
			}
			if _, err := json.Marshal(rawTool); err != nil {
				return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses tool %d is not JSON-serializable", i)
			}
		}
		if r.ToolChoice != nil {
			switch v := r.ToolChoice.(type) {
			case string:
				if v == "" || v != strings.TrimSpace(v) {
					return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "invalid responses tool_choice")
				}
			case map[string]any:
				if len(v) == 0 {
					return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses tool_choice object must not be empty")
				}
				if _, err := json.Marshal(v); err != nil {
					return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses tool_choice is not JSON-serializable")
				}
			default:
				return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "responses tool_choice must be a string or object")
			}
		}
		return mode, allowed, nil

	default:
		return "", nil, realtime.Failf(realtime.ErrorInvalidRequest, "unknown delegation type %q", mode)
	}
}

func buildSessionStart(model string, format content.AudioFormat, cfg realtime.Config, opts Options, mode DelegationType) map[string]any {
	voice := cfg.Voice
	if voice == "" {
		voice = DefaultVoice
	}
	sess := map[string]any{
		"model": model,
		"audio": map[string]any{
			"format": map[string]any{
				"type": "audio/pcm",
				"rate": format.SampleRateHz,
			},
			"output": map[string]any{
				"voice": voice,
			},
		},
		"store": opts.Store,
	}
	if cfg.Instructions != "" {
		sess["instructions"] = cfg.Instructions
	}
	if opts.SpeechEagerness != "" {
		sess["speech_eagerness"] = string(opts.SpeechEagerness)
	}
	if len(cfg.History) > 0 || len(opts.DeveloperInput) > 0 {
		items := make([]any, 0, len(cfg.History)+len(opts.DeveloperInput))
		for _, h := range cfg.History {
			role, partType := "user", "input_text"
			if h.Speaker == realtime.SpeakerAssistant {
				role, partType = "assistant", "output_text"
			}
			items = append(items, map[string]any{
				"type": "message",
				"role": role,
				"content": []any{map[string]any{
					"type": partType,
					"text": h.Text,
				}},
			})
		}
		for _, text := range opts.DeveloperInput {
			items = append(items, map[string]any{
				"type": "message",
				"role": "developer",
				"content": []any{map[string]any{
					"type": "input_text",
					"text": text,
				}},
			})
		}
		sess["input"] = items
	}
	if mode == DelegationTypeResponses {
		r := opts.Delegation.Responses
		respCfg := map[string]any{
			"model": r.Model,
		}
		if r.Instructions != "" {
			respCfg["instructions"] = r.Instructions
		}
		if len(cfg.Tools) > 0 || len(r.Tools) > 0 {
			tools := make([]any, 0, len(cfg.Tools)+len(r.Tools))
			for _, t := range cfg.Tools {
				// Explicit non-strict mode preserves caller schemas unchanged.
				tools = append(tools, map[string]any{
					"type":        "function",
					"name":        t.Name,
					"description": t.Description,
					"parameters":  json.RawMessage(t.Schema),
					"strict":      false,
				})
			}
			for _, rawTool := range r.Tools {
				tools = append(tools, maps.Clone(rawTool))
			}
			respCfg["tools"] = tools
		}
		if r.ToolChoice != nil {
			if m, ok := r.ToolChoice.(map[string]any); ok {
				respCfg["tool_choice"] = maps.Clone(m)
			} else {
				respCfg["tool_choice"] = r.ToolChoice
			}
		}
		if r.ParallelToolCalls != nil {
			respCfg["parallel_tool_calls"] = *r.ParallelToolCalls
		}
		if r.MaxOutputTokens > 0 {
			respCfg["max_output_tokens"] = r.MaxOutputTokens
		}
		if r.ServiceTier != "" {
			respCfg["service_tier"] = r.ServiceTier
		}
		if r.ReasoningEffort != "" {
			respCfg["reasoning"] = map[string]any{
				"effort": r.ReasoningEffort,
			}
		}
		if r.IncludeInputAudio {
			respCfg["include_input_audio"] = true
		}
		sess["delegation"] = map[string]any{
			"type":      string(DelegationTypeResponses),
			"responses": respCfg,
		}
	} else {
		delCfg := map[string]any{
			"type": string(DelegationTypeClient),
		}
		if opts.Delegation != nil && opts.Delegation.AcknowledgementDelayMS != nil {
			delCfg["acknowledgement_delay_ms"] = *opts.Delegation.AcknowledgementDelayMS
		}
		sess["delegation"] = delCfg
	}
	return map[string]any{
		"type":     "session.start",
		"event_id": "event_start",
		"session":  sess,
	}
}
