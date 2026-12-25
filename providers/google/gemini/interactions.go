package gemini

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/deepnoodle-ai/dashi/internal/providercontent"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// InteractionsConfig describes one Gemini API or Vertex AI destination for
// chat on the Interactions API. Each request is stateless: it sends
// store:false and the whole history, and Google keeps nothing between calls.
type InteractionsConfig struct {
	// Provider is the application's stable name for this destination. It
	// defaults to "google", or "google-vertex" with Vertex, for the default
	// endpoint; a custom endpoint needs an explicit name.
	Provider string
	// APIKey defaults to GEMINI_API_KEY, then GOOGLE_API_KEY, read only for
	// the "google" provider so the key never reaches another destination,
	// and never for Vertex. With no key for the default endpoint,
	// NewInteractions and Prepare still succeed and Send fails before
	// dispatch with an error wrapping llm.ErrNoAPIKey.
	APIKey string
	// Vertex selects Google's Vertex AI backend, authenticated with
	// Application Default Credentials. An API key with Vertex is refused.
	Vertex bool
	// Project defaults to GOOGLE_CLOUD_PROJECT and is required with Vertex.
	Project string
	// Location defaults to GOOGLE_CLOUD_LOCATION, then GOOGLE_CLOUD_REGION,
	// then "global". Interactions on Vertex runs only in global, us, and eu.
	// A us-* or europe-* region is sent to us or eu, and each request records
	// that as a location adjustment with a warning; any other location fails
	// NewInteractions.
	Location string
	// CredentialScope applies to Vertex only. It names the credential
	// principal in replay origins without storing the credential, and
	// defaults to "project:" + Project.
	CredentialScope string
	// Endpoint defaults to DefaultInteractionsEndpoint, the v1beta route that
	// carries Google's newest features. A v1 URL ending in /interactions
	// selects the stable route. With Vertex it defaults to
	// https://{host}/v1/projects/{project}/locations/{location}/interactions.
	Endpoint string
	// Client supplies transport and timeout behavior. Redirects are
	// disabled; its transport must not retry requests internally. Its own
	// Timeout still applies. With Vertex and a supplied Client, Dashi adds no
	// token: the Client authenticates. Without one, Dashi sends an ADC token,
	// and only to an https Vertex AI host.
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
	// each call to fifteen minutes unless Client is set; an explicit zero Total
	// removes that bound.
	Timeouts llm.HTTPTimeouts
	// Retries controls how a failed model call is sent again within one
	// Send. The zero value uses the llm.HTTPRetries defaults.
	Retries llm.HTTPRetries
}

// InteractionsClient implements llm.Client for Gemini chat on the
// Interactions API. Choose it for features Google ships only there; New
// (generateContent) serves everything else. It holds no per-call state and
// is safe for concurrent calls.
type InteractionsClient struct {
	client providerhttp.Client
	// auth attaches Dashi's ADC token on Vertex; nil otherwise.
	auth *vertexAuth
	// location records a Vertex region sent to its multi-region, so every
	// request warns about it; nil otherwise.
	location *llm.Adjustment
	// vertex reports a Vertex AI destination.
	vertex bool
}

var _ llm.Client = (*InteractionsClient)(nil)

// NewInteractions snapshots configuration. A custom endpoint requires a
// provider identity. With Vertex it resolves the project and location but
// does not look for credentials; the first send does, so missing ADC fails
// before anything is sent.
func NewInteractions(config InteractionsConfig) (*InteractionsClient, error) {
	defaultEndpoint := DefaultInteractionsEndpoint
	defaultProvider := "google"
	var location *llm.Adjustment
	if config.Vertex {
		if config.APIKey != "" {
			return nil, errors.New("gemini: Vertex Interactions uses Application Default Credentials; remove APIKey")
		}
		config.Project = cmp.Or(config.Project, os.Getenv("GOOGLE_CLOUD_PROJECT"))
		if config.Project == "" {
			return nil, errors.New("gemini: Vertex Interactions requires a project: set Project or GOOGLE_CLOUD_PROJECT")
		}
		var err error
		config.Location, location, err = interactionsLocation(config.Location)
		if err != nil {
			return nil, err
		}
		config.CredentialScope = cmp.Or(config.CredentialScope, "project:"+config.Project)
		defaultEndpoint = "https://" + vertexHost(config.Location) + "/v1" + vertexInteractionsPath(config)
		defaultProvider = "google-vertex"
	}
	if config.Endpoint == "" {
		config.Endpoint = defaultEndpoint
	}
	public := !config.Vertex && config.Endpoint == DefaultInteractionsEndpoint &&
		config.Client == nil
	if config.Provider == "" {
		if config.Endpoint != defaultEndpoint {
			return nil, errors.New("gemini: custom Interactions endpoint requires provider identity")
		}
		config.Provider = defaultProvider
	}
	// The Gemini key is read only for the "google" destination, so a client
	// for another provider never sends it elsewhere.
	if !config.Vertex && config.APIKey == "" && config.Provider == "google" {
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
	credential := config.APIKey
	if config.Vertex {
		if !strings.HasSuffix(u.Path, vertexInteractionsPath(config)) {
			return nil, errors.New("gemini: Vertex Interactions endpoint does not match project and location")
		}
		// Dashi attaches its own ADC token only on an https Vertex AI host,
		// so a mistyped endpoint never receives a cloud-platform token.
		if config.Client == nil && (u.Scheme != "https" || !isVertexHost(u.Host)) {
			return nil, errors.New("gemini: Vertex Interactions endpoint outside an https Vertex AI host requires a Client")
		}
		credential = config.CredentialScope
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
		credential,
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
	client.Classify = errorReason
	client.KeepHTML = true
	client.NoKey = providerhttp.NoAPIKey(
		config.Provider,
		config.APIKey,
		public,
		"GEMINI_API_KEY or GOOGLE_API_KEY",
	)
	// Google documents its tool search for the Gemini API only. Without
	// CanDefer, Vertex sends every tool in full and ModelInfo reports no
	// tool search, for catalog and configured models alike.
	if !config.Vertex {
		client.CanDefer = canDeferInteractions
	}
	p := &InteractionsClient{client: client, location: location, vertex: config.Vertex}
	if config.Vertex && config.Client == nil {
		p.auth = newVertexAuth()
	}
	return p, nil
}

// interactionsLocation resolves the Vertex location. Interactions runs only
// in global, us, and eu, so a us-* or europe-* region becomes its
// multi-region, returned as an adjustment to record on each request. Any
// other value fails, naming where it came from.
func interactionsLocation(configured string) (string, *llm.Adjustment, error) {
	value, source := configured, "Location"
	for _, name := range []string{"GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_REGION"} {
		if value != "" {
			break
		}
		value, source = os.Getenv(name), name
	}
	var effective string
	switch {
	case value == "":
		return "global", nil, nil
	case value == "global" || value == "us" || value == "eu":
		return value, nil, nil
	case strings.HasPrefix(value, "us-"):
		effective = "us"
	case strings.HasPrefix(value, "europe-"):
		effective = "eu"
	default:
		return "", nil, fmt.Errorf(
			"gemini: Vertex Interactions runs only in the global, us, and eu locations; %s is %q",
			source, value,
		)
	}
	requested, _ := json.Marshal(value)
	sent, _ := json.Marshal(effective)
	return effective, &llm.Adjustment{
		Field:     llm.SettingLocation,
		Action:    llm.AdjustmentClamp,
		Requested: requested,
		Effective: sent,
		Reason: fmt.Sprintf(
			"Vertex Interactions runs only in global, us, and eu; %s %q sent to the %s multi-region",
			source, value, effective,
		),
	}, nil
}

// vertexInteractionsPath is the project and location part of a Vertex
// Interactions URL, after the API version.
func vertexInteractionsPath(config InteractionsConfig) string {
	return fmt.Sprintf(
		"/projects/%s/locations/%s/interactions",
		url.PathEscape(config.Project),
		url.PathEscape(config.Location),
	)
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
// documented facts for the default endpoint. On Vertex, tool search is
// reported unsupported whatever the knowledge says, so the runner uses
// Dashi's search there.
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
	wire := interactionsCodec{origin: p.client.Origin(input.Model), vertex: p.vertex}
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
	if input.Settings.ParallelTools != nil {
		return llm.Request{}, wire.unsupported("parallel tool setting; remove ParallelTools")
	}
	requested := input
	// Function tools the model can load go deferred behind Google's
	// tool_search; with none left deferred the request offers no search,
	// and replayed searches drop under the shared rule.
	input = p.client.FitDeferLoading(input)
	var searchName string
	if slices.ContainsFunc(input.Tools, func(d tool.Definition) bool { return d.DeferLoading }) {
		searchName = toolSearchTool
	}
	input, changes, err := providercontent.Adapt(
		input,
		wire.origin,
		providercontent.AdaptOptions{ToolSearchTool: searchName, ServerPrefixedLoadedTools: true},
	)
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
	if p.location != nil {
		adjustments = append(adjustments, p.location.Clone())
	}
	body, err := wire.encodeRequest(input)
	if err != nil {
		return llm.Request{}, err
	}
	return p.client.Prepare(requested, input, body, adjustments, changes)
}

// Send sends one Interactions request, sending it again after a transient
// failure as Config.Retries allows (see llm.HTTPRetries). Stream mode is
// pinned by Prepare; a nil sink discards previews while still collecting the
// result.
// When a call fails after its request may have reached the provider, the
// result's stop kind is incomplete and the result may still carry the content
// received before the failure. A call that was definitely not sent has no
// stop kind.
func (p *InteractionsClient) Send(ctx context.Context, call llm.Call) (llm.Result, error) {
	return p.client.Retry(ctx, call, p.send)
}

// send performs one dispatch of call for Send.
func (p *InteractionsClient) send(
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
	client := p.client
	if p.auth != nil {
		header, err := p.auth.header(ctx)
		if err != nil {
			return r, providerhttp.NotDispatched(
				wire.origin.Provider,
				llm.ErrorAuthentication,
				"%w",
				err,
			)
		}
		client.Headers = client.Headers.Clone()
		for name, values := range header {
			client.Headers[name] = values
		}
	}
	resp, err := client.Post(ctx, prepared)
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
		if callErr == nil && len(prepared.Input().OutputSchema) > 0 {
			callErr = validateOutput(wire.origin.Provider, &result, prepared.Input().OutputSchema)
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
	if callErr == nil && len(prepared.Input().OutputSchema) > 0 {
		callErr = validateOutput(wire.origin.Provider, &result, prepared.Input().OutputSchema)
	}
	return result, callErr
}
