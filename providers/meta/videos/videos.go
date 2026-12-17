// Package videos implements Meta's Videos API for Muse Video 2
// (https://dev.meta.ai/docs/muse-video). Each submission, poll, and download
// performs one HTTP request; no retry or polling loop lives here.
package videos

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/media"
	"github.com/deepnoodle-ai/dashi/model"
)

const (
	// API identifies Meta's Videos wire format at a configured destination.
	API = "meta.videos"
	// FilesAPI identifies Meta Files API IDs used as reference inputs.
	FilesAPI = "meta.files"
	// DefaultEndpoint is Meta's Model API base URL.
	DefaultEndpoint = "https://api.meta.ai/v1"
)

const museVideo2 = "muse-video-2.0"

// Config identifies a Videos API destination and its model evidence.
type Config struct {
	// Provider is the application's stable name for this destination. The
	// public endpoint defaults to "meta"; a custom endpoint requires a name.
	Provider string

	// APIKey defaults to MODEL_API_KEY, then META_API_KEY, read only when
	// Provider is "meta" and Endpoint is DefaultEndpoint. With no key for the
	// public endpoint, New and PrepareVideo still succeed and SubmitVideo
	// fails before dispatch with an error wrapping llm.ErrNoAPIKey.
	APIKey string

	// Endpoint defaults to DefaultEndpoint.
	Endpoint string

	// Client supplies transport and timeout behavior. Redirects are disabled;
	// its transport must not add its own retries.
	Client *http.Client

	// Models adds or replaces exact-model evidence scoped to API and
	// Endpoint. The public endpoint has built-in evidence for muse-video-2.0.
	Models map[string]media.ModelInfo

	// CapabilityPolicy defaults to sending unknown support and recording it;
	// CapabilityStrict rejects it. Known rejection is never overridden.
	CapabilityPolicy model.CapabilityPolicy
}

// Client is safe for concurrent calls.
type Client struct {
	provider string
	endpoint string
	apiKey   string
	noKey    error
	http     *http.Client
	scope    string
	files    content.Origin
	models   map[string]media.ModelInfo
	unknown  model.CapabilityPolicy
}

var _ media.VideoJobClient = (*Client)(nil)

// New snapshots configuration.
func New(config Config) (*Client, error) {
	if config.Endpoint == "" {
		config.Endpoint = DefaultEndpoint
	}
	if config.Provider == "" {
		if config.Endpoint != DefaultEndpoint {
			return nil, errors.New("videos: custom endpoint requires provider identity")
		}
		config.Provider = "meta"
	}
	if strings.TrimSpace(config.Provider) != config.Provider {
		return nil, errors.New("videos: invalid provider identity")
	}
	if config.APIKey == "" && config.Provider == "meta" &&
		config.Endpoint == DefaultEndpoint {
		config.APIKey = os.Getenv("MODEL_API_KEY")
		if config.APIKey == "" {
			config.APIKey = os.Getenv("META_API_KEY")
		}
	}
	var noKey error
	if config.APIKey == "" && config.Endpoint == DefaultEndpoint &&
		config.Client == nil {
		noKey = fmt.Errorf(
			"%w: set MODEL_API_KEY, META_API_KEY, or Config.APIKey",
			llm.ErrNoAPIKey,
		)
	}
	parsed, err := url.Parse(config.Endpoint)
	if err != nil || parsed.Host == "" ||
		(parsed.Scheme != "https" && parsed.Scheme != "http") ||
		parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return nil, errors.New("videos: invalid API base endpoint")
	}
	if !config.CapabilityPolicy.Valid() {
		return nil, errors.New("videos: invalid capability policy")
	}
	models := map[string]media.ModelInfo{}
	if config.Endpoint == DefaultEndpoint {
		models[museVideo2] = builtInMuseVideo2(config.Endpoint)
	}
	for name, info := range config.Models {
		if err := info.Validate(); err != nil {
			return nil, fmt.Errorf("videos: model %q: %w", name, err)
		}
		if info.Video == nil {
			return nil, fmt.Errorf("videos: model %q has no video capabilities", name)
		}
		if info.Evidence.Model != name || info.Evidence.API != API ||
			info.Evidence.Endpoint != config.Endpoint {
			return nil, fmt.Errorf(
				"videos: model %q evidence does not match this endpoint",
				name,
			)
		}
		models[name] = info.Clone()
	}
	return &Client{
		provider: config.Provider,
		endpoint: config.Endpoint,
		apiKey:   config.APIKey,
		noKey:    noKey,
		http:     config.Client,
		scope:    credentialScope(API, config.Endpoint, config.APIKey),
		files: content.Origin{
			Provider: config.Provider,
			API:      FilesAPI,
			Scope:    credentialScope(FilesAPI, config.Endpoint, config.APIKey),
		},
		models:  models,
		unknown: config.CapabilityPolicy.Resolved(),
	}, nil
}

func builtInMuseVideo2(endpoint string) media.ModelInfo {
	return media.ModelInfo{
		Video: &media.VideoCapabilities{
			Generate:     model.SupportSupported,
			Edit:         model.SupportSupported,
			Extend:       model.SupportSupported,
			FirstFrame:   model.SupportUnsupported,
			LastFrame:    model.SupportUnsupported,
			Resolutions:  []string{"720p"},
			MinDuration:  minDuration,
			MaxDuration:  maxDuration,
			AspectRatios: slices.Clone(supportedAspectRatios),
		},
		Evidence: model.ModelEvidence{
			Model:       museVideo2,
			API:         API,
			Endpoint:    endpoint,
			Owner:       "Dashi",
			Source:      "https://dev.meta.ai/docs/muse-video",
			Method:      model.EvidenceDocumentation,
			QualifiedAt: time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
		},
	}
}

func credentialScope(api, endpoint, credential string) string {
	data, _ := json.Marshal([]string{api, endpoint, credential})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// Provider returns the configured destination name.
func (c *Client) Provider() string {
	return c.provider
}

// API returns the Videos wire format name.
func (*Client) API() string {
	return API
}

// FileOrigin binds a Meta Files API ID to this endpoint and credential.
func (c *Client) FileOrigin() content.Origin {
	return c.files
}

// ModelInfo returns an independently owned capability snapshot.
func (c *Client) ModelInfo(name string) (media.ModelInfo, bool) {
	info, ok := c.models[name]
	return info.Clone(), ok
}

// PrepareVideo validates the input, checks model evidence, and freezes the
// exact JSON body SubmitVideo will dispatch. It performs no network request.
func (c *Client) PrepareVideo(ctx context.Context,
	input media.VideoInput) (media.VideoRequest, error) {
	return c.PrepareVideoWithOptions(ctx, input, Options{})
}

// PrepareVideoWithOptions freezes Meta-specific controls (reference audio
// clips and safety identifier) with the request.
func (c *Client) PrepareVideoWithOptions(ctx context.Context,
	input media.VideoInput, options Options) (media.VideoRequest, error) {
	options = options.clone()
	if err := ctx.Err(); err != nil {
		return media.VideoRequest{}, err
	}
	if err := input.Validate(); err != nil {
		return media.VideoRequest{}, c.failure(media.ErrorInvalidRequest, err)
	}
	info, known := c.ModelInfo(input.Model)
	var capabilities media.VideoCapabilities
	if known {
		capabilities = *info.Video
	}
	unverified, err := capabilities.Check(input, c.unknown)
	if err != nil {
		return media.VideoRequest{}, c.failure(media.ErrorUnsupported, err)
	}
	body, err := encodeVideo(input, options, c.files, c.videoOriginMatch)
	if err != nil {
		return media.VideoRequest{}, c.failure(media.ErrorUnsupported, err)
	}
	var optionBytes json.RawMessage
	if options.hasValues() {
		optionBytes, err = json.Marshal(options)
		if err != nil {
			return media.VideoRequest{}, c.failure(media.ErrorInvalidRequest, err)
		}
	}
	snapshot := media.VideoRequestSnapshot{
		Origin:           c.origin(input.Model),
		Input:            input,
		Effective:        input.Settings,
		Body:             body,
		ContentType:      "application/json",
		ProviderOptions:  optionBytes,
		CapabilityPolicy: c.unknown,
		Unverified:       unverified,
	}
	if known {
		snapshot.ModelInfo = &info
	}
	request, err := media.NewVideoRequest(snapshot)
	if err != nil {
		return media.VideoRequest{}, c.failure(media.ErrorInvalidRequest, err)
	}
	return request, nil
}

// SubmitVideo makes one remote submission attempt. Transport or server failure
// can leave acceptance unknown; callers must record that it is unknown.
func (c *Client) SubmitVideo(ctx context.Context,
	request media.VideoRequest) (media.Submission, error) {
	input := request.Input()
	rejected := media.Submission{State: media.SubmissionRejected}
	if request.Origin() != c.origin(input.Model) {
		return rejected, c.failure(
			media.ErrorInvalidRequest,
			errors.New("prepared video request belongs to another destination"),
		)
	}
	if c.noKey != nil {
		return rejected, c.failure(media.ErrorAuthentication, c.noKey)
	}
	if err := ctx.Err(); err != nil {
		return rejected, err
	}
	raw, responseID, err := c.do(
		ctx,
		http.MethodPost,
		"videos",
		request.Body(),
		request.ContentType(),
		maxJobResponseBytes,
		false,
	)
	if err != nil {
		state := media.SubmissionUnknown
		failure, ok := errors.AsType[*media.Error](err)
		if ok && knownRejectedStatus(failure.Status) {
			state = media.SubmissionRejected
		}
		return media.Submission{State: state}, err
	}
	wire, err := decodeJobWire(raw)
	if err != nil || strings.TrimSpace(wire.ID) == "" {
		return media.Submission{State: media.SubmissionUnknown},
			c.failure(
				media.ErrorProtocol,
				errors.New("video submission returned no usable id"),
			)
	}
	job := media.Job{
		ID:     wire.ID,
		Kind:   media.KindVideo,
		Origin: request.Origin(),
	}
	submission := media.Submission{
		State:      media.SubmissionAccepted,
		Job:        &job,
		ResponseID: responseID,
	}
	if wire.Model != "" {
		submission.Served = model.ModelRef{Provider: c.provider, Model: wire.Model}
	}
	if err := submission.Validate(); err != nil {
		return media.Submission{State: media.SubmissionUnknown},
			c.failure(media.ErrorProtocol, err)
	}
	return submission, nil
}

// PollVideo makes one status request for an accepted job. Completed output is
// downloaded by FetchVideo.
func (c *Client) PollVideo(ctx context.Context,
	job media.Job) (media.JobPoll, error) {
	if err := job.Validate(); err != nil {
		return media.JobPoll{}, c.failure(media.ErrorInvalidRequest, err)
	}
	if job.ID == "." || job.ID == ".." {
		return media.JobPoll{}, c.failure(
			media.ErrorInvalidRequest,
			fmt.Errorf("video job ID %q is a path dot segment", job.ID),
		)
	}
	if job.Kind != media.KindVideo || job.Origin != c.origin(job.Origin.Model) {
		return media.JobPoll{}, c.failure(
			media.ErrorInvalidRequest,
			errors.New("video job belongs to another destination"),
		)
	}
	raw, _, err := c.do(
		ctx,
		http.MethodGet,
		"videos/"+url.PathEscape(job.ID),
		nil,
		"",
		maxJobResponseBytes,
		false,
	)
	if err != nil {
		return media.JobPoll{}, err
	}
	wire, err := decodeJobWire(raw)
	if err != nil {
		return media.JobPoll{}, c.failure(media.ErrorProtocol, err)
	}
	poll := media.JobPoll{Job: job}
	if wire.Model != "" {
		poll.Served = model.ModelRef{Provider: c.provider, Model: wire.Model}
	}
	switch wire.Status {
	case "queued", "in_progress":
		poll.State = media.JobPending
	case "completed":
		poll.State = media.JobSucceeded
	case "failed":
		poll.State = media.JobFailed
		poll.Failure = wire.failureMessage()
	default:
		return media.JobPoll{}, c.failure(
			media.ErrorProtocol,
			fmt.Errorf("unexpected video job status %q", wire.Status),
		)
	}
	if err := poll.Validate(); err != nil {
		return media.JobPoll{}, c.failure(media.ErrorProtocol, err)
	}
	return poll, nil
}

// FetchVideo downloads the completed MP4 from /v1/videos/{id}/content.
func (c *Client) FetchVideo(ctx context.Context,
	poll media.JobPoll) (media.Result, error) {
	if err := ctx.Err(); err != nil {
		return media.Result{}, err
	}
	if err := poll.Validate(); err != nil {
		return media.Result{}, c.failure(media.ErrorInvalidRequest, err)
	}
	if poll.Job.ID == "." || poll.Job.ID == ".." {
		return media.Result{}, c.failure(
			media.ErrorInvalidRequest,
			fmt.Errorf("video job ID %q is a path dot segment", poll.Job.ID),
		)
	}
	if poll.Job.Kind != media.KindVideo ||
		poll.Job.Origin != c.origin(poll.Job.Origin.Model) {
		return media.Result{}, c.failure(
			media.ErrorInvalidRequest,
			errors.New("video job belongs to another destination"),
		)
	}
	if poll.State != media.JobSucceeded {
		return media.Result{}, c.failure(
			media.ErrorInvalidRequest,
			errors.New("video output is not ready"),
		)
	}
	data, _, err := c.do(
		ctx,
		http.MethodGet,
		"videos/"+url.PathEscape(poll.Job.ID)+"/content",
		nil,
		"",
		maxVideoDownloadBytes,
		true,
	)
	if err != nil {
		return media.Result{}, err
	}
	if len(data) == 0 {
		return media.Result{}, c.failure(
			media.ErrorProtocol,
			errors.New("video content download returned empty body"),
		)
	}
	block := content.VideoBlock(content.Source{
		Data:     data,
		MIMEType: "video/mp4",
	})
	result := media.Result{
		Kind:       media.KindVideo,
		Content:    []content.Block{block},
		Requested:  model.ModelRef{Provider: c.provider, Model: poll.Job.Origin.Model},
		Served:     poll.Served,
		API:        API,
		ResponseID: poll.Job.ID,
		RawUsage:   slices.Clone(poll.RawUsage),
	}
	if err := result.Validate(); err != nil {
		return media.Result{}, c.failure(media.ErrorProtocol, err)
	}
	return result, nil
}

func (c *Client) origin(modelName string) content.Origin {
	return content.Origin{
		Provider: c.provider,
		API:      API,
		Model:    modelName,
		Scope:    c.scope,
	}
}

func (c *Client) videoOriginMatch(origin content.Origin) bool {
	return origin.Provider == c.provider &&
		origin.API == API &&
		origin.Scope == c.scope
}

func (c *Client) failure(category media.ErrorCategory, err error) error {
	return &media.Error{Provider: c.provider, Category: category, Cause: err}
}

const (
	maxJobResponseBytes   = 4 << 20
	maxVideoDownloadBytes = 512 << 20
)

func (c *Client) do(
	ctx context.Context,
	method, path string,
	body []byte,
	contentType string,
	maxBytes int64,
	expectVideo bool,
) ([]byte, string, error) {
	if c.noKey != nil {
		return nil, "", c.failure(media.ErrorAuthentication, c.noKey)
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	endpoint, err := url.JoinPath(c.endpoint, path)
	if err != nil {
		return nil, "", c.failure(media.ErrorInvalidRequest, err)
	}
	httpRequest, err := http.NewRequestWithContext(
		ctx,
		method,
		endpoint,
		bytes.NewReader(body),
	)
	if err != nil {
		return nil, "", c.failure(media.ErrorInvalidRequest, err)
	}
	httpRequest.Header.Set("Authorization", "Bearer "+c.apiKey)
	if contentType != "" {
		httpRequest.Header.Set("Content-Type", contentType)
	}
	httpClient := http.Client{Timeout: 5 * time.Minute}
	if c.http != nil {
		httpClient = *c.http
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	response, err := httpClient.Do(httpRequest)
	if err != nil {
		return nil, "", c.failure(media.ErrorTransport, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, "", c.httpError(response)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return nil, "", c.failure(media.ErrorTransport, err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, "", c.failure(
			media.ErrorProtocol,
			fmt.Errorf("video response exceeds %d bytes", maxBytes),
		)
	}
	if expectVideo {
		mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
		if mediaType != "" && !strings.HasPrefix(mediaType, "video/") &&
			mediaType != "application/octet-stream" {
			return nil, "", c.failure(
				media.ErrorProtocol,
				fmt.Errorf("video content download returned %q", mediaType),
			)
		}
	}
	return raw, response.Header.Get("X-Request-Id"), nil
}

func (c *Client) httpError(response *http.Response) error {
	const maxErrorBytes = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maxErrorBytes))
	if err != nil {
		return c.failure(media.ErrorTransport, err)
	}
	providerError := providerhttp.NewError(
		response.StatusCode,
		string(body),
		providerhttp.WithErrorHeader(response.Header),
	)
	category := media.ErrorInvalidRequest
	switch {
	case response.StatusCode == http.StatusUnauthorized ||
		response.StatusCode == http.StatusForbidden:
		category = media.ErrorAuthentication
	case response.StatusCode == http.StatusTooManyRequests:
		category = media.ErrorRateLimited
	case response.StatusCode == http.StatusUnsupportedMediaType:
		category = media.ErrorUnsupported
	case response.StatusCode >= http.StatusInternalServerError:
		category = media.ErrorOverloaded
	}
	retryAfter, _ := providerError.RetryAfter()
	return &media.Error{
		Provider:   c.provider,
		Category:   category,
		Status:     response.StatusCode,
		Code:       providerError.Code(),
		Body:       slices.Clone(body),
		RetryAfter: retryAfter,
		Retryable:  retryableStatus(response.StatusCode),
	}
}

func retryableStatus(status int) bool {
	switch status {
	case 429, 502, 503, 504:
		return true
	}
	return false
}

func knownRejectedStatus(status int) bool {
	if status < 400 || status >= 500 {
		return false
	}
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly,
		http.StatusTooManyRequests:
		return false
	}
	return true
}
