package gemini

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/auth"
	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/mp4"
	"github.com/deepnoodle-ai/dashi/media"
	"github.com/deepnoodle-ai/dashi/model"
)

// vertexVideoLocation is the only region Google documents for Veo on Vertex.
const vertexVideoLocation = "us-central1"

// maxVertexFrameBytes is Vertex's documented limit for an inline input image.
const maxVertexFrameBytes = 20 << 20

// Veo limits from Google's reference-image and extension guides
// (https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/video/generate-videos-from-references
// and .../extend-videos, read 2026-11-17).
const (
	vertexMaxReferenceImages = 3
	vertexReferenceDuration  = 8 * time.Second
	vertexMinExtendSource    = time.Second
	vertexMaxExtendSource    = 30 * time.Second
)

// maxVertexOperationBytes bounds a done operation, which holds the video as
// base64: four bytes for every three, plus room for the JSON around it.
const maxVertexOperationBytes = maxVideoBytes*4/3 + 1<<20

// VertexVideoConfig describes one Vertex AI project and location for Veo
// jobs. It resolves Project and credentials as a Vertex Config does: the zero
// value reads GOOGLE_CLOUD_PROJECT and uses Application Default Credentials.
type VertexVideoConfig struct {
	// Provider defaults to "google-vertex". A custom Endpoint requires it.
	Provider string
	// Project defaults to GOOGLE_CLOUD_PROJECT.
	Project string
	// Location defaults to GOOGLE_CLOUD_LOCATION, then GOOGLE_CLOUD_REGION,
	// then "us-central1", the only region Google documents for Veo, so set
	// Location if your environment names another region. A value that
	// resolves to "global" becomes "us-central1", so a location shared with
	// model calls still works, and PrepareVideo records the change as an
	// Adjustment; any other value is used as given. gemini.New keeps its own
	// "global" default for model calls.
	Location string
	// CredentialScope names the credential principal in request origins
	// without storing the credential. It defaults to "project:" + Project.
	CredentialScope string
	// Endpoint defaults to the documented predictLongRunning URL for Project
	// and Location. It must contain {model} and end in that project and
	// location's publishers/google/models/{model}:predictLongRunning path.
	Endpoint string
	// Client supplies transport and credentials. When it is set, Dashi adds
	// no token. When it is nil, Dashi sends an ADC token with the
	// cloud-platform scope, and only to an https Vertex AI host:
	// aiplatform.googleapis.com, {location}-aiplatform.googleapis.com, or
	// aiplatform.{us,eu}.rep.googleapis.com.
	Client *http.Client
	// VideoModels adds to and replaces the built-in model info. Evidence must
	// name the model's resolved endpoint and VideoAPI.
	VideoModels      map[string]media.ModelInfo
	CapabilityPolicy model.CapabilityPolicy
}

// VertexVideoJobClient runs Veo jobs on Vertex AI. Vertex returns the video
// inline in the done operation, so the succeeded poll carries the bytes and
// FetchVideo only checks and measures them. It never retries a submission.
type VertexVideoJobClient struct {
	config VertexVideoConfig
	models map[string]media.ModelInfo
	// adc is true when Dashi attaches its own ADC token.
	adc bool
	// globalAdjusted is true when a "global" location became us-central1.
	globalAdjusted bool
	// client is the HTTP client for sends; nil means doGeminiMedia's default.
	client *http.Client
	detect func() (*auth.Credentials, error)

	mu          sync.Mutex
	credentials *auth.Credentials
}

var _ media.VideoJobClient = (*VertexVideoJobClient)(nil)

// NewVertexVideoJobs resolves the project, location, and endpoint and
// snapshots model info. It does not look for credentials; the first send
// does, so a missing ADC fails SubmitVideo before anything is sent.
func NewVertexVideoJobs(config VertexVideoConfig) (*VertexVideoJobClient, error) {
	if config.Project == "" {
		config.Project = os.Getenv("GOOGLE_CLOUD_PROJECT")
	}
	if config.Project == "" {
		return nil, errors.New("gemini: Vertex video requires a project: set Project or GOOGLE_CLOUD_PROJECT")
	}
	config.Location = cmp.Or(
		config.Location,
		os.Getenv("GOOGLE_CLOUD_LOCATION"),
		os.Getenv("GOOGLE_CLOUD_REGION"),
		vertexVideoLocation,
	)
	globalAdjusted := config.Location == "global"
	if globalAdjusted {
		config.Location = vertexVideoLocation
	}
	if config.CredentialScope == "" {
		config.CredentialScope = "project:" + config.Project
	}
	scopePath := fmt.Sprintf(
		"/projects/%s/locations/%s/publishers/google/models/{model}:predictLongRunning",
		url.PathEscape(config.Project),
		url.PathEscape(config.Location),
	)
	defaultEndpoint := "https://" + vertexHost(config.Location) + "/v1" + scopePath
	if config.Endpoint == "" {
		config.Endpoint = defaultEndpoint
	}
	if config.Provider == "" {
		if config.Endpoint != defaultEndpoint {
			return nil, errors.New("gemini: custom Vertex video endpoint requires provider identity")
		}
		config.Provider = "google-vertex"
	}
	if err := validateMediaEndpoint(
		config.Endpoint,
		":predictLongRunning",
	); err != nil {
		return nil, err
	}
	u, _ := url.Parse(config.Endpoint)
	if !strings.HasSuffix(u.Path, scopePath) {
		return nil, errors.New("gemini: Vertex video endpoint does not match project and location")
	}
	if config.Client == nil && (u.Scheme != "https" || !isVertexHost(u.Host)) {
		return nil, errors.New("gemini: Vertex video endpoint outside an https Vertex AI host requires a Client")
	}
	if !config.CapabilityPolicy.Valid() {
		return nil, errors.New("gemini: invalid unknown media capability policy")
	}
	p := &VertexVideoJobClient{
		config:         config,
		models:         map[string]media.ModelInfo{},
		adc:            config.Client == nil,
		globalAdjusted: globalAdjusted,
		detect:         vertexCredentials,
	}
	if config.Client != nil {
		client := *config.Client
		p.client = &client
		p.config.Client = &client
	}
	for _, name := range []string{
		"veo-3.1-generate-001",
		"veo-3.1-fast-generate-001",
		"veo-3.1-lite-generate-001",
	} {
		p.models[name] = p.builtInModel(name)
	}
	for name, info := range config.VideoModels {
		if err := validateMediaModelInfo(
			name,
			info,
			VideoAPI,
			p.videoURL(name),
			false,
		); err != nil {
			return nil, err
		}
		p.models[name] = info.Clone()
	}
	p.config.VideoModels = nil
	return p, nil
}

// vertexModelDate is when Dashi read Google's Veo model pages.
var vertexModelDate = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

// builtInModel returns Dashi's model info for a Vertex Veo model. Fast lists
// 4k only on copies of the price list, so its evidence is an inference.
func (p *VertexVideoJobClient) builtInModel(name string) media.ModelInfo {
	video := &media.VideoCapabilities{
		Generate:        model.SupportSupported,
		Edit:            model.SupportUnsupported,
		Extend:          model.SupportSupported,
		FirstFrame:      model.SupportSupported,
		LastFrame:       model.SupportSupported,
		Resolutions:     []string{"720p", "1080p", "4k"},
		Durations:       []time.Duration{4 * time.Second, 6 * time.Second, 8 * time.Second},
		AspectRatios:    []string{"16:9", "9:16"},
		OutputMIMETypes: []string{"video/mp4"},
	}
	evidence := model.ModelEvidence{
		Model:       name,
		API:         VideoAPI,
		Endpoint:    p.videoURL(name),
		Owner:       "Dashi",
		Source:      "https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/veo/3-1-generate",
		Method:      model.EvidenceDocumentation,
		QualifiedAt: vertexModelDate,
	}
	switch name {
	case "veo-3.1-fast-generate-001":
		evidence.Method = model.EvidenceInference
		evidence.Source += " (4k from price-list copies, untested)"
	case "veo-3.1-lite-generate-001":
		// Lite's page contradicts itself on image input, and its REST
		// steps for frames and extension name only the other two models.
		video.Resolutions = []string{"720p", "1080p"}
		video.FirstFrame = model.SupportUnknown
		video.LastFrame = model.SupportUnknown
		video.Extend = model.SupportUnknown
	}
	return media.ModelInfo{Video: video, Evidence: evidence}
}

// Provider returns the configured destination identity.
func (p *VertexVideoJobClient) Provider() string {
	return p.config.Provider
}

// VideoModelInfo returns an independent snapshot of video evidence.
func (p *VertexVideoJobClient) VideoModelInfo(name string) (media.ModelInfo, bool) {
	info, ok := p.models[name]
	return info.Clone(), ok
}

// PrepareVideo encodes a Veo request without sending it. It sends text, a
// first frame with an optional last frame, up to three asset reference
// images, or a source video to extend by 7 s. Images and videos are inline
// bytes or gs:// URLs, which Vertex reads with the project's own access;
// Dashi never fetches them. Audio is on unless Settings.DisableAudio is set,
// and the request always says which, because Google has changed its default
// before. Dashi does not apply the Gemini API's rule that 1080p and 4k need
// 8 s; Vertex decides.
func (p *VertexVideoJobClient) PrepareVideo(
	ctx context.Context,
	in media.VideoInput,
) (media.VideoRequest, error) {
	return p.PrepareVideoWithOptions(ctx, in, VertexVideoOptions{})
}

// VertexVideoOptions holds per-request Vertex Veo controls.
type VertexVideoOptions struct {
	// SafetyIdentifier is a stable end-user ID Google uses for abuse
	// detection, sent as the safety_identifier request label. Hash it before
	// sending. Vertex accepts 1 to 63 lowercase letters, digits, underscores,
	// or hyphens, so truncate a lowercase hex hash to 63 characters.
	SafetyIdentifier string `json:"safety_identifier,omitempty"`
}

// PrepareVideoWithOptions is PrepareVideo with Vertex-specific controls. The
// options and exact wire body are captured in the request.
func (p *VertexVideoJobClient) PrepareVideoWithOptions(
	ctx context.Context,
	in media.VideoInput,
	options VertexVideoOptions,
) (media.VideoRequest, error) {
	if err := ctx.Err(); err != nil {
		return media.VideoRequest{}, err
	}
	if err := in.Validate(); err != nil {
		return media.VideoRequest{}, p.failure(media.ErrorInvalidRequest, "%w", err)
	}
	if in.Operation == media.VideoEdit {
		return media.VideoRequest{}, p.failure(
			media.ErrorUnsupported,
			"Vertex Veo %s is not supported",
			in.Operation,
		)
	}
	if in.Settings.Size.Width != 0 {
		return media.VideoRequest{}, p.failure(
			media.ErrorUnsupported,
			"Vertex Veo exact size %dx%d; use resolution and aspect ratio",
			in.Settings.Size.Width,
			in.Settings.Size.Height,
		)
	}
	if err := p.checkVideoInputs(in); err != nil {
		return media.VideoRequest{}, err
	}
	if ratio := in.Settings.AspectRatio; ratio != "" &&
		ratio != "16:9" && ratio != "9:16" {
		return media.VideoRequest{}, p.failure(
			media.ErrorUnsupported,
			"Vertex Veo aspect ratio %q",
			ratio,
		)
	}
	if d := in.Settings.Duration; d != 0 &&
		d != 4*time.Second && d != 6*time.Second && d != 8*time.Second {
		return media.VideoRequest{}, p.failure(
			media.ErrorUnsupported,
			"Vertex Veo duration %s",
			d,
		)
	}
	if resolution := in.Settings.Resolution; resolution != "" &&
		resolution != "720p" && resolution != "1080p" && resolution != "4k" {
		return media.VideoRequest{}, p.failure(
			media.ErrorUnsupported,
			"Vertex Veo resolution %q",
			resolution,
		)
	}
	// https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/model-versions
	if strings.HasPrefix(in.Model, "veo-2.") ||
		strings.HasPrefix(in.Model, "veo-3.0-") {
		return media.VideoRequest{}, p.failure(
			media.ErrorUnsupported,
			"Vertex %s was retired on 2026-06-30; use a veo-3.1 model",
			in.Model,
		)
	}
	var info *media.ModelInfo
	capabilities := media.VideoCapabilities{}
	if known, ok := p.VideoModelInfo(in.Model); ok {
		info, capabilities = &known, *known.Video
	}
	unverified, err := capabilities.Check(in, p.config.CapabilityPolicy)
	if err != nil {
		return media.VideoRequest{}, p.failure(media.ErrorUnsupported, "%w", err)
	}
	var prompt []string
	for _, b := range in.Prompt {
		if b.Kind != content.KindText || len(b.Text.Citations) > 0 {
			return media.VideoRequest{}, p.failure(
				media.ErrorUnsupported,
				"Vertex Veo prompt requires uncited text",
			)
		}
		prompt = append(prompt, b.Text.Text)
	}
	hasPrompt := strings.TrimSpace(strings.Join(prompt, "")) != ""
	switch {
	case len(in.ReferenceImages) > 0 && !hasPrompt:
		return media.VideoRequest{}, p.failure(
			media.ErrorInvalidRequest,
			"Vertex Veo reference images require a nonempty text prompt",
		)
	case !hasPrompt && in.FirstFrame == nil && in.SourceVideo == nil:
		return media.VideoRequest{}, p.failure(
			media.ErrorInvalidRequest,
			"Vertex Veo requires a nonempty text prompt or first frame",
		)
	}
	instance := map[string]any{}
	if len(prompt) > 0 {
		instance["prompt"] = strings.Join(prompt, "\n\n")
	}
	for _, field := range []struct {
		name  string
		role  string
		frame *content.Block
	}{
		{"image", "first frame", in.FirstFrame},
		{"lastFrame", "last frame", in.LastFrame},
	} {
		if field.frame == nil {
			continue
		}
		encoded, err := p.vertexImage(*field.frame, field.role)
		if err != nil {
			return media.VideoRequest{}, err
		}
		instance[field.name] = encoded
	}
	if len(in.ReferenceImages) > 0 {
		references := make([]any, 0, len(in.ReferenceImages))
		for _, block := range in.ReferenceImages {
			encoded, err := p.vertexImage(block, "reference image")
			if err != nil {
				return media.VideoRequest{}, err
			}
			// Veo also takes one "style" image; VideoInput cannot say which
			// kind a reference is, so Dashi sends subjects only.
			references = append(references, map[string]any{
				"image":         encoded,
				"referenceType": "asset",
			})
		}
		instance["referenceImages"] = references
	}
	if in.SourceVideo != nil {
		encoded, err := p.vertexMedia(
			in.SourceVideo.Video.Source,
			"source video",
			[]string{"video/mp4"},
			maxVideoBytes,
		)
		if err != nil {
			return media.VideoRequest{}, err
		}
		instance["video"] = encoded
	}
	// One sample means one video and one charge.
	parameters := map[string]any{
		"sampleCount":   1,
		"generateAudio": !in.Settings.DisableAudio,
	}
	if in.Settings.AspectRatio != "" {
		parameters["aspectRatio"] = in.Settings.AspectRatio
	}
	if in.Settings.Duration != 0 {
		parameters["durationSeconds"] = int(in.Settings.Duration / time.Second)
	}
	if in.Settings.Resolution != "" {
		parameters["resolution"] = in.Settings.Resolution
	}
	wire := map[string]any{
		"instances":  []any{instance},
		"parameters": parameters,
	}
	var providerOptions json.RawMessage
	if options.SafetyIdentifier != "" {
		if !validSafetyLabel(options.SafetyIdentifier) {
			return media.VideoRequest{}, p.failure(
				media.ErrorInvalidRequest,
				"Vertex safety identifier must be 1 to 63 lowercase letters, digits, underscores, or hyphens",
			)
		}
		wire["labels"] = map[string]string{
			"safety_identifier": options.SafetyIdentifier,
		}
		providerOptions, err = json.Marshal(options)
		if err != nil {
			return media.VideoRequest{}, err
		}
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return media.VideoRequest{}, err
	}
	return media.NewVideoRequest(media.VideoRequestSnapshot{
		Origin:           p.origin(in.Model),
		Input:            in,
		Effective:        in.Settings,
		Body:             body,
		ContentType:      "application/json",
		ProviderOptions:  providerOptions,
		Adjustments:      p.adjustments(),
		ModelInfo:        info,
		CapabilityPolicy: p.config.CapabilityPolicy,
		Unverified:       unverified,
	})
}

// validSafetyLabel applies Vertex's rule for the safety_identifier label
// (https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/abuse-monitoring#pass-safety-identifier,
// read 2026-12-01).
func validSafetyLabel(value string) bool {
	if len(value) < 1 || len(value) > 63 {
		return false
	}
	for _, c := range value {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// checkVideoInputs applies Veo's rules for combining inputs, from the
// VideoGenerationModelInstance reference: a first frame excludes a video and
// reference images, a last frame needs a first frame, and reference images
// exclude both frames and a video.
func (p *VertexVideoJobClient) checkVideoInputs(in media.VideoInput) error {
	unsupported := func(format string, args ...any) error {
		return p.failure(media.ErrorUnsupported, format, args...)
	}
	if len(in.ReferenceVideos) > 0 {
		return unsupported("Vertex Veo does not take reference videos")
	}
	if in.Operation == media.VideoExtend {
		if in.SourceVideo == nil {
			return p.failure(
				media.ErrorInvalidRequest,
				"Vertex Veo extension requires SourceVideo",
			)
		}
		if in.FirstFrame != nil || in.LastFrame != nil ||
			len(in.ReferenceImages) > 0 {
			return unsupported("Vertex Veo extension takes only a source video")
		}
		// Google documents a fixed 7 s extension and no durationSeconds,
		// so Dashi sends none and refuses a requested length.
		if in.Settings.Duration != 0 {
			return unsupported("Vertex Veo extension always adds 7 s; leave Duration unset")
		}
		if in.Settings.AspectRatio != "" {
			return unsupported("Vertex Veo extension keeps the source aspect ratio")
		}
		// Zero when the caller did not record the source length.
		if d := in.SourceVideo.Video.Duration; d != 0 &&
			(d < vertexMinExtendSource || d > vertexMaxExtendSource) {
			return unsupported("Vertex Veo extends videos of 1 to 30 s, not %s", d)
		}
		return nil
	}
	if in.LastFrame != nil && in.FirstFrame == nil {
		return unsupported("Vertex Veo last frame requires a first frame")
	}
	if n := len(in.ReferenceImages); n > 0 {
		if in.FirstFrame != nil {
			return unsupported("Vertex Veo cannot combine reference images with frames")
		}
		if n > vertexMaxReferenceImages {
			return unsupported(
				"Vertex Veo takes at most %d reference images, not %d",
				vertexMaxReferenceImages,
				n,
			)
		}
		if in.Model == "veo-3.1-lite-generate-001" {
			return unsupported("%s does not take reference images", in.Model)
		}
		if d := in.Settings.Duration; d != 0 && d != vertexReferenceDuration {
			return unsupported("Vertex Veo reference images make 8 s videos, not %s", d)
		}
	}
	return nil
}

// vertexImage encodes a PNG or JPEG input image of at most 20 MB.
func (p *VertexVideoJobClient) vertexImage(
	block content.Block,
	role string,
) (map[string]any, error) {
	return p.vertexMedia(
		block.Image.Source,
		role,
		[]string{"image/png", "image/jpeg"},
		maxVertexFrameBytes,
	)
}

// vertexMedia encodes inline bytes as bytesBase64Encoded or a gs:// URL as
// gcsUri. It refuses other URLs, provider files, and application refs:
// Vertex reads only Cloud Storage, and Dashi never fetches inputs.
func (p *VertexVideoJobClient) vertexMedia(
	source content.Source,
	role string,
	mimeTypes []string,
	maxBytes int,
) (map[string]any, error) {
	source = source.WithDetectedMIMEType("")
	kinds := strings.Join(mimeTypes, " or ")
	switch {
	case source.Data != nil:
		if !slices.Contains(mimeTypes, source.MIMEType) {
			return nil, p.failure(
				media.ErrorUnsupported,
				"Vertex Veo %s requires %s, not %q",
				role,
				kinds,
				source.MIMEType,
			)
		}
		if len(source.Data) > maxBytes {
			return nil, p.failure(
				media.ErrorUnsupported,
				"Vertex Veo %s exceeds %d MB",
				role,
				maxBytes>>20,
			)
		}
		return map[string]any{
			"bytesBase64Encoded": base64.StdEncoding.EncodeToString(source.Data),
			"mimeType":           source.MIMEType,
		}, nil
	case isCloudStorageURL(source.URL):
		if !slices.Contains(mimeTypes, source.MIMEType) {
			return nil, p.failure(
				media.ErrorUnsupported,
				"Vertex Veo %s gs:// URL requires MIME type %s",
				role,
				kinds,
			)
		}
		return map[string]any{
			"gcsUri":   source.URL,
			"mimeType": source.MIMEType,
		}, nil
	}
	return nil, p.failure(
		media.ErrorUnsupported,
		"Vertex Veo %s requires inline bytes or a gs:// URL",
		role,
	)
}

// isCloudStorageURL reports whether raw names a Cloud Storage object.
func isCloudStorageURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "gs" && u.Host != "" &&
		len(u.Path) > 1 && u.User == nil && u.RawQuery == "" &&
		u.Fragment == ""
}

// adjustments records the location change, so a host sees that a "global"
// location was sent to us-central1.
func (p *VertexVideoJobClient) adjustments() []media.Adjustment {
	if !p.globalAdjusted {
		return nil
	}
	return []media.Adjustment{{
		Setting:   "location",
		Requested: "global",
		Effective: vertexVideoLocation,
		Reason:    "Google documents Veo on Vertex AI only in us-central1",
	}}
}

// SubmitVideo sends the prepared job once. A missing credential returns
// SubmissionRejected without sending; a transport failure or server-side
// ambiguity returns SubmissionUnknown, which does not authorize a resubmit.
func (p *VertexVideoJobClient) SubmitVideo(
	ctx context.Context,
	prepared media.VideoRequest,
) (media.Submission, error) {
	in := prepared.Input()
	if prepared.Origin() != p.origin(in.Model) ||
		prepared.ContentType() != "application/json" {
		return media.Submission{
			State: media.SubmissionRejected,
		}, p.failure(
			media.ErrorInvalidRequest,
			"prepared video request belongs to another destination",
		)
	}
	header, err := p.header(ctx)
	if err != nil {
		return media.Submission{State: media.SubmissionRejected}, err
	}
	raw, err := doGeminiMedia(
		ctx,
		p.Provider(),
		header,
		p.client,
		http.MethodPost,
		p.videoURL(in.Model),
		prepared.Body(),
		prepared.ContentType(),
		maxOperationBytes,
		false,
	)
	if err != nil {
		providerErr, ok := errors.AsType[*media.Error](err)
		if ok && providerErr.Status >= 400 &&
			providerErr.Status < 500 &&
			providerErr.Status != 408 &&
			providerErr.Status != 409 &&
			providerErr.Status != 425 && providerErr.Status != 429 {
			return media.Submission{State: media.SubmissionRejected}, err
		}
		return media.Submission{State: media.SubmissionUnknown}, err
	}
	// A 2xx reply means Google may have accepted and billed the job, so an
	// unusable reply is unknown, never rejected. The error keeps the raw
	// reply in Body so the host can reconcile the job by hand.
	var response struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || response.Name == "" {
		return media.Submission{State: media.SubmissionUnknown}, &media.Error{
			Provider: p.Provider(),
			Category: media.ErrorProtocol,
			Body:     raw,
			Cause: fmt.Errorf(
				"Vertex Veo accepted response has no operation name: %v",
				err,
			),
		}
	}
	if err := p.checkOperation(response.Name); err != nil {
		if providerErr, ok := errors.AsType[*media.Error](err); ok {
			providerErr.Body = raw
		}
		return media.Submission{State: media.SubmissionUnknown}, err
	}
	job := media.Job{
		ID:     response.Name,
		Kind:   media.KindVideo,
		Origin: p.origin(in.Model),
	}
	return media.Submission{State: media.SubmissionAccepted, Job: &job}, nil
}

// PollVideo reads one operation status and never resubmits the job. A
// succeeded poll carries the video bytes, up to tens of MB at 4k: persist the
// Job for restart, not a succeeded poll, and store the bytes once, from
// FetchVideo's result.
func (p *VertexVideoJobClient) PollVideo(
	ctx context.Context,
	job media.Job,
) (media.JobPoll, error) {
	if job.Kind != media.KindVideo || job.Origin != p.origin(job.Origin.Model) {
		return media.JobPoll{}, p.failure(
			media.ErrorInvalidRequest,
			"video job belongs to another destination",
		)
	}
	if err := p.checkOperation(job.ID); err != nil {
		return media.JobPoll{}, err
	}
	header, err := p.header(ctx)
	if err != nil {
		return media.JobPoll{}, err
	}
	body, _ := json.Marshal(map[string]string{"operationName": job.ID})
	// The poll URL always comes from the configuration, so an operation name
	// cannot send the token elsewhere.
	raw, err := doGeminiMedia(
		ctx,
		p.Provider(),
		header,
		p.client,
		http.MethodPost,
		strings.TrimSuffix(p.videoURL(job.Origin.Model), ":predictLongRunning")+
			":fetchPredictOperation",
		body,
		"application/json",
		maxVertexOperationBytes,
		false,
	)
	if err != nil {
		return media.JobPoll{}, err
	}
	var response struct {
		Name  string `json:"name"`
		Done  bool   `json:"done"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Response struct {
			RAIMediaFilteredCount   int      `json:"raiMediaFilteredCount"`
			RAIMediaFilteredReasons []string `json:"raiMediaFilteredReasons"`
			Videos                  []struct {
				BytesBase64Encoded []byte `json:"bytesBase64Encoded"`
				GCSURI             string `json:"gcsUri"`
				MIMEType           string `json:"mimeType"`
			} `json:"videos"`
		} `json:"response"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return media.JobPoll{}, p.failure(
			media.ErrorProtocol,
			"decode Vertex Veo operation: %w",
			err,
		)
	}
	// The reply may name the project by number or the model by a resolved
	// ID, so only the location (checked by format) and operation ID must
	// match the job.
	if response.Name != "" {
		if err := p.checkOperation(response.Name); err != nil {
			return media.JobPoll{}, err
		}
		if path.Base(response.Name) != path.Base(job.ID) {
			return media.JobPoll{}, p.failure(
				media.ErrorProtocol,
				"Vertex Veo operation identity changed",
			)
		}
	}
	poll := media.JobPoll{Job: job.Clone(), State: media.JobPending}
	if !response.Done {
		return poll, nil
	}
	if response.Error != nil {
		poll.State = media.JobFailed
		poll.Failure = cmp.Or(
			response.Error.Message,
			fmt.Sprintf("Vertex Veo operation failed with code %d", response.Error.Code),
		)
		return poll, nil
	}
	for _, video := range response.Response.Videos {
		if len(video.BytesBase64Encoded) == 0 {
			// Dashi never sets storageUri, so a Cloud Storage output is
			// unexpected and Dashi holds no credential scoped to read it.
			return media.JobPoll{}, p.failure(
				media.ErrorProtocol,
				"Vertex Veo output has no inline bytes (gcsUri %q)",
				video.GCSURI,
			)
		}
		mimeType := cmp.Or(video.MIMEType, "video/mp4")
		if !strings.HasPrefix(mimeType, "video/") {
			return media.JobPoll{}, p.failure(
				media.ErrorProtocol,
				"Vertex Veo output has non-video MIME type %q",
				mimeType,
			)
		}
		poll.Content = append(poll.Content, content.VideoBlock(content.Source{
			Data:     video.BytesBase64Encoded,
			MIMEType: mimeType,
		}))
	}
	if len(poll.Content) == 0 {
		if response.Response.RAIMediaFilteredCount > 0 {
			poll.State = media.JobFailed
			poll.Failure = "blocked by safety filters: " +
				strings.Join(response.Response.RAIMediaFilteredReasons, "; ")
			return poll, nil
		}
		return media.JobPoll{}, p.failure(
			media.ErrorProtocol,
			"completed Vertex Veo job has no generated video",
		)
	}
	poll.State = media.JobSucceeded
	return poll, nil
}

// FetchVideo returns the videos from a succeeded poll and sends nothing. It
// measures each video from the MP4 file: Video.Duration and a
// Result.VideoUsage entry. A video it cannot measure is still returned,
// without either; bill it from the recorded request.
func (p *VertexVideoJobClient) FetchVideo(
	ctx context.Context,
	poll media.JobPoll,
) (media.Result, error) {
	if err := ctx.Err(); err != nil {
		return media.Result{}, err
	}
	if err := poll.Validate(); err != nil {
		return media.Result{}, p.failure(media.ErrorInvalidRequest, "%w", err)
	}
	job := poll.Job
	if poll.State != media.JobSucceeded || job.Kind != media.KindVideo ||
		job.Origin != p.origin(job.Origin.Model) || len(poll.Content) == 0 {
		return media.Result{}, p.failure(
			media.ErrorInvalidRequest,
			"fetch requires a succeeded Vertex Veo poll",
		)
	}
	result := media.Result{
		Kind:       media.KindVideo,
		Requested:  model.ModelRef{Provider: p.Provider(), Model: job.Origin.Model},
		API:        VideoAPI,
		ResponseID: job.ID,
	}
	for i, block := range poll.Content {
		if block.Video == nil || len(block.Video.Source.Data) == 0 {
			return media.Result{}, p.failure(
				media.ErrorInvalidRequest,
				"Vertex Veo poll output has no inline video",
			)
		}
		output := content.VideoBlock(content.Source{
			Data:     slices.Clone(block.Video.Source.Data),
			MIMEType: block.Video.Source.MIMEType,
		})
		if info, err := mp4.Probe(output.Video.Source.Data); err == nil {
			output.Video.Duration = info.Duration
			result.VideoUsage = append(result.VideoUsage, media.VideoUsage{
				ContentIndex: i,
				Duration:     info.Duration,
				Width:        info.Width,
				Height:       info.Height,
				Resolution:   videoResolution(info.Width, info.Height),
				Audio:        info.Audio,
			})
		}
		result.Content = append(result.Content, output)
	}
	if err := result.Validate(); err != nil {
		return media.Result{}, p.failure(media.ErrorProtocol, "%w", err)
	}
	return result, nil
}

// videoResolution names the tier of the shorter edge, or "" for other sizes.
func videoResolution(width, height int) string {
	switch min(width, height) {
	case 720:
		return "720p"
	case 1080:
		return "1080p"
	case 2160:
		return "4k"
	}
	return ""
}

// header returns the request credential headers. With a configured Client it
// adds none. It detects ADC on first use and keeps it; a failed detection is
// not kept, so the next send tries again. auth.Credentials caches and
// refreshes the token.
func (p *VertexVideoJobClient) header(ctx context.Context) (http.Header, error) {
	if !p.adc {
		return nil, nil
	}
	p.mu.Lock()
	credentials := p.credentials
	if credentials == nil {
		var err error
		credentials, err = p.detect()
		if err != nil {
			p.mu.Unlock()
			return nil, p.failure(
				media.ErrorAuthentication,
				"find Application Default Credentials: %w",
				err,
			)
		}
		p.credentials = credentials
	}
	p.mu.Unlock()
	token, err := credentials.Token(ctx)
	if err != nil {
		return nil, p.failure(media.ErrorAuthentication, "get access token: %w", err)
	}
	header := http.Header{}
	header.Set("Authorization", cmp.Or(token.Type, "Bearer")+" "+token.Value)
	// User credentials need a quota project for Vertex, as in Config.
	quota, err := credentials.QuotaProjectID(ctx)
	if err != nil {
		return nil, p.failure(media.ErrorAuthentication, "get quota project: %w", err)
	}
	if quota != "" {
		header.Set("X-Goog-User-Project", quota)
	}
	return header, nil
}

// checkOperation accepts only
// projects/{project}/locations/{location}/publishers/google/models/{model}/operations/{id}.
// The location must match. The project, model, and ID are checked by format
// only: Vertex may name the project by number or the model by the ID it
// resolved, and a paid job must stay pollable. The name only goes into the
// poll's JSON body; the poll URL always comes from the configuration.
func (p *VertexVideoJobClient) checkOperation(operation string) error {
	parts := strings.Split(operation, "/")
	if len(parts) != 10 ||
		parts[0] != "projects" || !projectSegment(parts[1]) ||
		parts[2] != "locations" || parts[3] != p.config.Location ||
		parts[4] != "publishers" || parts[5] != "google" ||
		parts[6] != "models" || !modelSegment(parts[7]) ||
		parts[8] != "operations" || !operationSegment(parts[9]) {
		return p.failure(
			media.ErrorProtocol,
			"Vertex Veo operation %q does not belong to this location",
			operation,
		)
	}
	return nil
}

// projectSegment accepts a project ID or number.
func projectSegment(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(c rune) bool {
		return c != '-' && c != '_' && !isASCIIAlnum(c)
	})
}

// modelSegment accepts a model ID such as veo-3.1-generate-001 or
// imagegeneration@006.
func modelSegment(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(c rune) bool {
		return c != '-' && c != '_' && c != '.' && c != '@' && !isASCIIAlnum(c)
	})
}

// operationSegment accepts any printable ASCII ID without spaces; the split
// on "/" already removed slashes.
func operationSegment(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(c rune) bool {
		return c <= ' ' || c > '~'
	})
}

func isASCIIAlnum(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func (p *VertexVideoJobClient) videoURL(name string) string {
	return strings.ReplaceAll(p.config.Endpoint, "{model}", url.PathEscape(name))
}

func (p *VertexVideoJobClient) origin(name string) content.Origin {
	scopeData, _ := json.Marshal([]string{
		VideoAPI,
		p.videoURL(name),
		p.config.CredentialScope,
	})
	sum := sha256.Sum256(scopeData)
	return content.Origin{
		Provider: p.Provider(),
		API:      VideoAPI,
		Model:    name,
		Scope:    fmt.Sprintf("%x", sum),
	}
}

func (p *VertexVideoJobClient) failure(
	category media.ErrorCategory,
	format string,
	args ...any,
) error {
	return mediaFailure(p.Provider(), category, format, args...)
}
