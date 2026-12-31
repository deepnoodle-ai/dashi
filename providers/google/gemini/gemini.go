// Package gemini implements Google's GenerateContent API with the Google GenAI
// SDK. Conversion is adapted from Dive's Google provider (65c393f),
// Apache-2.0.
//
// # Provider tools
//
// Provider tool constructors return a definition-only tool.Tool: Google runs it
// inside the model call, so it has no Executor and no hook sees its calls.
// Add it to a Runner with tool.List, or pass its Definition in llm.Input.Tools. A
// constructor returns an error only when its options can be invalid.
//
// Each options struct has a Provider field that binds the tool to one
// configured destination. Empty means "google". A tool without options
// (Google Search, URL context, code execution) bound to "google" is also
// accepted by the "google-vertex" destination, so the zero value also works
// with a Vertex client that uses the default provider name. Set Provider to
// the client's Provider() for a destination with a custom name.
package gemini

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"

	"github.com/deepnoodle-ai/dashi/catalog"
	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/providercontent"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// API identifies GenerateContent independently of a Google API-key
// destination.
const API = "google.generate_content"

// DefaultEndpoint uses v1beta for client function calling. Streaming selects
// the paired streamGenerateContent path while preserving this replay scope.
const DefaultEndpoint = "https://generativelanguage.googleapis.com/v1beta/models/{model}:generateContent"

// Config describes one Gemini API or Vertex destination. Model evidence must
// name its resolved model-specific endpoint, not the endpoint template.
type Config struct {
	Provider string
	// APIKey defaults to GEMINI_API_KEY, then GOOGLE_API_KEY, read only for the
	// "google" provider so the key never reaches another destination, and never
	// for Vertex. With no key for the public endpoint, New and Prepare still
	// succeed and Send fails before dispatch with an error wrapping
	// llm.ErrNoAPIKey.
	APIKey string
	// Vertex selects Google's Vertex AI backend. Project and Location are
	// resolved at construction. CredentialScope, used only with Vertex,
	// identifies the credential principal for private replay without
	// storing the credential itself; it defaults to "project:" + Project.
	Vertex          bool
	Project         string
	Location        string
	CredentialScope string
	Endpoint        string
	// Client supplies transport and timeout behavior. Redirects are
	// disabled; its transport must not retry requests internally. Its own
	// Timeout still applies. With a supplied Client and a nil Timeouts.Total,
	// Dashi adds no total bound, as for the other providers.
	Client           *http.Client
	Models           map[string]llm.ModelInfo
	CapabilityPolicy llm.CapabilityPolicy
	// Timeouts bounds this client's HTTP model calls. The zero value bounds
	// each call to fifteen minutes unless Client is set; an explicit zero Total
	// removes that bound.
	Timeouts llm.HTTPTimeouts
	// Retries controls how a failed model call is sent again within one
	// Send. The zero value uses the llm.HTTPRetries defaults.
	Retries llm.HTTPRetries
}

// Client owns model evidence and configuration, not per-call state.
type Client struct {
	config Config
	models map[string]llm.ModelInfo
	noKey  error
}

var _ llm.Client = (*Client)(nil)

// New validates the endpoint template and each supplied model's exact scope.
func New(config Config) (*Client, error) {
	defaultEndpoint := DefaultEndpoint
	defaultProvider := "google"
	if config.Vertex {
		if config.Project == "" {
			config.Project = os.Getenv("GOOGLE_CLOUD_PROJECT")
		}
		if config.Location == "" {
			config.Location = os.Getenv("GOOGLE_CLOUD_LOCATION")
		}
		if config.Location == "" {
			config.Location = os.Getenv("GOOGLE_CLOUD_REGION")
		}
		if config.Location == "" {
			config.Location = "global"
		}
		if config.APIKey != "" {
			return nil, errors.New("gemini: Vertex uses Application Default Credentials; remove APIKey")
		}
		if config.Project == "" {
			return nil, errors.New("gemini: Vertex requires a project: set Project or GOOGLE_CLOUD_PROJECT")
		}
		config.CredentialScope = cmp.Or(config.CredentialScope, "project:"+config.Project)
		defaultEndpoint = fmt.Sprintf(
			"https://%s/v1/projects/%s/locations/%s/publishers/google/models/{model}:generateContent",
			vertexHost(config.Location),
			url.PathEscape(config.Project),
			url.PathEscape(config.Location),
		)
		defaultProvider = "google-vertex"
	}
	if config.Endpoint == "" {
		config.Endpoint = defaultEndpoint
	}
	// The Gemini key is read only for the "google" destination, so a client
	// for another provider never sends it elsewhere.
	if !config.Vertex && config.APIKey == "" &&
		cmp.Or(config.Provider, defaultProvider) == "google" {
		config.APIKey = cmp.Or(
			os.Getenv("GEMINI_API_KEY"),
			os.Getenv("GOOGLE_API_KEY"),
		)
	}
	if config.Provider == "" {
		if config.Endpoint != defaultEndpoint {
			return nil, errors.New("gemini: custom endpoint requires provider identity")
		}
		config.Provider = defaultProvider
	}
	if !strings.Contains(config.Endpoint, "{model}:generateContent") {
		return nil, errors.New("gemini: endpoint must contain {model}:generateContent")
	}
	if _, _, err := sdkEndpoint(config.Endpoint, config.Vertex); err != nil {
		return nil, err
	}
	if config.Vertex {
		u, _ := url.Parse(config.Endpoint)
		scopePath := fmt.Sprintf(
			"/projects/%s/locations/%s/publishers/google/models/{model}:generateContent",
			url.PathEscape(config.Project),
			url.PathEscape(config.Location),
		)
		if !strings.HasSuffix(u.Path, scopePath) {
			return nil, errors.New("gemini: Vertex endpoint does not match project and location")
		}
		// Dashi attaches its own ADC token only on an https Vertex AI host,
		// so a mistyped endpoint never receives a cloud-platform token. The
		// default endpoint is built by Dashi, so it skips the check.
		if config.Client == nil && config.Endpoint != defaultEndpoint && (u.Scheme != "https" || !isVertexHost(u.Host)) {
			return nil, errors.New("gemini: Vertex endpoint outside an https Vertex AI host requires a Client")
		}
	}
	if !config.CapabilityPolicy.Valid() {
		return nil, errors.New("gemini: invalid capability policy")
	}
	if !providerhttp.ValidTimeouts(config.Timeouts) {
		return nil, errors.New("gemini: timeouts must be nonnegative")
	}
	if !providerhttp.ValidRetries(config.Retries) {
		return nil, errors.New("gemini: retry delays must be nonnegative")
	}
	if total := config.Timeouts.Total; total != nil {
		owned := *total
		config.Timeouts.Total = &owned
	}
	p := &Client{
		config: config,
		models: make(map[string]llm.ModelInfo, len(config.Models)),
		noKey: providerhttp.NoAPIKey(
			config.Provider,
			config.APIKey,
			!config.Vertex && config.Endpoint == DefaultEndpoint &&
				config.Client == nil,
			"GEMINI_API_KEY or GOOGLE_API_KEY",
		),
	}
	for model, info := range config.Models {
		if model == "" {
			return nil, errors.New("gemini: model name is required")
		}
		p.models[model] = info.Clone()
		if _, err := p.httpClient(model); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Provider returns the configured destination identity.
func (p *Client) Provider() string {
	return p.config.Provider
}

// API returns the GenerateContent wire format name.
func (*Client) API() string {
	return API
}

// ModelInfo returns independently owned model knowledge. Configured
// knowledge wins; otherwise the catalog supplies documented facts when the
// resolved endpoint is the public Gemini API, never for Vertex or a custom
// endpoint.
func (p *Client) ModelInfo(model string) (llm.ModelInfo, bool) {
	if info, ok := p.models[model]; ok {
		return info.Clone(), true
	}
	return catalog.Lookup(API, p.endpoint(model), model)
}

func (p *Client) endpoint(model string) string {
	return strings.ReplaceAll(p.config.Endpoint, "{model}", url.PathEscape(model))
}

func (p *Client) httpClient(model string) (providerhttp.Client, error) {
	models := map[string]llm.ModelInfo{}
	if info, ok := p.models[model]; ok {
		models[model] = info
	}
	credential := p.config.APIKey
	headers := make(http.Header)
	if p.config.Vertex {
		credential = p.config.CredentialScope
	} else {
		headers.Set("X-Goog-Api-Key", credential)
	}
	return providerhttp.NewClient(
		p.Provider(),
		API,
		p.endpoint(model),
		credential,
		p.config.Client,
		headers,
		models,
		p.config.CapabilityPolicy,
		p.config.Timeouts,
		p.config.Retries,
	)
}

// Prepare validates conversion, then captures the SDK's serialized body with
// an in-memory transport. Under the default capability policy, settings
// beyond known limits are fitted and recorded as warnings; unsupported content
// fails before real dispatch.
func (p *Client) Prepare(
	ctx context.Context,
	input llm.Input,
) (llm.Request, error) {
	if err := ctx.Err(); err != nil {
		return llm.Request{}, err
	}
	if err := input.Validate(); err != nil {
		return llm.Request{}, providerhttp.Failure(
			p.Provider(),
			llm.ErrorInvalidRequest,
			"%w",
			err,
		)
	}
	if !p.config.Vertex {
		_, version, _ := sdkEndpoint(p.config.Endpoint, false)
		if version == "v1" && hasClientFunctionCalls(input) {
			return llm.Request{}, providerhttp.Failure(
				p.Provider(),
				llm.ErrorUnsupported,
				"Gemini API v1 does not support client function calling; use a v1beta endpoint",
			)
		}
	}
	httpClient, err := p.httpClient(input.Model)
	if err != nil {
		return llm.Request{}, err
	}
	wire := codec{origin: httpClient.Origin(input.Model)}
	requested := input
	// generateContent has no tool search of its own: deferred tools go
	// in full and are reported in DeferLoadingIgnoredTools.
	input = providercontent.FitDeferLoading(input, llm.SupportUnsupported, nil)
	input, changes, err := providercontent.Adapt(input, wire.origin)
	if err != nil {
		return llm.Request{}, err
	}
	input, adjustments, err := httpClient.Fit(
		input,
		limits(input, httpClient),
		nil,
	)
	if err != nil {
		return llm.Request{}, err
	}
	contents, err := wire.encodeMessages(input.Messages)
	if err != nil {
		return llm.Request{}, err
	}
	body := map[string]any{"contents": contents}
	if input.System != "" {
		body["systemInstruction"] = map[string]any{
			"parts": []any{map[string]any{"text": input.System}},
		}
	}
	config := map[string]any{}
	if n := input.Settings.MaxTokens; n > 0 {
		config["maxOutputTokens"] = n
	}
	if t := input.Settings.Temperature; t != nil {
		config["temperature"] = *t
	}
	if len(input.OutputSchema) > 0 {
		config["responseMimeType"] = jsonMIMEType
		config["responseJsonSchema"] = input.OutputSchema
	}
	thinking := map[string]any{}
	if summary := input.Settings.ReasoningSummary; summary != nil {
		info, _ := p.ModelInfo(input.Model)
		if *summary || info.Capabilities.Features[llm.FeatureReasoningSummary] == llm.SupportSupported {
			thinking["includeThoughts"] = *summary
		}
	}
	if reasoning := input.Settings.Reasoning; reasoning != nil {
		// Effort and budget exclude each other, so this never sends both
		// fields, which Gemini 4 rejects with a 400.
		if reasoning.Effort != "" {
			thinking["thinkingLevel"] = reasoning.Effort
		} else {
			thinking["thinkingBudget"] = reasoning.BudgetTokens
		}
	}
	if len(thinking) > 0 {
		config["thinkingConfig"] = thinking
	}
	if len(config) > 0 {
		body["generationConfig"] = config
	}
	if input.Settings.ParallelTools != nil {
		return llm.Request{}, wire.unsupported("parallel tool setting; remove ParallelTools")
	}
	if len(input.Tools) > 0 {
		declarations := make([]any, 0, len(input.Tools))
		configs := make([]any, 0, len(input.Tools))
		for _, d := range input.Tools {
			if d.Kind == tool.KindProviderTool {
				if d.ProviderTool.Type == "fileSearch" &&
					!strings.Contains(p.config.Endpoint, "/v1beta/") {
					return llm.Request{}, wire.unsupported(
						"file search requires a v1beta endpoint",
					)
				}
				config, err := wire.providerTool(d)
				if err != nil {
					return llm.Request{}, err
				}
				configs = append(configs, config)
				continue
			}
			if raw := strings.TrimSpace(string(d.Schema)); !strings.HasPrefix(
				raw,
				"{",
			) {
				return llm.Request{}, wire.unsupported(
					"tool %q requires an object schema",
					d.Name,
				)
			}
			declarations = append(
				declarations,
				map[string]any{
					"name":                 d.Name,
					"description":          d.Description,
					"parametersJsonSchema": d.Schema,
				},
			)
		}
		if len(declarations) > 0 {
			configs = append(
				configs,
				map[string]any{
					"functionDeclarations": declarations,
				},
			)
		}
		body["tools"] = configs
	}
	if choice := input.Settings.ToolChoice; choice != nil {
		if choice.Mode == llm.ToolChoiceTool ||
			choice.Mode == llm.ToolChoiceAny {
			clientTools := false
			for _, definition := range input.Tools {
				if definition.Kind == tool.KindProviderTool {
					if choice.Mode == llm.ToolChoiceTool &&
						definition.Name == choice.Name {
						return llm.Request{}, wire.unsupported(
							"named choice of provider tool %q",
							choice.Name,
						)
					}
					continue
				}
				clientTools = true
			}
			if choice.Mode == llm.ToolChoiceAny && !clientTools {
				return llm.Request{}, wire.unsupported(
					"forced function calling requires a client tool",
				)
			}
		}
		calling := map[string]any{}
		switch choice.Mode {
		case llm.ToolChoiceAuto:
			calling["mode"] = "AUTO"
		case llm.ToolChoiceNone:
			calling["mode"] = "NONE"
		case llm.ToolChoiceAny:
			calling["mode"] = "ANY"
		case llm.ToolChoiceTool:
			calling["mode"] = "ANY"
			calling["allowedFunctionNames"] = []string{choice.Name}
		}
		body["toolConfig"] = map[string]any{"functionCallingConfig": calling}
	}
	info, known := p.ModelInfo(input.Model)
	unverified, err := info.Capabilities.Check(input, p.config.CapabilityPolicy)
	if err != nil {
		return llm.Request{}, providerhttp.Failure(
			p.Provider(),
			llm.ErrorUnsupported,
			"%w",
			err,
		)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return llm.Request{}, err
	}
	raw, err = p.sdkBody(ctx, input.Model, input.Stream, raw)
	if err != nil {
		return llm.Request{}, err
	}
	var evidence *llm.ModelInfo
	if known {
		evidence = &info
	}
	return llm.NewRequest(llm.RequestSnapshot{
		Origin:           wire.origin,
		Input:            requested,
		Effective:        input.Settings,
		Body:             raw,
		Adjustments:      adjustments,
		ContentChanges:   changes,
		ModelInfo:        evidence,
		CapabilityPolicy: p.config.CapabilityPolicy,
		Unverified:       unverified,
		DeferLoadingIgnoredTools: providercontent.DeferLoadingIgnored(
			requested,
			input,
		),
	})
}

// thinkingLevels are the thinkingConfig.thinkingLevel values the Gemini API
// accepts from some model. An effort is sent as the level of the same name;
// Fit narrows these to a known model's catalog reasoning_efforts
// (https://ai.google.dev/gemini-api/docs/generate-content/thinking).
var thinkingLevels = []string{"minimal", "low", "medium", "high", "xhigh"}

// apiLimits states what this Gemini encoding accepts from any model. It has
// no parallel tool control, since Gemini decides that itself. The API
// documents maxOutputTokens for every model and temperature as 0 to 2
// (https://ai.google.dev/api/generate-content).
var apiLimits = llm.Capabilities{
	Features: map[llm.Feature]llm.Support{
		llm.FeatureCitations:     llm.SupportUnsupported,
		llm.FeatureTaskBudget:    llm.SupportUnsupported,
		llm.FeatureMaxTokens:     llm.SupportSupported,
		llm.FeatureParallelTools: llm.SupportUnsupported,
		// Implicit caching has no request field and cannot be turned off.
		llm.FeaturePromptCache: llm.SupportUnsupported,
	},
	ReasoningEfforts: thinkingLevels,
	MaxTemperature:   2,
}

// limits adds the per-request thinking cap to apiLimits. Gemini counts
// thinking tokens against maxOutputTokens, so a budget at or above the
// effective output limit could leave no room for an answer; the budget is
// kept below it, as Messages requires.
func limits(
	input llm.Input,
	client providerhttp.Client,
) llm.Capabilities {
	info, _ := client.ModelInfo(input.Model)
	maxTokens := info.Capabilities.OutputAllowance(input.Settings.MaxTokens)
	api := apiLimits
	api.MaxReasoningBudget = max(maxTokens-1, 1)
	return api
}

func hasClientFunctionCalls(input llm.Input) bool {
	for _, definition := range input.Tools {
		if definition.Kind != tool.KindProviderTool {
			return true
		}
	}
	for _, message := range input.Messages {
		for _, part := range message.Content {
			if part.Kind == llm.ContentToolCall || part.Kind == llm.ContentToolResult {
				return true
			}
		}
	}
	return false
}

// Send uses the Google SDK and guards its final HTTP request against the
// frozen body. It sends the request again after a transient failure as
// Config.Retries allows (see llm.HTTPRetries); each try gets a fresh SDK
// client and guard. A sink observes provisional stream deltas; the final
// Result is authoritative. When a call fails after its request may have
// reached the provider, the result's stop kind is incomplete. A call that was
// definitely not sent, such as one cancelled before dispatch, has no stop
// kind.
func (p *Client) Send(ctx context.Context, call llm.Call) (llm.Result, error) {
	policy := providerhttp.CallPolicy{
		Timeouts: p.config.Timeouts,
		Retries:  p.config.Retries,
		Supplied: p.config.Client != nil,
	}
	return policy.Retry(ctx, call, p.send)
}

// send performs one dispatch of call for Send.
func (p *Client) send(
	ctx context.Context,
	call llm.Call,
) (result llm.Result, callErr error) {
	if p.noKey != nil {
		return providerhttp.NotSentResult(call.Request), p.noKey
	}
	prepared, sink := call.Request, call.Sink
	model := prepared.Input().Model
	httpClient, err := p.httpClient(model)
	if err != nil {
		return llm.Result{}, providerhttp.NotDispatched(
			p.Provider(),
			llm.ErrorInvalidRequest,
			"%w",
			err,
		)
	}
	wire := codec{
		origin: httpClient.Origin(model),
		media:  providerhttp.HasMedia(prepared.Input()),
	}
	result = llm.Result{
		Requested: llm.ModelRef{Provider: p.Provider(), Model: model},
		Message:   llm.Message{Role: llm.RoleAssistant},
	}
	defer func() {
		// Warnings ride on every result, including partial ones, so a failed
		// call still explains how its request differed from the input.
		result.Warnings = prepared.Warnings()
		// A stop kind marks a call that may have run, so only a call that was
		// definitely not sent carries none. sdkError marks a failure not sent
		// only when the guard never dispatched; an HTTP status, a connection
		// dropped after dispatch, or a response-start timeout keep a stop kind.
		if callErr != nil && sendStatusOf(callErr) != llm.SendStatusNotSent {
			result.Stop.Kind = llm.StopIncomplete
		}
	}()
	if prepared.Origin() != wire.origin {
		return result, providerhttp.NotDispatched(
			p.Provider(),
			llm.ErrorInvalidRequest,
			"prepared request belongs to another destination",
		)
	}
	client, guard, err := p.sdkClient(
		ctx,
		model,
		prepared.Input().Stream,
		prepared.Body(),
	)
	if err != nil {
		return result, providerhttp.NotDispatched(
			p.Provider(),
			llm.ErrorInvalidRequest,
			"%w",
			err,
		)
	}
	contents, config, err := sdkArguments(prepared.Body())
	if err != nil {
		return result, providerhttp.NotDispatched(
			p.Provider(),
			llm.ErrorInvalidRequest,
			"%w",
			err,
		)
	}
	if prepared.Input().Stream {
		var streamErr error
		live := sdkStream{sink: sink}
		for chunk, err := range client.Models.GenerateContentStream(
			ctx,
			sdkModel(model),
			contents,
			config,
		) {
			if err != nil {
				streamErr = sdkError(p.Provider(), err, guard.response(), wire.media)
				break
			}
			live.emit(chunk)
		}
		partial, parseErr := wire.readStream(
			ctx,
			io.NopCloser(bytes.NewReader(guard.responseBytes())),
			result,
			nil,
		)
		if streamErr != nil {
			// A call that was never sent has no response to assemble.
			if sendStatusOf(streamErr) == llm.SendStatusNotSent {
				return result, streamErr
			}
			return partial, streamErr
		}
		if err := providerhttp.Expired(p.Provider(), guard.rawBody()); err != nil {
			return partial, err
		}
		if parseErr == nil && len(prepared.Input().OutputSchema) > 0 {
			parseErr = validateOutput(p.Provider(), &partial, prepared.Input().OutputSchema)
		}
		return partial, parseErr
	}
	_, err = client.Models.GenerateContent(ctx, sdkModel(model), contents, config)
	if err != nil {
		return result, sdkError(p.Provider(), err, guard.response(), wire.media)
	}
	if err := providerhttp.Expired(p.Provider(), guard.rawBody()); err != nil {
		return result, err
	}
	result, err = wire.decode(guard.responseBytes(), result.Requested)
	if err == nil && len(prepared.Input().OutputSchema) > 0 {
		err = validateOutput(p.Provider(), &result, prepared.Input().OutputSchema)
	}
	return result, err
}

type codec struct {
	origin content.Origin
	// media reports whether the request being sent carries media, so errors
	// reported in its response body can be classified as media rejections.
	media bool
}

func (wire codec) unsupported(format string, args ...any) error {
	return providerhttp.Failure(
		wire.origin.Provider,
		llm.ErrorUnsupported,
		format,
		args...,
	)
}

// encodeMessages converts history to contents. Dashi records one user message
// per tool result, but Gemini wants the answers to all of a model turn's calls
// in the one content that follows it, with nothing else in there. So a turn's
// results are gathered in that content, and its other user content comes after.
func (wire codec) encodeMessages(messages []llm.Message) ([]any, error) {
	if len(messages) == 0 {
		return nil, wire.unsupported("at least one message is required")
	}
	var contents, answers, others []any
	endUserTurn := func() {
		if len(answers) > 0 {
			contents = append(contents, map[string]any{"role": "user", "parts": answers})
		}
		contents = append(contents, others...)
		answers, others = nil, nil
	}
	callNames := map[string]functionCallRef{}
	for _, message := range messages {
		if message.Role != llm.RoleUser && message.Role != llm.RoleAssistant {
			return nil, wire.unsupported("system or developer history; use Input.System")
		}
		if message.Role == llm.RoleAssistant {
			// Gemini requires every function call to be answered before
			// the next model turn.
			if len(callNames) != 0 {
				return nil, wire.unsupported("history has unanswered function calls")
			}
			endUserTurn()
		}
		parts := make([]any, 0, len(message.Content))
		for _, c := range message.Content {
			part, err := wire.encodeContent(c, message.Role, callNames)
			if err != nil {
				return nil, err
			}
			if c.Kind == llm.ContentToolResult {
				answers = append(answers, part)
				continue
			}
			parts = append(parts, part)
		}
		switch {
		case message.Role == llm.RoleAssistant:
			contents = append(contents, map[string]any{"role": "model", "parts": parts})
		case len(parts) > 0 || len(message.Content) == 0:
			others = append(others, map[string]any{"role": "user", "parts": parts})
		}
	}
	endUserTurn()
	if len(callNames) != 0 {
		return nil, wire.unsupported("history has unanswered function calls")
	}
	return contents, nil
}

type functionCallRef struct {
	name          string
	providerHasID bool
}

func (wire codec) encodeContent(
	c llm.Content,
	role llm.Role,
	names map[string]functionCallRef,
) (any, error) {
	if c.Opaque != nil {
		if role != llm.RoleAssistant ||
			c.Opaque.Origin != wire.origin ||
			c.Opaque.Unit != llm.OpaqueUnitContentBlock {
			return nil, wire.unsupported("opaque part from another destination")
		}
		return c.Opaque.Raw, nil
	}
	if c.Replay != nil {
		if role != llm.RoleAssistant ||
			c.Replay.Origin != wire.origin ||
			c.Replay.Unit != llm.OpaqueUnitContentBlock {
			return nil, wire.unsupported("replay part from another destination")
		}
		var saved partWire
		if err := providerhttp.Decode(c.Replay.Raw, &saved); err != nil {
			return nil, wire.unsupported("invalid replay part")
		}
		switch {
		case c.ProviderToolUse != nil && saved.ExecutableCode != nil:
			return c.Replay.Raw, nil
		case c.ProviderToolResult != nil && saved.CodeExecutionResult != nil:
			return c.Replay.Raw, nil
		case c.Block != nil &&
			c.Block.Text != nil &&
			saved.Text == c.Block.Text.Text:
			return c.Replay.Raw, nil
		case c.Reasoning != nil && saved.Thought && saved.Text == c.Reasoning.Text:
			return c.Replay.Raw, nil
		case c.ToolCall != nil &&
			saved.FunctionCall != nil &&
			saved.FunctionCall.Name == c.ToolCall.Name:
			if sameGeminiReplayArgs(c.Replay.Raw, c.ToolCall.Args) {
				if saved.FunctionCall.ID == "" {
					fields, ok := unsignedFunctionCallReplay(c.Replay.Raw, false)
					if !ok {
						// Preserve signed ID-less calls exactly. Their generated
						// canonical IDs pair Dashi's call and result, but do not
						// authorize modifying the signed provider part.
						names[c.ToolCall.ID] = functionCallRef{name: c.ToolCall.Name}
						return c.Replay.Raw, nil
					}
					call := fields["functionCall"].(map[string]any)
					call["id"] = c.ToolCall.ID
					names[c.ToolCall.ID] = functionCallRef{
						name:          c.ToolCall.Name,
						providerHasID: true,
					}
					return fields, nil
				}
				if saved.FunctionCall.ID == c.ToolCall.ID {
					names[c.ToolCall.ID] = functionCallRef{
						name:          c.ToolCall.Name,
						providerHasID: true,
					}
					return c.Replay.Raw, nil
				}
				if fields, ok := unsignedFunctionCallReplay(c.Replay.Raw, true); ok {
					call := fields["functionCall"].(map[string]any)
					call["id"] = c.ToolCall.ID
					names[c.ToolCall.ID] = functionCallRef{
						name:          c.ToolCall.Name,
						providerHasID: true,
					}
					return fields, nil
				}
			}
		}
		return nil, wire.unsupported("edited signed or private Gemini part; remove replay data to edit")
	}
	switch c.Kind {
	case llm.ContentBlock:
		switch b := c.Block; b.Kind {
		case content.KindText:
			if len(b.Text.Citations) != 0 {
				return nil, wire.unsupported("text citations")
			}
			return map[string]any{"text": b.Text.Text}, nil
		case content.KindImage, content.KindDocument, content.KindAudio, content.KindVideo:
			return wire.encodeMediaPart(*b, false)
		}
	case llm.ContentReasoning:
		return nil, wire.unsupported("reasoning requires its signed Gemini part")
	case llm.ContentToolCall:
		if role != llm.RoleAssistant {
			return nil, wire.unsupported("tool call outside model message")
		}
		var args map[string]any
		if err := json.Unmarshal(c.ToolCall.Args, &args); err != nil || args == nil {
			return nil, wire.unsupported("tool arguments require a JSON object")
		}
		names[c.ToolCall.ID] = functionCallRef{
			name:          c.ToolCall.Name,
			providerHasID: true,
		}
		// A call without its own Gemini part, from another destination or
		// edited, carries Google's skip value. Without it, Gemini 3 models
		// refuse history whose current turn holds an unsigned call.
		return map[string]any{
			"functionCall": map[string]any{
				"id":   c.ToolCall.ID,
				"name": c.ToolCall.Name,
				"args": args,
			},
			"thoughtSignature": skipSignature,
		}, nil
	case llm.ContentToolResult:
		ref, ok := names[c.ToolResult.CallID]
		if role != llm.RoleUser || !ok {
			return nil, wire.unsupported("tool result requires an earlier model call")
		}
		var output []string
		var parts []any
		for _, b := range c.ToolResult.Output.Content {
			switch b.Kind {
			case content.KindText:
				if len(b.Text.Citations) != 0 {
					return nil, wire.unsupported("citations in tool result")
				}
				output = append(output, b.Text.Text)
			case content.KindImage, content.KindDocument, content.KindAudio, content.KindVideo:
				part, err := wire.encodeMediaPart(b, true)
				if err != nil {
					return nil, err
				}
				parts = append(parts, part)
			default:
				return nil, wire.unsupported("tool result content kind %q", b.Kind)
			}
		}
		key := "output"
		if c.ToolResult.IsError {
			key = "error"
		}
		delete(names, c.ToolResult.CallID)
		response := map[string]any{
			"name":     ref.name,
			"response": map[string]any{key: strings.Join(output, "\n\n")},
		}
		if len(parts) > 0 {
			response["parts"] = parts
		}
		if ref.providerHasID {
			response["id"] = c.ToolResult.CallID
		}
		return map[string]any{"functionResponse": response}, nil
	}
	return nil, wire.unsupported("content kind %q", c.Kind)
}

func (wire codec) encodeMediaPart(b content.Block, includeDisplayName bool) (map[string]any, error) {
	var source content.Source
	var title string
	switch b.Kind {
	case content.KindImage:
		source = b.Image.Source
		if b.Image.Detail != "" {
			return nil, wire.unsupported("image detail")
		}
	case content.KindDocument:
		source = b.Document.Source
		title = b.Document.Title
	case content.KindAudio:
		source = b.Audio.Source
	case content.KindVideo:
		source = b.Video.Source
	default:
		return nil, wire.unsupported("content kind %q", b.Kind)
	}
	switch {
	case source.Data != nil:
		inline := map[string]any{
			"mimeType": source.MIMEType,
			"data":     base64.StdEncoding.EncodeToString(source.Data),
		}
		if includeDisplayName && title != "" {
			inline["displayName"] = title
		}
		return map[string]any{"inlineData": inline}, nil
	case source.URI != "":
		if source.MIMEType == "" {
			return nil, wire.unsupported("Gemini file URI requires MIME type")
		}
		fileData := map[string]any{
			"mimeType": source.MIMEType,
			"fileUri":  source.URI,
		}
		if includeDisplayName && title != "" {
			fileData["displayName"] = title
		}
		return map[string]any{"fileData": fileData}, nil
	case source.URL != "":
		fileData := map[string]any{
			"fileUri": source.URL,
		}
		if source.MIMEType != "" {
			fileData["mimeType"] = source.MIMEType
		}
		if includeDisplayName && title != "" {
			fileData["displayName"] = title
		}
		return map[string]any{"fileData": fileData}, nil
	default:
		return nil, wire.unsupported("Gemini file ID requires its URI")
	}
}

// Only an unsigned, fully understood function call can carry an edited ID.
// Signatures and unfamiliar fields may depend on its original value.
func unsignedFunctionCallReplay(
	raw json.RawMessage,
	requireID bool,
) (map[string]any, bool) {
	var fields map[string]any
	if providerhttp.Decode(raw, &fields) != nil || len(fields) != 1 {
		return nil, false
	}
	call, ok := fields["functionCall"].(map[string]any)
	if !ok {
		return nil, false
	}
	for key := range call {
		if key != "id" && key != "name" && key != "args" {
			return nil, false
		}
	}
	if id, exists := call["id"]; exists {
		if _, ok := id.(string); !ok {
			return nil, false
		}
	} else if requireID {
		return nil, false
	}
	if _, ok := call["name"].(string); !ok {
		return nil, false
	}
	// Gemini omits args, or sends null, for a call with no arguments.
	if args := call["args"]; args != nil {
		if _, ok := args.(map[string]any); !ok {
			return nil, false
		}
	}
	return fields, true
}

// savedArgs reads a saved functionCall's args. Gemini omits them, or sends
// null, for a call with no arguments, which decodes as an empty object.
func savedArgs(raw json.RawMessage) json.RawMessage {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 ||
		string(trimmed) == "null" {
		return json.RawMessage(`{}`)
	}
	return raw
}

func sameGeminiReplayArgs(raw, args json.RawMessage) bool {
	var outer map[string]json.RawMessage
	var call map[string]json.RawMessage
	var original, current any
	return json.Unmarshal(raw, &outer) == nil &&
		json.Unmarshal(outer["functionCall"], &call) == nil &&
		providerhttp.Decode(savedArgs(call["args"]), &original) == nil &&
		providerhttp.Decode(args, &current) == nil &&
		reflect.DeepEqual(original, current)
}

// sendStatusOf returns the send status err records. An error that is not an
// *llm.Error records none, so the request may have been sent.
func sendStatusOf(err error) llm.SendStatus {
	if failure, ok := errors.AsType[*llm.Error](err); ok {
		return failure.SendStatus
	}
	return llm.SendStatusUnknown
}
