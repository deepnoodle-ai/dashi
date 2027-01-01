// Package responses implements the Responses API. Encoding, usage
// normalization,
// and replay handling are adapted from Dive's OpenAI provider (65c393f),
// Apache-2.0. Provider wire objects stay outside Dashi's public model types.
//
// # Provider tools
//
// Provider tool constructors return a definition-only tool.Tool: OpenAI runs it
// inside the model call, so it has no Executor and no hook sees its calls.
// Add it to a Runner with tool.List, or pass its Definition in llm.Input.Tools. A
// constructor returns an error only when its options can be invalid. These
// tools are bound to the destination named "openai", the default
// Config.Provider; destinations with other names do not accept them.
package responses

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"mime"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/outputschema"
	"github.com/deepnoodle-ai/dashi/internal/providercontent"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/internal/toolsearch"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// API identifies the wire format independently of provider identity.
const API = "openai.responses"

const openAIEndpoint = "https://api.openai.com/v1/responses"

// USEndpoint is OpenAI's U.S. data residency endpoint. Set it as
// Config.Endpoint to have OpenAI process requests in the United States. The
// API key's project must have data residency on. OpenAI serves only some
// models there and adds a surcharge for the newer ones, which the catalog's
// prices for this endpoint include.
const USEndpoint = "https://us.api.openai.com/v1/responses"

// xaiEndpoint and xaiUSEndpoint are xAI's public Responses endpoints.
const (
	xaiEndpoint   = "https://api.x.ai/v1/responses"
	xaiUSEndpoint = "https://us.api.grok.com/v1/responses"
)

// isOpenAI reports whether endpoint is one of OpenAI's own.
func isOpenAI(endpoint string) bool {
	return endpoint == openAIEndpoint || endpoint == USEndpoint
}

// isXAI reports whether endpoint is one of xAI's own.
func isXAI(endpoint string) bool {
	return endpoint == xaiEndpoint || endpoint == xaiUSEndpoint
}

// Config describes one destination using the Responses API format.
type Config struct {
	// Provider is the application's stable name for this destination. It
	// defaults to "openai" for OpenAI's public endpoint and USEndpoint; custom
	// endpoints require an explicit name. Under the name "openai", any endpoint gets
	// the system prompt as the first developer message, not instructions.
	Provider string

	// APIKey defaults to OPENAI_API_KEY, read only when Provider is "openai"
	// so the key never reaches another destination. With no key
	// for the public endpoint or USEndpoint, New and Prepare still succeed and Send fails
	// before dispatch with an error wrapping llm.ErrNoAPIKey.
	APIKey string

	// Endpoint defaults to the public API URL. Use USEndpoint for OpenAI's
	// U.S. data residency.
	Endpoint string

	// Client is shared and supplies transport and timeout behavior. Redirects
	// are disabled; its transport must not retry requests internally.
	Client *http.Client
	// Timeouts bounds this client's HTTP model calls.
	Timeouts llm.HTTPTimeouts
	// Retries controls how a failed model call is sent again within one
	// Send. The zero value uses the llm.HTTPRetries defaults.
	Retries llm.HTTPRetries

	// Models supplies evidence for this API and endpoint, keyed by exact model
	// ID. New validates scope and snapshots these values. An entry replaces
	// the catalog's for that model; the catalog applies only to the public
	// endpoint and USEndpoint.
	Models map[string]llm.ModelInfo

	// CapabilityPolicy defaults to adjust: unknown features are sent and
	// recorded, and values beyond known limits are fitted with a warning.
	// CapabilityStrict rejects both instead.
	CapabilityPolicy llm.CapabilityPolicy
}

// Client implements llm.Client for a configured Responses destination.
// It holds no per-call state and is safe for concurrent calls. Model knowledge
// is owned; the configured HTTP client and transport remain shared.
type Client struct {
	client providerhttp.Client
	// searchNeedsReasoning is set for Meta, whose tool search fails with
	// reasoning effort none; such a request sends deferred tools in full.
	searchNeedsReasoning bool
}

var _ llm.Client = (*Client)(nil)

// New snapshots configuration. Custom endpoints require a provider identity.
// Sharing a name never authorizes replay across endpoints or credentials.
func New(config Config) (*Client, error) {
	if config.Endpoint == "" {
		config.Endpoint = openAIEndpoint
	}
	public := isOpenAI(config.Endpoint) && config.Client == nil
	if config.Provider == "" {
		if !isOpenAI(config.Endpoint) {
			return nil, errors.New("responses: custom endpoint requires provider identity")
		}
		config.Provider = "openai"
	}
	// The openai key is read only for the openai destination, so a
	// client for another provider never sends it elsewhere.
	if config.APIKey == "" && config.Provider == "openai" {
		config.APIKey = os.Getenv("OPENAI_API_KEY")
	}
	// No key sends no Authorization header, so a custom client's transport
	// can authenticate the request itself, as a request signer does.
	headers := http.Header{}
	if config.APIKey != "" {
		headers.Set("Authorization", "Bearer "+config.APIKey)
	}
	client, err := providerhttp.NewClient(
		config.Provider,
		API,
		config.Endpoint,
		config.APIKey,
		config.Client,
		headers,
		config.Models,
		config.CapabilityPolicy,
		config.Timeouts,
		config.Retries,
	)
	if err != nil {
		return nil, err
	}
	client.Classify = providerhttp.OpenAIReason
	client.NoKey = providerhttp.NoAPIKey(
		config.Provider,
		config.APIKey,
		public,
		"OPENAI_API_KEY",
	)
	// xAI's tool search is for alpha users only (403) and Bedrock
	// documents none, so their deferred tools always go to Dashi's
	// search, whatever configured model knowledge claims. xAI's endpoints
	// count as Grok under any provider name.
	if config.Provider != "grok" && config.Provider != "bedrock" &&
		!isXAI(config.Endpoint) {
		client.CanDefer = canDefer
	}
	return &Client{
		client:               client,
		searchNeedsReasoning: config.Provider == "meta",
	}, nil
}

// Provider identifies the configured destination in model references and
// errors.
func (p *Client) Provider() string {
	return p.client.Provider
}

// API identifies the format this client sends and receives.
func (*Client) API() string {
	return API
}

// ModelInfo returns an independent snapshot; false means the model is unknown.
func (p *Client) ModelInfo(model string) (llm.ModelInfo, bool) {
	return p.client.ModelInfo(model)
}

// FileOrigin binds an OpenAI Files API file ID to this client's endpoint and
// credentials. Set it as content.Source.Origin on image, document, audio, or
// hosted video blocks referencing uploaded files.
func (p *Client) FileOrigin() content.Origin {
	return p.client.Origin("")
}

// Prepare validates r and encodes it as a Responses request without contacting
// the API. Under the default capability policy, settings beyond the API's or
// model's known limits are fitted to the nearest accepted value and recorded
// as warnings; content the API cannot express is rejected as Unsupported
// rather than dropped.
func (p *Client) Prepare(
	ctx context.Context,
	r llm.Input,
) (llm.Request, error) {
	wire := codec{
		origin:     p.client.Origin(r.Model),
		namespaces: map[string]string{},
		videoCalls: map[string]string{},
	}
	requested := r
	if err := ctx.Err(); err != nil {
		return llm.Request{}, err
	}
	if err := r.Validate(); err != nil {
		return llm.Request{}, providerhttp.Failure(
			wire.origin.Provider,
			llm.ErrorInvalidRequest,
			"%w",
			err,
		)
	}
	if len(r.OutputSchema) > 0 {
		if !isOpenAI(p.client.Endpoint) {
			info, known := p.client.ModelInfo(r.Model)
			if !known || info.Capabilities.Features[llm.FeatureStructuredOutput] != llm.SupportSupported {
				return llm.Request{}, wire.unsupported(
					"output_schema on a custom Responses endpoint requires endpoint-scoped ModelInfo support",
				)
			}
		}
		if len(r.Tools) > 0 || r.Settings.ToolChoice != nil ||
			r.Settings.ParallelTools != nil {
			return llm.Request{}, wire.unsupported(
				"output_schema cannot be combined with current-call tools, tool_choice, or parallel_tools",
			)
		}
		if err := outputschema.CheckOpenAIStrict(r.OutputSchema); err != nil {
			return llm.Request{}, wire.unsupported("%v", err)
		}
	}
	// Tools that cannot be deferred go in full; a deferred tool left
	// means the request offers OpenAI's hosted tool search.
	limits := apiLimits
	if !p.sendsCacheLifetime(r.Model) {
		limits = uncachedLimits
	}
	// The API's own ladder stops at xhigh. "max" is sent only to a model
	// whose evidence lists it; any other model adjusts to xhigh.
	if info, ok := p.client.ModelInfo(r.Model); ok &&
		slices.Contains(info.Capabilities.ReasoningEfforts, "max") {
		limits.ReasoningEfforts = append(
			slices.Clone(limits.ReasoningEfforts),
			"max",
		)
	}
	// These public compatible APIs have no qualified summary opt-in mapping.
	// Custom Responses routes retain the documented protocol with unknown
	// support unless the application supplies exact destination evidence.
	if isXAI(p.client.Endpoint) ||
		p.client.Endpoint == "https://api.meta.ai/v1/responses" {
		limits.Features = maps.Clone(limits.Features)
		limits.Features[llm.FeatureReasoningSummary] = llm.SupportUnsupported
	}
	r = p.client.FitDeferLoading(r)
	if p.searchNeedsReasoning && slices.ContainsFunc(r.Tools, deferred) &&
		p.reasoningOff(r, limits) {
		r = providercontent.FitDeferLoading(r, llm.SupportUnsupported, nil)
	}
	// Deferred tools with a namespace go inside it, with names and
	// descriptions settled here; the snapshot names merged namespaces.
	// Only OpenAI gets namespaces. Meta accepts them live but names a
	// namespaced call "ns.tool" with no namespace field, which decoding
	// and handoff replay do not map yet, so Meta's go flat.
	var merged []string
	if wire.origin.Provider == "openai" {
		r.Tools, merged = toolsearch.Namespaces(r.Tools)
	} else {
		r.Tools = withoutNamespaces(r.Tools)
	}
	var searchTool string
	if slices.ContainsFunc(r.Tools, deferred) {
		searchTool = toolSearchTool
	}
	r, changes, err := providercontent.Adapt(
		r,
		wire.origin,
		providercontent.AdaptOptions{ToolSearchTool: searchTool},
	)
	if err != nil {
		return llm.Request{}, err
	}
	r, adjustments, err := p.client.Fit(r, limits, nil)
	if err != nil {
		return llm.Request{}, err
	}
	// With store disabled the API keeps no reasoning state between turns, so
	// encrypted reasoning is requested in order to replay it on the next call.
	body := map[string]any{
		"model":   r.Model,
		"store":   false,
		"include": []string{"reasoning.encrypted_content"},
	}
	// OpenAI caches a leading developer message with the prefix, and asks
	// for reusable instructions there: from GPT-6.2 the top-level
	// instructions field follows input and is never cached. Other
	// destinations keep the field, which they document.
	systemMessage := r.System != "" && wire.origin.Provider == "openai"
	if r.System != "" && !systemMessage {
		body["instructions"] = r.System
	}
	p.encodePromptCache(r, body)
	if len(r.OutputSchema) > 0 {
		body["text"] = map[string]any{
			"format": map[string]any{
				"type":   "json_schema",
				"name":   "dashi_output",
				"strict": true,
				"schema": r.OutputSchema,
			},
		}
	}
	if n := r.Settings.MaxTokens; n > 0 {
		body["max_output_tokens"] = n
	}
	if t := r.Settings.Temperature; t != nil {
		if *t > 2 {
			return llm.Request{}, wire.unsupported("temperature must be at most 2")
		}
		body["temperature"] = *t
	}
	reasoning := map[string]any{}
	if summary := r.Settings.ReasoningSummary; summary != nil && *summary {
		reasoning["summary"] = "auto"
	}
	if s := r.Settings.Reasoning; s != nil {
		if s.BudgetTokens > 0 {
			return llm.Request{}, wire.unsupported("reasoning token budget; use a reasoning effort")
		}
		switch s.Effort {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		default:
			return llm.Request{}, wire.unsupported("reasoning effort %q", s.Effort)
		}
		reasoning["effort"] = s.Effort
	}
	if len(reasoning) > 0 {
		body["reasoning"] = reasoning
	}
	if p := r.Settings.ParallelTools; p != nil {
		body["parallel_tool_calls"] = *p
	}
	if c := r.Settings.ToolChoice; c != nil {
		if c.Mode == llm.ToolChoiceTool {
			for _, definition := range r.Tools {
				if definition.Name == c.Name &&
					definition.Kind == tool.KindProviderTool {
					return llm.Request{}, wire.unsupported(
						"named choice of provider tool %q",
						c.Name,
					)
				}
			}
		}
		switch c.Mode {
		case llm.ToolChoiceAuto, llm.ToolChoiceNone:
			body["tool_choice"] = c.Mode
		case llm.ToolChoiceAny:
			body["tool_choice"] = "required"
		case llm.ToolChoiceTool:
			body["tool_choice"] = map[string]any{"type": "function", "name": c.Name}
		}
	}
	var defs []any
	// namespaceAt is the index in defs of each namespace sent.
	namespaceAt := map[string]int{}
	for _, d := range r.Tools {
		if d.Kind == tool.KindProviderTool {
			config, includes, err := wire.providerTool(d)
			if err != nil {
				return llm.Request{}, err
			}
			defs = append(defs, config)
			body["include"] = append(body["include"].([]string), includes...)
			continue
		}
		if schema := bytes.TrimSpace(d.Schema); len(schema) == 0 ||
			schema[0] != '{' {
			return llm.Request{}, wire.unsupported(
				"tool %q requires an object schema",
				d.Name,
			)
		}
		// Explicit non-strict mode preserves the caller's schema unchanged.
		def := map[string]any{
			"type":        "function",
			"name":        d.Name,
			"description": d.Description,
			"parameters":  d.Schema,
			"strict":      false,
		}
		if d.DeferLoading {
			// The model sees the name and description; the parameters
			// load when its tool search finds the tool.
			def["defer_loading"] = true
		}
		if ns := d.Namespace; ns.Name != "" {
			// A namespace shows the model only its name and description
			// until tool search loads functions from it. A loaded tool
			// sent in full stays inside it with the flag cleared.
			i, ok := namespaceAt[ns.Name]
			if !ok {
				i = len(defs)
				namespaceAt[ns.Name] = i
				defs = append(defs, map[string]any{
					"type":        "namespace",
					"name":        ns.Name,
					"description": ns.Description,
					"tools":       []any{},
				})
			}
			group := defs[i].(map[string]any)
			group["tools"] = append(group["tools"].([]any), def)
			wire.namespaces[d.Name] = ns.Name
			continue
		}
		// OpenAI's own call to a flat deferred tool names a namespace
		// equal to the tool's name, so a call Dashi builds for one, still
		// deferred or loaded and sent in full, does the same.
		if wire.origin.Provider == "openai" &&
			(d.DeferLoading || slices.Contains(r.OfferedLoadedTools, d.Name)) {
			wire.namespaces[d.Name] = d.Name
		}
		defs = append(defs, def)
	}
	if slices.ContainsFunc(r.Tools, deferred) {
		defs = append(defs, map[string]any{"type": "tool_search"})
	}
	if len(defs) > 0 {
		body["tools"] = defs
	}
	input := make([]any, 0)
	if systemMessage {
		input = append(input, map[string]any{
			"type": "message",
			"role": llm.RoleDeveloper,
			"content": []any{
				map[string]any{"type": "input_text", "text": r.System},
			},
		})
	}
	var inlineMediaBytes int64
	hasVideoReadOutput := false
	for _, m := range r.Messages {
		for _, c := range m.Content {
			if (c.ToolCall != nil ||
				c.Reasoning != nil ||
				c.Refusal != nil) &&
				m.Role != llm.RoleAssistant {
				return llm.Request{}, wire.unsupported(
					"assistant-only content in %s message",
					m.Role,
				)
			}
			if c.ToolResult != nil && m.Role != llm.RoleUser {
				return llm.Request{}, wire.unsupported("tool results require user role")
			}
			item, err := wire.encode(c, m.Role)
			if err != nil {
				return llm.Request{}, err
			}
			if item["type"] == "video_read_call_output" {
				hasVideoReadOutput = true
			}
			inlineMediaBytes += countInlineMediaDataURLBytes(item)
			// Reassemble parts from the same output message, preserving its ID,
			// phase, and content order instead of repeating a provider item ID.
			itemID, _ := item["id"].(string)
			if len(input) > 0 && item["type"] == "message" && itemID != "" {
				last, ok := input[len(input)-1].(map[string]any)
				lastID, _ := last["id"].(string)
				if ok && last["type"] == "message" && lastID == itemID {
					last["content"] = append(
						last["content"].([]any),
						item["content"].([]any)...,
					)
					continue
				}
			}
			input = append(input, item)
		}
	}
	if hasVideoReadOutput && inlineMediaBytes >= maxRequestInlineMediaBytes {
		return llm.Request{}, wire.unsupported(
			"inline image and audio data URLs total %d bytes, reaching the 512 MiB request limit",
			inlineMediaBytes,
		)
	}
	body["input"] = input
	req, err := p.client.Prepare(requested, r, body, adjustments, changes)
	if err != nil || len(merged) == 0 {
		return req, err
	}
	snapshot := req.Snapshot()
	snapshot.MergedNamespaces = merged
	return llm.NewRequest(snapshot)
}

// maxCacheKey is the longest prompt_cache_key OpenAI accepts.
const maxCacheKey = 64

// encodePromptCache sends the key and, when the model's default lifetime may
// fall short of TTL or StableTTL, a retention. One retention covers the
// whole request, so it meets the longer of the two. Both go to OpenAI's
// endpoint, or to another endpoint whose ModelInfo states prompt cache
// support; a key is a hint and is dropped silently elsewhere.
func (p *Client) encodePromptCache(r llm.Input, body map[string]any) {
	if !p.sendsPromptCache(r.Model) {
		return
	}
	cache := r.Settings.PromptCache
	info, _ := p.client.ModelInfo(r.Model)
	if cache.Key != "" {
		body["prompt_cache_key"] = wireCacheKey(cache.Key)
	}
	// The shortest lifetime is the default, which needs no field. Before
	// GPT-5.6 the only other one is 24h; from GPT-5.6 it is 12h. One
	// lifetime covers the request, so the longer TTL picks it.
	offered := info.Capabilities.CacheTTLs
	ttl := cache.StableLifetime()
	if ttl <= 0 || len(offered) < 2 {
		return
	}
	switch llm.CacheLifetime(ttl, offered) {
	case 24 * time.Hour:
		body["prompt_cache_retention"] = "24h"
	case 12 * time.Hour:
		body["prompt_cache_options"] = map[string]any{"ttl": "12h"}
	}
}

// sendsPromptCache reports whether cache fields go to this model: always on
// OpenAI's endpoints, elsewhere only when its ModelInfo states support.
func (p *Client) sendsPromptCache(model string) bool {
	if isOpenAI(p.client.Endpoint) {
		return true
	}
	info, _ := p.client.ModelInfo(model)
	return info.Capabilities.Features[llm.FeaturePromptCache] == llm.SupportSupported
}

// sendsCacheLifetime reports whether a lifetime can reach this model: it
// gets cache fields and its ModelInfo lists the lifetimes to choose from.
// Without them the encoder sends no retention, so Fit must not report a
// requested lifetime as met.
func (p *Client) sendsCacheLifetime(model string) bool {
	if !p.sendsPromptCache(model) {
		return false
	}
	info, _ := p.client.ModelInfo(model)
	return len(info.Capabilities.CacheTTLs) > 0
}

// wireCacheKey returns key as given, or a deterministic hash when it is too
// long for the API. The request snapshot's Body records the key sent.
func wireCacheKey(key string) string {
	if len(key) <= maxCacheKey {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	return "dashi-" + hex.EncodeToString(sum[:])[:32]
}

// apiLimits states what the Responses API accepts from any model. It takes
// effort levels, not token budgets, and an output limit for every model.
var apiLimits = llm.Capabilities{
	Features: map[llm.Feature]llm.Support{
		llm.FeatureCitations:        llm.SupportUnsupported,
		llm.FeatureTaskBudget:       llm.SupportUnsupported,
		llm.FeatureMaxTokens:        llm.SupportSupported,
		llm.FeatureReasoningBudget:  llm.SupportUnsupported,
		llm.FeatureStructuredOutput: llm.SupportSupported,
	},
	ReasoningEfforts: []string{
		"none",
		"minimal",
		"low",
		"medium",
		"high",
		"xhigh",
	},
	MaxTemperature: 2,
}

// uncachedLimits are apiLimits for a model that gets no cache lifetime, so
// a lifetime is omitted with a warning, as on Chat Completions.
var uncachedLimits = func() llm.Capabilities {
	limits := apiLimits
	limits.Features = maps.Clone(apiLimits.Features)
	limits.Features[llm.FeaturePromptCache] = llm.SupportUnsupported
	return limits
}()

// Send sends one Responses request, sending it again after a transient
// failure as Config.Retries allows (see llm.HTTPRetries). Stream mode is
// pinned by Prepare; a nil sink discards previews while still accumulating
// the result.
// When a call fails after its request may have reached the provider, the
// result's stop kind is incomplete and the result may still carry the content
// received before the failure. A call that was definitely not sent, such as
// one cancelled before dispatch, has no stop kind.
func (p *Client) Send(ctx context.Context, call llm.Call) (llm.Result, error) {
	return p.client.Retry(ctx, call, p.send)
}

// send performs one dispatch of call for Send.
func (p *Client) send(
	ctx context.Context,
	call llm.Call,
) (result llm.Result, callErr error) {
	prepared, sink := call.Request, call.Sink
	wire := codec{
		origin:            p.client.Origin(prepared.Input().Model),
		media:             providerhttp.HasMedia(prepared.Input()),
		providerToolTypes: providerToolTypes(prepared.Input().Tools),
		// xAI explicitly documents this exact route/model event as public
		// summarized reasoning, and its U.S. endpoint as the same API. Neither
		// a provider name nor the event name grants other destinations that
		// classification.
		publicReasoningText: isXAI(p.client.Endpoint) && prepared.Input().Model == "grok-4.7",
	}
	maybeSent := false
	defer func() {
		// Warnings ride on every result, including partial ones, so a failed
		// call still explains how its request differed from the input.
		result.Warnings = prepared.Warnings()
		// A stop kind marks a call that may have run, so a call that was
		// definitely not sent carries none.
		if callErr != nil && maybeSent {
			result.Stop.Kind = llm.StopIncomplete
		}
	}()
	r := llm.Result{
		Requested: llm.ModelRef{
			Provider: prepared.Origin().Provider,
			Model:    prepared.Input().Model,
		},
		Message: llm.Message{Role: llm.RoleAssistant},
	}
	resp, err := p.client.Post(ctx, prepared)
	if err != nil {
		// Only a failure marked not sent rules out a provider effect; an
		// HTTP status or a connection dropped after the request was
		// written keeps a stop kind.
		maybeSent = providerhttp.MaybeSent(err)
		return r, err
	}
	maybeSent = true
	defer resp.Body.Close()
	if prepared.Input().Stream {
		result, callErr = wire.readStream(resp.Body, r, sink)
		if callErr == nil {
			callErr = providerhttp.Complete(wire.origin.Provider, resp.Body)
		}
		if callErr == nil && len(prepared.Input().OutputSchema) > 0 {
			callErr = wire.validateOutput(&result, prepared.Input().OutputSchema)
		}
		return result, callErr
	}
	raw, err := providerhttp.ReadResponse(wire.origin.Provider, resp.Body)
	if err != nil {
		return r, err
	}
	result, callErr = wire.decode(raw, r.Requested)
	if callErr == nil {
		callErr = providerhttp.Complete(wire.origin.Provider, resp.Body)
	}
	if callErr == nil && len(prepared.Input().OutputSchema) > 0 {
		callErr = wire.validateOutput(&result, prepared.Input().OutputSchema)
	}
	return result, callErr
}

// validateOutput runs only after transport completion. A decoded terminal
// response can still be followed by a total-timeout failure from Complete.
func (wire codec) validateOutput(
	result *llm.Result,
	rawSchema json.RawMessage,
) error {
	if result.Stop.Kind != llm.StopFinished {
		return nil
	}
	var raw json.RawMessage
	for _, part := range result.Message.Content {
		if nativeOutputActivity(part) {
			return providerhttp.Failure(
				wire.origin.Provider,
				llm.ErrorProtocol,
				"output_schema: final response contains tool or approval activity",
			)
		}
		if part.Block == nil || part.Block.Text == nil {
			continue
		}
		// The canonical Result role is assistant; the Responses item that
		// produced this text must independently identify the assistant too.
		var source struct {
			Message struct {
				Role llm.Role `json:"role"`
			} `json:"message"`
		}
		if part.Replay == nil ||
			part.Replay.Unit != llm.OpaqueUnitMessagePart ||
			json.Unmarshal(part.Replay.Raw, &source) != nil ||
			source.Message.Role != llm.RoleAssistant {
			return providerhttp.Failure(
				wire.origin.Provider,
				llm.ErrorProtocol,
				"output_schema: final text must come from an assistant message",
			)
		}
		if raw != nil {
			return providerhttp.Failure(
				wire.origin.Provider,
				llm.ErrorProtocol,
				"output_schema: final response contains multiple text parts",
			)
		}
		raw = json.RawMessage(strings.TrimSpace(part.Block.Text.Text))
	}
	if raw == nil {
		return providerhttp.Failure(
			wire.origin.Provider,
			llm.ErrorProtocol,
			"output_schema: final response contains no text object",
		)
	}
	schema, err := outputschema.Compile(rawSchema)
	if err == nil {
		err = outputschema.Validate(schema, raw)
	}
	if err != nil {
		return providerhttp.Failure(
			wire.origin.Provider,
			llm.ErrorProtocol,
			"output_schema: %w",
			err,
		)
	}
	result.Output = slices.Clone(raw)
	return nil
}

// Provider tool activity cannot be a final structured reply, even when the same
// response also contains valid JSON text. Malformed calls retain opaque replay;
// other opaque items (including reasoning) are still allowed alongside text.
func nativeOutputActivity(part llm.Content) bool {
	switch part.Kind {
	case llm.ContentProviderToolUse, llm.ContentProviderToolResult,
		llm.ContentProviderToolApprovalRequest, llm.ContentProviderToolApprovalResponse:
		return true
	case llm.ContentOpaque:
		if part.Opaque == nil || part.Opaque.Unit != llm.OpaqueUnitItem {
			return false
		}
		kind := part.Opaque.Type
		return strings.HasSuffix(kind, "_call") ||
			strings.HasSuffix(kind, "_call_output") ||
			strings.HasPrefix(kind, "mcp_") ||
			strings.HasSuffix(kind, "_approval_request") ||
			strings.HasSuffix(kind, "_approval_response")
	}
	return false
}

// codec carries call-specific provenance through encoding and decoding.
type codec struct {
	origin              content.Origin
	publicReasoningText bool
	// media reports whether the request being sent carries media, so errors
	// reported in its response body can be classified as media rejections.
	media bool
	// providerToolTypes lists the provider tool types the request declared,
	// which decide the meter a web search bills. Empty means unknown; decoding
	// then reads the response's echo of its tools.
	providerToolTypes []string
	// namespaces maps each tool sent inside a namespace to that
	// namespace, and each flat deferred tool to its own name, so a
	// function_call item built for it names it.
	namespaces map[string]string
	// videoCalls maps each replayed client video call_id to its Responses
	// item type ("video_metadata_call" or "video_read_call") so its
	// matching llm.ToolResult encodes as the corresponding call output.
	videoCalls map[string]string
}

// functionCall builds the function_call item for c. A call Dashi builds
// (no replay data, as after handoff) to a tool sent inside a namespace
// names the namespace, as the model's own call did: without it the model
// does not recognise its earlier call and repeats it. A call to a flat
// deferred tool names the tool, as OpenAI's own call does. A replayed
// call keeps its own namespace.
func (wire codec) functionCall(c llm.Content) map[string]any {
	item := map[string]any{
		"type":      "function_call",
		"call_id":   c.ToolCall.ID,
		"name":      c.ToolCall.Name,
		"arguments": string(c.ToolCall.Args),
	}
	if ns := wire.namespaces[c.ToolCall.Name]; ns != "" && c.Replay == nil {
		item["namespace"] = ns
	}
	return item
}

// providerToolTypes returns the provider types of the provider tools in
// definitions.
func providerToolTypes(definitions []tool.Definition) []string {
	var types []string
	for _, definition := range definitions {
		if definition.Kind == tool.KindProviderTool &&
			definition.ProviderTool != nil {
			types = append(types, definition.ProviderTool.Type)
		}
	}
	return types
}

// encodeData encodes a shared content block as a Responses content part.
// Assistant text uses output parts and may carry citations only as their
// original OpenAI annotations; user text uses input parts and cannot cite.
func (wire codec) encodeData(
	b content.Block,
	assistant bool,
) (map[string]any, error) {
	switch b.Kind {
	case content.KindText:
		t := "input_text"
		if assistant {
			t = "output_text"
		}
		m := map[string]any{"type": t, "text": b.Text.Text}
		if assistant {
			cs := make([]json.RawMessage, 0, len(b.Text.Citations))
			for _, c := range b.Text.Citations {
				if c.Origin != wire.origin || len(c.Raw) == 0 {
					return nil, wire.unsupported("citation without OpenAI replay data")
				}
				cs = append(cs, c.Raw)
			}
			m["annotations"] = cs
		} else if len(b.Text.Citations) > 0 {
			return nil, wire.unsupported("citations in input text")
		}
		return m, nil
	case content.KindImage:
		if assistant {
			return nil, wire.unsupported("assistant image requires provider replay data")
		}
		s := b.Image.Source
		if s.URI != "" {
			return nil, wire.unsupported("provider-managed image URI")
		}
		m := map[string]any{"type": "input_image", "detail": "auto"}
		switch b.Image.Detail {
		case "":
		case "auto", "low", "high":
			m["detail"] = b.Image.Detail
		default:
			return nil, wire.unsupported("image detail %q", b.Image.Detail)
		}
		switch {
		case s.ID != "":
			m["file_id"] = s.ID
		case s.URL != "":
			m["image_url"] = s.URL
		default:
			m["image_url"] = s.DataURL()
		}
		return m, nil
	case content.KindDocument:
		if assistant {
			return nil, wire.unsupported("document in assistant message")
		}
		s := b.Document.Source
		if s.URI != "" {
			return nil, wire.unsupported("provider-managed document URI")
		}
		m := map[string]any{"type": "input_file"}
		switch {
		case s.ID != "":
			m["file_id"] = s.ID
		case s.URL != "":
			m["file_url"] = s.URL
		default:
			m["file_data"] = s.DataURL()
			m["filename"] = fileName(b.Document.Title, s.MIMEType)
		}
		return m, nil
	case content.KindAudio:
		if assistant {
			return nil, wire.unsupported("audio in assistant message")
		}
		return wire.encodeAudio(*b.Audio)
	case content.KindVideo:
		if assistant {
			return nil, wire.unsupported("video in assistant message")
		}
		return wire.encodeVideo(*b.Video)
	default:
		return nil, wire.unsupported("content kind %q", b.Kind)
	}
}

const (
	// maxInlineAudioDataURLBytes is OpenAI's 50 MiB limit on an inline
	// input_audio data URL, including its prefix and base64 encoding.
	maxInlineAudioDataURLBytes = 50 << 20
	minPCMSampleRateHz         = 8000
	maxPCMSampleRateHz         = 48000
)

// encodeAudio encodes a user or tool-result audio block as a Responses
// input_audio part. OpenAI accepts either a Files API file_id or an inline
// base64 data URL (up to 50 MiB including prefix and base64 encoding), and
// requires a mono pcm_s16le format object with a sample rate in [8000, 48000]
// Hz for raw audio/pcm.
func (wire codec) encodeAudio(a content.Audio) (map[string]any, error) {
	s := a.Source
	if s.URI != "" {
		return nil, wire.unsupported("provider-managed audio URI")
	}
	if s.URL != "" {
		return nil, wire.unsupported("audio URL; use inline data or a file ID")
	}
	m := map[string]any{"type": "input_audio"}
	if s.ID != "" {
		if s.MIMEType != "" && normalizeAudioMIME(s.MIMEType) == "audio/pcm" {
			return nil, wire.unsupported("raw PCM audio must be sent inline, not by file ID")
		}
		m["file_id"] = s.ID
		return m, nil
	}
	if s.Data == nil {
		return nil, wire.unsupported("audio requires inline data or a file ID")
	}
	s = s.WithDetectedMIMEType("")
	mimeType := normalizeAudioMIME(s.MIMEType)
	switch mimeType {
	case "audio/wav", "audio/mpeg", "audio/mp4", "audio/webm", "audio/ogg", "audio/pcm":
	default:
		return nil, wire.unsupported("audio MIME type %q", s.MIMEType)
	}
	if mimeType == "audio/pcm" {
		if a.Format == nil {
			return nil, wire.unsupported(
				"raw PCM audio requires Audio.Format with pcm_s16le, mono, and sample rate 8000-48000 Hz",
			)
		}
		if a.Format.Encoding != "pcm_s16le" {
			return nil, wire.unsupported(
				"raw PCM audio requires pcm_s16le encoding, got %q",
				a.Format.Encoding,
			)
		}
		if a.Format.Channels != 1 {
			return nil, wire.unsupported(
				"raw PCM audio requires mono (1 channel), got %d",
				a.Format.Channels,
			)
		}
		if a.Format.SampleRateHz < minPCMSampleRateHz ||
			a.Format.SampleRateHz > maxPCMSampleRateHz {
			return nil, wire.unsupported(
				"raw PCM audio sample rate %d Hz must be between %d and %d Hz",
				a.Format.SampleRateHz,
				minPCMSampleRateHz,
				maxPCMSampleRateHz,
			)
		}
		if len(s.Data)%2 != 0 {
			return nil, wire.unsupported("raw PCM audio requires an even byte length for 16-bit samples")
		}
		m["format"] = map[string]any{
			"type":        "audio/pcm",
			"sample_rate": a.Format.SampleRateHz,
		}
	}
	prefixLen := int64(len("data:")) + int64(len(mimeType)) + int64(len(";base64,"))
	dataURLLen := prefixLen + int64(base64.StdEncoding.EncodedLen(len(s.Data)))
	if dataURLLen > maxInlineAudioDataURLBytes {
		return nil, wire.unsupported(
			"inline audio data URL is %d bytes, exceeding the 50 MiB limit",
			dataURLLen,
		)
	}
	s.MIMEType = mimeType
	m["audio_url"] = s.DataURL()
	return m, nil
}

// normalizeAudioMIME maps MIME aliases and http.DetectContentType results
// (such as audio/wave, application/ogg, video/mp4, and video/webm for audio
// containers) to the canonical media types OpenAI documents for input_audio.
func normalizeAudioMIME(value string) string {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	switch mediaType {
	case "audio/wave", "audio/x-wav", "audio/vnd.wave":
		return "audio/wav"
	case "audio/mp3", "audio/x-mp3", "audio/mpeg3":
		return "audio/mpeg"
	case "audio/x-m4a", "audio/m4a", "video/mp4":
		return "audio/mp4"
	case "application/ogg":
		return "audio/ogg"
	case "video/webm":
		return "audio/webm"
	}
	return mediaType
}

// fileExtensions name inline files whose title lacks an extension, since
// Responses infers the file type from the name.
var fileExtensions = map[string]string{
	"application/pdf":  ".pdf",
	"application/json": ".json",
	"text/plain":       ".txt",
	"text/markdown":    ".md",
	"text/csv":         ".csv",
	"text/html":        ".html",
}

// fileName returns title, or "document", with the extension for mimeType
// added unless the name already ends in it. A title such as "Q3 v1.2" has a
// dot but no file extension, so it gains one too.
func fileName(title, mimeType string) string {
	name := cmp.Or(title, "document")
	ext := fileExtensions[mimeType]
	if ext != "" && !strings.EqualFold(path.Ext(name), ext) {
		name += ext
	}
	return name
}

// encode encodes c as a Responses input item. Shared blocks and refusals
// become
// single-part message items, which Prepare regroups by their original message
// ID. Replay data is overlaid so private fields survive the round trip.
func (wire codec) encode(
	c llm.Content,
	role llm.Role,
) (map[string]any, error) {
	switch c.Kind {
	case llm.ContentBlock:
		part, err := wire.encodeData(*c.Block, role == llm.RoleAssistant)
		if err != nil {
			return nil, err
		}
		return wire.encodePart(role, part, c.Replay)
	case llm.ContentRefusal:
		return wire.encodePart(
			role,
			map[string]any{
				"type":    "refusal",
				"refusal": *c.Refusal,
			},
			c.Replay,
		)
	case llm.ContentToolCall:
		if c.Replay != nil && c.Replay.Unit != llm.OpaqueUnitItem {
			return nil, wire.unsupported("tool call replay unit")
		}
		if c.Replay != nil && isClientVideoCallType(c.Replay.Type) {
			if wire.videoCalls != nil {
				wire.videoCalls[c.ToolCall.ID] = c.Replay.Type
			}
			return providerhttp.Overlay(
				wire.origin,
				c.Replay,
				map[string]any{"call_id": c.ToolCall.ID},
			)
		}
		return providerhttp.Overlay(
			wire.origin,
			c.Replay,
			wire.functionCall(c),
		)
	case llm.ContentToolResult:
		if callType := wire.videoCalls[c.ToolResult.CallID]; callType != "" {
			return wire.encodeVideoToolResult(callType, *c.ToolResult)
		}
		blocks := make([]any, 0, len(c.ToolResult.Output.Content))
		for _, b := range c.ToolResult.Output.Content {
			if b.Kind == content.KindVideo {
				return nil, wire.unsupported("video in tool result")
			}
			v, err := wire.encodeData(b, false)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, v)
		}
		// function_call_output has no error flag, so failure is stated to the
		// model in text ahead of the output.
		if c.ToolResult.IsError {
			failed := map[string]any{"type": "input_text", "text": "Tool failed:"}
			blocks = append([]any{failed}, blocks...)
		}
		return map[string]any{
			"type":    "function_call_output",
			"call_id": c.ToolResult.CallID,
			"output":  blocks,
		}, nil
	case llm.ContentReasoning:
		if c.Replay == nil || c.Replay.Unit != llm.OpaqueUnitItem {
			return nil, wire.unsupported("reasoning needs original replay data")
		}
		return providerhttp.Overlay(wire.origin, c.Replay, map[string]any{})
	case llm.ContentProviderToolUse, llm.ContentProviderToolResult,
		llm.ContentProviderToolApprovalRequest:
		if c.Replay == nil || c.Replay.Unit != llm.OpaqueUnitItem {
			return nil, wire.unsupported("provider tool activity needs original item replay")
		}
		return providerhttp.Overlay(wire.origin, c.Replay, map[string]any{})
	case llm.ContentProviderToolApprovalResponse:
		item := map[string]any{
			"type":                "mcp_approval_response",
			"approval_request_id": c.ProviderToolApprovalResponse.RequestID,
			"approve":             c.ProviderToolApprovalResponse.Approve,
		}
		if c.ProviderToolApprovalResponse.Reason != "" {
			item["reason"] = c.ProviderToolApprovalResponse.Reason
		}
		return item, nil
	case llm.ContentOpaque:
		if c.Opaque.Unit == llm.OpaqueUnitMessagePart {
			return wire.encodePart(role, nil, c.Opaque)
		}
		if c.Opaque.Unit != llm.OpaqueUnitItem {
			return nil, wire.unsupported("opaque replay unit %q", c.Opaque.Unit)
		}
		return providerhttp.Overlay(wire.origin, c.Opaque, map[string]any{})
	}
	return nil, wire.unsupported("content kind %q", c.Kind)
}

// encodePart wraps part in a message item for role. With replay data, the
// original message metadata (such as its ID and phase) and the part's private
// fields are restored, and part's public fields are overlaid on them.
func (wire codec) encodePart(
	role llm.Role,
	part map[string]any,
	replay *llm.Opaque,
) (map[string]any, error) {
	message := map[string]any{"type": "message", "role": role}
	if replay != nil {
		if replay.Origin != wire.origin || replay.Unit != llm.OpaqueUnitMessagePart {
			return nil, wire.unsupported("foreign message replay data")
		}
		var v struct {
			Message map[string]any
			Part    map[string]any
		}
		if err := providerhttp.Decode(
			replay.Raw,
			&v,
		); err != nil || v.Message == nil || v.Part == nil {
			return nil, errors.New("responses: message replay requires message and part objects")
		}
		message = v.Message
		message["role"] = role
		maps.Copy(v.Part, part)
		part = v.Part
	}
	message["content"] = []any{part}
	return message, nil
}

// decode converts a terminal Responses object into a Result. Streaming decodes
// the provider's final response object here as well, so both paths agree.
func (wire codec) decode(
	raw []byte,
	requested llm.ModelRef,
) (llm.Result, error) {
	return wire.decodeWithPartial(raw, requested, nil)
}

// decodeWithPartial marks replay reconstructed from unfinished stream items.
// A completed item remains replayable when a later item is interrupted.
func (wire codec) decodeWithPartial(raw []byte, requested llm.ModelRef, partial map[int]bool) (llm.Result, error) {
	r := llm.Result{
		Requested: requested,
		Raw:       slices.Clone(raw),
		Message:   llm.Message{Role: llm.RoleAssistant},
	}
	var v struct {
		ID                string
		Object            string
		Model             string
		ServiceTier       string `json:"service_tier"`
		Status            string
		Output            []json.RawMessage
		Usage             *llm.Usage
		IncompleteDetails struct{ Reason string } `json:"incomplete_details"`
		Error             json.RawMessage
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return r, providerhttp.Failure(
			wire.origin.Provider,
			llm.ErrorProtocol,
			"decode response: %w",
			err,
		)
	}
	if v.Object != "response" {
		return r, providerhttp.Failure(
			wire.origin.Provider,
			llm.ErrorProtocol,
			"expected response, received %q",
			v.Object,
		)
	}
	r.ID = v.ID
	r.ServiceTier = v.ServiceTier
	r.Served = llm.ModelRef{Provider: wire.origin.Provider, Model: v.Model}
	if v.Model == "" {
		r.Served = llm.ModelRef{}
	}
	r.Message.Source = &llm.MessageSource{
		Requested:  requested,
		Served:     r.Served,
		API:        wire.origin.API,
		ResponseID: r.ID,
	}
	r.Usage = v.Usage
	// Provider tool counts live in Usage, so none are recorded when the
	// provider reported no usage; the runner accounts for that case.
	var fields meterFields
	if r.Usage != nil && json.Unmarshal(raw, &fields) == nil {
		r.Usage.Requests = wire.providerToolRequests(fields, v.Output)
		// Usage arrives only in a terminal response object (the stream's
		// response.completed or response.incomplete event), whose counters
		// and output items are complete.
		r.Usage.RequestsComplete = true
		r.Cost = reportedCost(fields.Usage)
	}
	switch v.Status {
	case "completed", "incomplete", "failed", "cancelled":
	default:
		return r, providerhttp.Failure(
			wire.origin.Provider,
			llm.ErrorProtocol,
			"response has no terminal status: %q",
			v.Status,
		)
	}
	rawStop := v.Status
	stop := v.Status
	if stop == "completed" {
		stop = "end_turn"
	} else if v.Status == "incomplete" && v.IncompleteDetails.Reason != "" {
		stop = v.IncompleteDetails.Reason
		rawStop = v.IncompleteDetails.Reason
	}
	if stop == "max_output_tokens" {
		stop = "max_tokens"
	}
	// Hosted tool search sends its call and output with no call_id; each
	// output answers the oldest search call no output has answered yet.
	var searchCalls []string
	for i, item := range v.Output {
		searchCall := ""
		if len(searchCalls) > 0 {
			searchCall = searchCalls[0]
		}
		cs, err := wire.decodeOutputItem(item, searchCall)
		if err != nil {
			return r, providerhttp.Protocol(wire.origin.Provider, err)
		}
		if partial[i] {
			for _, c := range cs {
				if c.Replay != nil {
					c.Replay.Partial = true
				}
				if c.Opaque != nil {
					c.Opaque.Partial = true
				}
			}
		}
		for _, c := range cs {
			switch {
			case c.ProviderToolUse != nil && c.ProviderToolUse.Type == "tool_search_call":
				searchCalls = append(searchCalls, c.ProviderToolUse.ID)
			case c.ProviderToolResult != nil && c.ProviderToolResult.Type == "tool_search_output":
				if j := slices.Index(searchCalls, c.ProviderToolResult.CallID); j >= 0 {
					searchCalls = slices.Delete(searchCalls, j, j+1)
				}
			}
		}
		r.Message.Content = append(r.Message.Content, cs...)
		if v.Status != "completed" {
			continue
		}
		// A completed status does not distinguish tool use or refusal from a
		// normal end, so those stop reasons come from the output. A partial
		// call is tolerated only in an unfinished response.
		for _, c := range cs {
			switch {
			case c.Opaque != nil && c.Opaque.Type == "function_call":
				return r, providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"completed response contains invalid tool arguments",
				)
			case c.Opaque != nil && c.Opaque.Partial && isClientVideoCallType(c.Opaque.Type):
				return r, providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"completed response contains incomplete video tool call",
				)
			case c.ToolCall != nil:
				stop = "tool_use"
			case c.Refusal != nil:
				stop = "refusal"
			}
		}
	}
	if err := providercontent.DuplicateToolID(r.Message.Content); err != nil {
		return r, providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "%w", err)
	}
	r.Stop = llm.Stop{Kind: llm.ClassifyStopReason(stop), Raw: rawStop}
	if v.Status == "failed" || (len(v.Error) > 0 && string(v.Error) != "null") {
		r.Stop.Kind = llm.StopIncomplete
		return r, providerhttp.Classify(
			&llm.Error{
				Provider: wire.origin.Provider,
				Category: llm.ErrorProtocol,
				Body:     slices.Clone(v.Error),
				Cause:    errors.New("responses: provider reported response failure"),
			},
			providerhttp.OpenAIReason,
			wire.media,
		)
	}
	return r, nil
}

// decodeItem converts one Responses output item. A message item yields one
// Content per part, each carrying the message metadata so Prepare can regroup
// them. Function calls whose arguments are not valid JSON become partial
// opaque content so they can never be executed. Unknown items stay opaque.
func (wire codec) decodeItem(raw json.RawMessage) ([]llm.Content, error) {
	return wire.decodeOutputItem(raw, "")
}

// decodeOutputItem is decodeItem with searchCall, the ID of an earlier
// tool search call in the same response that no output has answered yet.
func (wire codec) decodeOutputItem(raw json.RawMessage, searchCall string) ([]llm.Content, error) {
	var v struct{ Type string }
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	replay := &llm.Opaque{
		Version: 1,
		Origin:  wire.origin,
		Type:    v.Type,
		Unit:    llm.OpaqueUnitItem,
		Raw:     slices.Clone(raw),
	}
	switch v.Type {
	case "function_call":
		var callItem struct {
			CallID    string `json:"call_id"`
			Name      string
			Arguments string
		}
		if err := json.Unmarshal(raw, &callItem); err != nil {
			return nil, err
		}
		if !json.Valid([]byte(callItem.Arguments)) {
			replay.Partial = true
			return []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}, nil
		}
		call := tool.Call{
			ID:   callItem.CallID,
			Name: callItem.Name,
			Args: json.RawMessage(callItem.Arguments),
		}
		if err := call.Validate(); err != nil {
			return nil, providerhttp.Failure(
				wire.origin.Provider,
				llm.ErrorProtocol,
				"invalid tool call: %w",
				err,
			)
		}
		return []llm.Content{
			{Kind: llm.ContentToolCall, ToolCall: &call, Replay: replay},
		}, nil
	case "reasoning":
		text, ok := reasoningSummary(raw)
		if !ok {
			return []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}, nil
		}
		return []llm.Content{
			{
				Kind:      llm.ContentReasoning,
				Reasoning: &llm.Reasoning{Text: text},
				Replay:    replay,
			},
		}, nil
	case "web_search_call", "x_search_call", "file_search_call", "code_interpreter_call",
		"image_generation_call", "mcp_call":
		return wire.decodeProviderToolItem(raw, replay)
	case "mcp_approval_request":
		return wire.decodeProviderToolApproval(raw, replay)
	case "tool_search_call":
		return wire.decodeToolSearchCall(raw, replay)
	case "tool_search_output":
		return wire.decodeToolSearchOutput(raw, replay, searchCall)
	case "video_read_call", "video_metadata_call":
		return wire.decodeVideoCall(raw, replay)
	case "video_read_call_output", "video_metadata_call_output":
		return wire.decodeVideoCallOutput(raw, replay)
	case "message":
		var message struct{ Content []json.RawMessage }
		if err := json.Unmarshal(raw, &message); err != nil {
			return nil, err
		}
		var metadata map[string]json.RawMessage
		_ = json.Unmarshal(raw, &metadata)
		delete(metadata, "content")
		var result []llm.Content
		for _, part := range message.Content {
			var p struct {
				Type        string
				Text        string
				Refusal     string
				Annotations []json.RawMessage
			}
			if err := json.Unmarshal(part, &p); err != nil {
				return nil, err
			}
			data, _ := json.Marshal(map[string]any{"message": metadata, "part": part})
			replay := &llm.Opaque{
				Version: 1,
				Origin:  wire.origin,
				Type:    p.Type,
				Unit:    llm.OpaqueUnitMessagePart,
				Raw:     data,
			}
			switch p.Type {
			case "output_text":
				b := content.TextBlock(p.Text)
				for _, annotation := range p.Annotations {
					var a struct {
						URL   string
						Title string
					}
					if err := json.Unmarshal(annotation, &a); err != nil {
						return nil, err
					}
					b.Text.Citations = append(
						b.Text.Citations,
						content.Citation{
							URL:    a.URL,
							Title:  a.Title,
							Origin: wire.origin,
							Raw:    slices.Clone(annotation),
						},
					)
				}
				result = append(
					result,
					llm.Content{
						Kind:   llm.ContentBlock,
						Block:  &b,
						Replay: replay,
					},
				)
			case "refusal":
				result = append(
					result,
					llm.Content{
						Kind:    llm.ContentRefusal,
						Refusal: &p.Refusal,
						Replay:  replay,
					},
				)
			default:
				result = append(
					result,
					llm.Content{
						Kind:   llm.ContentOpaque,
						Opaque: replay,
					},
				)
			}
		}
		return result, nil
	case "":
		return nil, errors.New("responses: output item requires type")
	default:
		return []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}, nil
	}
}

// reasoningSummary recognizes only the summary and encrypted payload shapes
// this adapter understands. An unfamiliar reasoning item stays opaque so an
// omission policy cannot discard unknown semantics by assumption. An absent,
// null, or empty content array carries nothing to discard (GPT-6 sends
// "content":[] beside its encrypted payload); a nonempty one stays unknown.
func reasoningSummary(raw json.RawMessage) (string, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return "", false
	}
	if content, exists := fields["content"]; exists && string(content) != "null" {
		var parts []json.RawMessage
		if json.Unmarshal(content, &parts) != nil || len(parts) > 0 {
			return "", false
		}
	}
	recognized := false
	if encrypted, exists := fields["encrypted_content"]; exists &&
		string(encrypted) != "null" {
		var value string
		if json.Unmarshal(encrypted, &value) != nil || value == "" {
			return "", false
		}
		recognized = true
	}
	var text []string
	if summary, exists := fields["summary"]; exists && string(summary) != "null" {
		var parts []json.RawMessage
		if json.Unmarshal(summary, &parts) != nil || parts == nil {
			return "", false
		}
		recognized = true
		for _, part := range parts {
			var p struct {
				Type string
				Text *string
			}
			if json.Unmarshal(
				part,
				&p,
			) != nil || p.Type != "summary_text" || p.Text == nil {
				return "", false
			}
			text = append(text, *p.Text)
		}
	}
	if !recognized {
		return "", false
	}
	return strings.Join(text, "\n\n"), true
}

// unsupported reports a request feature the Responses API cannot express.
func (wire codec) unsupported(format string, args ...any) error {
	return providerhttp.Failure(
		wire.origin.Provider,
		llm.ErrorUnsupported,
		format,
		args...,
	)
}
