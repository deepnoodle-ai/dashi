package gemini

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/deepnoodle-ai/dashi/internal/providercontent"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
)

// InteractionsConfig describes one Gemini API destination for chat on the
// Interactions API. Each request is stateless: it sends store:false and the
// whole history, and Google keeps nothing between calls.
type InteractionsConfig struct {
	// Provider is the application's stable name for this destination. It
	// defaults to "google" for the default endpoint; a custom endpoint needs
	// an explicit name.
	Provider string
	// APIKey defaults to GEMINI_API_KEY, then GOOGLE_API_KEY, read only for
	// the "google" provider so the key never reaches another destination.
	// With no key for the default endpoint, NewInteractions and Prepare still
	// succeed and Send fails before dispatch with an error wrapping
	// llm.ErrNoAPIKey.
	APIKey string
	// Endpoint defaults to DefaultInteractionsEndpoint, the v1beta route that
	// carries Google's newest features. A v1 URL ending in /interactions
	// selects the stable route.
	Endpoint string
	// Client supplies transport and timeout behavior. Redirects are
	// disabled; its transport must not retry requests internally. Its own
	// Timeout still applies.
	Client *http.Client
	// Models supplies evidence for this API and endpoint, keyed by exact
	// model ID. An entry replaces the catalog's for that model; the catalog
	// applies only to the default endpoint.
	Models map[string]llm.ModelInfo
	// CapabilityPolicy defaults to adjust: unknown features are sent and
	// recorded, and values beyond known limits are fitted with a warning.
	// CapabilityStrict rejects both instead.
	CapabilityPolicy llm.CapabilityPolicy
	// Timeouts bounds this client's HTTP model calls. The zero value bounds
	// each call to five minutes unless Client is set; an explicit zero Total
	// removes that bound.
	Timeouts llm.HTTPTimeouts
}

// InteractionsClient implements llm.Client for Gemini chat on the
// Interactions API. Choose it for features Google ships only there; New
// (generateContent) serves everything else. It holds no per-call state and
// is safe for concurrent calls.
type InteractionsClient struct {
	client providerhttp.Client
}

var _ llm.Client = (*InteractionsClient)(nil)

// NewInteractions snapshots configuration. A custom endpoint requires a
// provider identity.
func NewInteractions(config InteractionsConfig) (*InteractionsClient, error) {
	if config.Endpoint == "" {
		config.Endpoint = DefaultInteractionsEndpoint
	}
	public := config.Endpoint == DefaultInteractionsEndpoint &&
		config.Client == nil
	if config.Provider == "" {
		if config.Endpoint != DefaultInteractionsEndpoint {
			return nil, errors.New("gemini: custom Interactions endpoint requires provider identity")
		}
		config.Provider = "google"
	}
	// The Gemini key is read only for the "google" destination, so a client
	// for another provider never sends it elsewhere.
	if config.APIKey == "" && config.Provider == "google" {
		config.APIKey = cmp.Or(
			os.Getenv("GEMINI_API_KEY"),
			os.Getenv("GOOGLE_API_KEY"),
		)
	}
	u, err := url.Parse(config.Endpoint)
	if err != nil || u.RawQuery != "" ||
		!strings.HasSuffix(u.Path, "/interactions") {
		return nil, errors.New("gemini: Interactions endpoint must end in /interactions")
	}
	// No key sends no key header, so a custom client's transport can
	// authenticate the request itself.
	headers := http.Header{}
	if config.APIKey != "" {
		headers.Set("X-Goog-Api-Key", config.APIKey)
	}
	client, err := providerhttp.NewClient(
		config.Provider,
		InteractionsAPI,
		config.Endpoint,
		config.APIKey,
		config.Client,
		headers,
		config.Models,
		config.CapabilityPolicy,
		config.Timeouts,
	)
	if err != nil {
		return nil, err
	}
	client.Classify = errorReason
	client.KeepHTML = true
	client.NoKey = providerhttp.NoAPIKey(
		config.Provider,
		config.APIKey,
		public,
		"GEMINI_API_KEY or GOOGLE_API_KEY",
	)
	return &InteractionsClient{client: client}, nil
}

// Provider returns the configured destination identity.
func (p *InteractionsClient) Provider() string {
	return p.client.Provider
}

// API returns InteractionsAPI.
func (*InteractionsClient) API() string {
	return InteractionsAPI
}

// ModelInfo returns an independent snapshot; false means the model is
// unknown. Configured knowledge wins; otherwise the catalog supplies
// documented facts for the default endpoint.
func (p *InteractionsClient) ModelInfo(model string) (llm.ModelInfo, bool) {
	return p.client.ModelInfo(model)
}

// Prepare validates input and encodes it as an Interactions request without
// contacting the API. Under the default capability policy, a reasoning token
// budget becomes the nearest thinking level and temperature is omitted, each
// recorded as an adjustment, because the API has neither field.
func (p *InteractionsClient) Prepare(
	ctx context.Context,
	input llm.Input,
) (llm.Request, error) {
	wire := interactionsCodec{origin: p.client.Origin(input.Model)}
	if err := ctx.Err(); err != nil {
		return llm.Request{}, err
	}
	if err := input.Validate(); err != nil {
		return llm.Request{}, providerhttp.Failure(
			wire.origin.Provider,
			llm.ErrorInvalidRequest,
			"%w",
			err,
		)
	}
	if len(input.OutputSchema) > 0 {
		return llm.Request{}, wire.unsupported("output_schema is not supported by this route")
	}
	if input.Settings.ParallelTools != nil {
		return llm.Request{}, wire.unsupported("parallel tool setting; remove ParallelTools")
	}
	requested := input
	input, changes, err := providercontent.Adapt(input, wire.origin)
	if err != nil {
		return llm.Request{}, err
	}
	input, budget, err := p.budgetLevel(input)
	if err != nil {
		return llm.Request{}, err
	}
	input, adjustments, err := p.client.Fit(input, interactionsLimits, nil)
	if err != nil {
		return llm.Request{}, err
	}
	if budget != nil {
		adjustments = budgetAdjustment(adjustments, *budget, input.Settings)
	}
	body, err := wire.encodeRequest(input)
	if err != nil {
		return llm.Request{}, err
	}
	return p.client.Prepare(requested, input, body, adjustments, changes)
}

// Send dispatches at most one Interactions request. Stream mode is pinned by
// Prepare; a nil sink discards previews while still collecting the result.
// When a call fails after its request may have reached the provider, the
// result's stop kind is incomplete and the result may still carry the content
// received before the failure. A call that was definitely not sent has no
// stop kind.
func (p *InteractionsClient) Send(
	ctx context.Context,
	call llm.Call,
) (result llm.Result, callErr error) {
	prepared, sink := call.Request, call.Sink
	wire := interactionsCodec{
		origin: p.client.Origin(prepared.Input().Model),
		media:  providerhttp.HasMedia(prepared.Input()),
	}
	maybeSent := false
	defer func() {
		// Warnings ride on every result, including partial ones, so a failed
		// call still explains how its request differed from the input.
		result.Warnings = prepared.Warnings()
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
		return result, callErr
	}
	raw, err := providerhttp.ReadResponse(wire.origin.Provider, resp.Body)
	if err != nil {
		return r, err
	}
	result, callErr = wire.decode(raw, r.Requested, nil)
	if callErr == nil {
		callErr = providerhttp.Complete(wire.origin.Provider, resp.Body)
	}
	return result, callErr
}
