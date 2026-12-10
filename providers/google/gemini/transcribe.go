package gemini

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/model"
	"github.com/deepnoodle-ai/dashi/money"
	"github.com/deepnoodle-ai/dashi/speech"
)

// TranscriptionAPI identifies speech recognition through GenerateContent with
// an audio transcription config.
const TranscriptionAPI = API

// DefaultTranscriptionEndpoint is the Gemini API route for transcription. It
// is v1beta because v1 refuses audioTranscriptionConfig.
const DefaultTranscriptionEndpoint = DefaultEndpoint

// Transcription limits from Google's Gemini Transcribe 1 page and launch
// post (read 2026-12-10).
const (
	// maxTranscriptionBodyBytes is the inline request limit, 20 MB, which
	// holds about 15 MB of audio after base64.
	maxTranscriptionBodyBytes = 20_000_000
	maxVocabularyTerms        = 1000
	maxVocabularyTermBytes    = 1 << 10
	maxTranscriptionResponse  = 32 << 20
	maxTranscriptionError     = 64 << 10
)

// Built-in transcription models. gemini-3.5-transcribe is the previous
// generation, with a 98,304-token input limit (about an hour of audio).
const (
	transcribeModel       = "gemini-transcribe-1"
	legacyTranscribeModel = "gemini-3.5-transcribe"
)

var transcribeDocumentationDate = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

// transcribePrices are the Gemini API paid-tier list prices per million
// tokens (https://ai.google.dev/gemini-api/docs/pricing, read 2026-12-10).
// Vertex prices are not applied.
var transcribePrices = map[string]llm.Pricing{
	transcribeModel:       transcribePricing("1.25", "7.50"),
	legacyTranscribeModel: transcribePricing("2.00", "12.00"),
}

func transcribePricing(input, output string) llm.Pricing {
	return llm.Pricing{
		Currency:  "USD",
		UpdatedAt: "2026-12-10",
		Reference: "https://ai.google.dev/gemini-api/docs/pricing",
		// Google lists no cache price for these models, so any cached
		// tokens are priced as input and cache writes need no count.
		Base: llm.Rates{
			Input:      money.MustParseAmount(input),
			Output:     money.MustParseAmount(output),
			CacheRead:  money.MustParseAmount(input),
			CacheWrite: money.MustParseAmount(input),
		},
	}
}

// TranscriptionConfig describes one Gemini API or Vertex AI destination for
// batch speech recognition. The zero value uses the Gemini API with
// GEMINI_API_KEY or GOOGLE_API_KEY.
type TranscriptionConfig struct {
	// Provider defaults to "google", or "google-vertex" with Vertex. A
	// custom Endpoint requires it.
	Provider string
	// APIKey defaults to GEMINI_API_KEY, then GOOGLE_API_KEY, read only for
	// the "google" provider. With no key, New and Prepare still succeed and
	// Send fails before dispatch.
	APIKey string
	// Vertex selects Vertex AI with Application Default Credentials.
	Vertex bool
	// Project defaults to GOOGLE_CLOUD_PROJECT.
	Project string
	// Location defaults to GOOGLE_CLOUD_LOCATION, then GOOGLE_CLOUD_REGION,
	// then "us". Gemini Transcribe runs only in the us and eu
	// multi-regions, so "global" and us-* regions become "us" and europe-*
	// regions become "eu". Other values fail.
	Location string
	// CredentialScope names the credential principal in request origins
	// without storing the credential. It defaults to "project:" + Project.
	CredentialScope string
	// Endpoint must contain {model}:generateContent.
	Endpoint string
	// Client supplies transport and timeout. With Vertex and a Client,
	// Dashi adds no token. Redirects are not followed.
	Client *http.Client
}

// TranscriptionClient transcribes recorded audio with Gemini Transcribe. It
// is safe for concurrent use and never retries a call.
type TranscriptionClient struct {
	config TranscriptionConfig
	http   http.Client
	// auth attaches Dashi's own ADC token; nil off Vertex or with a Client.
	auth *vertexAuth
}

var _ speech.Recognizer = (*TranscriptionClient)(nil)

func (*TranscriptionClient) String() string {
	return "gemini.TranscriptionClient{credentials redacted}"
}

func (c *TranscriptionClient) GoString() string { return c.String() }

// NewTranscription resolves the destination. It does not look for Vertex
// credentials; the first send does.
func NewTranscription(config TranscriptionConfig) (*TranscriptionClient, error) {
	defaultEndpoint := DefaultTranscriptionEndpoint
	defaultProvider := "google"
	if config.Vertex {
		if config.APIKey != "" {
			return nil, errors.New("gemini: Vertex uses Application Default Credentials; remove APIKey")
		}
		config.Project = cmp.Or(config.Project, os.Getenv("GOOGLE_CLOUD_PROJECT"))
		if config.Project == "" {
			return nil, errors.New("gemini: Vertex requires a project: set Project or GOOGLE_CLOUD_PROJECT")
		}
		location, err := transcriptionLocation(config.Location)
		if err != nil {
			return nil, err
		}
		config.Location = location
		config.CredentialScope = cmp.Or(config.CredentialScope, "project:"+config.Project)
		defaultEndpoint = fmt.Sprintf(
			"https://%s/v1/projects/%s/locations/%s/publishers/google/models/{model}:generateContent",
			vertexHost(location), url.PathEscape(config.Project), url.PathEscape(location),
		)
		defaultProvider = "google-vertex"
	}
	config.Endpoint = cmp.Or(config.Endpoint, defaultEndpoint)
	if config.Provider == "" {
		if config.Endpoint != defaultEndpoint {
			return nil, errors.New("gemini: custom transcription endpoint requires provider identity")
		}
		config.Provider = defaultProvider
	}
	if !config.Vertex && config.APIKey == "" && config.Provider == "google" {
		config.APIKey = cmp.Or(os.Getenv("GEMINI_API_KEY"), os.Getenv("GOOGLE_API_KEY"))
	}
	if strings.TrimSpace(config.APIKey) != config.APIKey {
		return nil, errors.New("gemini: API key has surrounding whitespace")
	}
	if err := validateMediaEndpoint(config.Endpoint, ":generateContent"); err != nil {
		return nil, err
	}
	u, _ := url.Parse(config.Endpoint)
	if config.Vertex && config.Client == nil && config.Endpoint != defaultEndpoint &&
		(u.Scheme != "https" || !isVertexHost(u.Host)) {
		return nil, errors.New("gemini: Vertex endpoint outside an https Vertex AI host requires a Client")
	}
	c := &TranscriptionClient{config: config, http: http.Client{Timeout: 10 * time.Minute}}
	if config.Client != nil {
		c.http = *config.Client
	}
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if config.Vertex && config.Client == nil {
		c.auth = newVertexAuth()
	}
	return c, nil
}

// transcriptionLocation maps a Vertex location to the multi-region that
// serves Gemini Transcribe.
func transcriptionLocation(configured string) (string, error) {
	value, source := configured, "Location"
	for _, name := range []string{"GOOGLE_CLOUD_LOCATION", "GOOGLE_CLOUD_REGION"} {
		if value != "" {
			break
		}
		value, source = os.Getenv(name), name
	}
	switch {
	case value == "", value == "global", value == "us", strings.HasPrefix(value, "us-"):
		return "us", nil
	case value == "eu", strings.HasPrefix(value, "europe-"):
		return "eu", nil
	}
	return "", fmt.Errorf(
		"gemini: Gemini Transcribe runs only in the us and eu locations; %s is %q",
		source, value,
	)
}

// Provider returns the configured destination identity.
func (c *TranscriptionClient) Provider() string { return c.config.Provider }

// ModelInfo returns documentation evidence for gemini-transcribe-1 and
// gemini-3.5-transcribe at this client's endpoint. Other models may still be
// sent; they have no model info.
func (c *TranscriptionClient) ModelInfo(name string) (speech.ModelInfo, bool) {
	source := "https://docs.cloud.google.com/gemini/platform/models/gemini/transcribe-1"
	switch name {
	case transcribeModel:
	case legacyTranscribeModel:
		source = "https://docs.cloud.google.com/gemini/platform/models/gemini/3-5-transcribe"
	default:
		return speech.ModelInfo{}, false
	}
	return speech.ModelInfo{
		Recognition: &speech.RecognitionCapabilities{
			Batch:       model.SupportSupported,
			Streaming:   model.SupportUnsupported,
			Diarization: model.SupportSupported,
			InputMIMETypes: []string{
				"audio/wav", "audio/mpeg", "audio/flac", "audio/ogg",
				"audio/aiff", "audio/aac",
			},
			Granularities: []speech.TimestampGranularity{
				speech.TimestampSegment, speech.TimestampWord,
			},
		},
		Evidence: model.ModelEvidence{
			Model: name, API: TranscriptionAPI, Endpoint: c.endpoint(name),
			Owner: "Dashi", Method: model.EvidenceDocumentation,
			Source: source, QualifiedAt: transcribeDocumentationDate,
		},
	}, true
}

func (c *TranscriptionClient) endpoint(name string) string {
	return strings.ReplaceAll(c.config.Endpoint, "{model}", url.PathEscape(name))
}

func (c *TranscriptionClient) origin(name string) content.Origin {
	credential := c.config.APIKey
	if c.config.Vertex {
		credential = c.config.CredentialScope
	}
	scopeData, _ := json.Marshal([]string{TranscriptionAPI, c.endpoint(name), credential})
	sum := sha256.Sum256(scopeData)
	return content.Origin{
		Provider: c.Provider(), API: TranscriptionAPI, Model: name,
		Scope: fmt.Sprintf("%x", sum),
	}
}

type preparedGeminiTranscription struct {
	client  *TranscriptionClient
	summary speech.TranscriptionSummary
	body    []byte
	// granularity is the result's segment shape; words reports that the
	// request asked Google for word timestamps.
	granularity speech.TimestampGranularity
	words       bool
}

func (*preparedGeminiTranscription) String() string {
	return "gemini.TranscriptionRequest{body redacted}"
}

func (r *preparedGeminiTranscription) GoString() string { return r.String() }

func (r *preparedGeminiTranscription) Summary() speech.TranscriptionSummary {
	s := r.summary
	s.ModelInfo = s.ModelInfo.Clone()
	return s
}

// PrepareTranscription validates one recording and freezes a GenerateContent
// body without remote work.
//
// Audio is inline WAV, MP3, FLAC, OGG, AIFF, or AAC, identified from its
// bytes, or raw pcm_s16le with Format, which is sent as WAV. Other audio
// with a declared audio/* MIME type is sent as declared. On Vertex, a gs://
// URL with a MIME type is sent by reference. The body must stay within
// Google's 20 MB inline limit.
//
// Language is sent as a BCP-47 hint and Vocabulary as custom vocabulary (at
// most 1,000 terms). Prompt is refused: Gemini Transcribe has no free-text
// prompt, so put names and jargon in Vocabulary. Granularity word returns one
// segment per word. Granularity segment, or Diarization alone, returns one
// segment per stretch of speech: a new segment starts at a speaker change
// and at a pause of 500 ms or more. Both ask Google for word timestamps.
func (c *TranscriptionClient) PrepareTranscription(ctx context.Context,
	in speech.TranscribeInput) (speech.TranscriptionRequest, error) {
	if err := ctx.Err(); err != nil {
		return nil, transcribeFail(speech.ErrorCanceled, err)
	}
	if err := in.Validate(); err != nil {
		return nil, transcribeFail(speech.ErrorInvalidRequest, err)
	}
	if in.Prompt != "" {
		return nil, transcribeFail(speech.ErrorUnsupported, errors.New(
			"prompt unsupported: Gemini Transcribe has none; put names and jargon in Vocabulary"))
	}
	if strings.TrimSpace(in.Model) != in.Model || strings.ContainsAny(in.Model, "/?#") {
		return nil, transcribeFail(speech.ErrorInvalidRequest,
			errors.New("model name must be a bare model ID"))
	}
	if in.Language != "" && !validLanguageTag(in.Language) {
		return nil, transcribeFail(speech.ErrorInvalidRequest,
			errors.New("language must be a BCP-47 code such as en-US"))
	}
	if len(in.Vocabulary) > maxVocabularyTerms {
		return nil, transcribeFail(speech.ErrorInvalidRequest,
			fmt.Errorf("vocabulary has %d terms; Gemini Transcribe accepts at most %d",
				len(in.Vocabulary), maxVocabularyTerms))
	}
	for _, term := range in.Vocabulary {
		if strings.TrimSpace(term) == "" || !utf8.ValidString(term) ||
			len(term) > maxVocabularyTermBytes {
			return nil, transcribeFail(speech.ErrorInvalidRequest, fmt.Errorf(
				"vocabulary terms must be nonblank UTF-8 of at most %d bytes",
				maxVocabularyTermBytes))
		}
	}
	part, mimeType, inputBytes, err := c.audioPart(in.Audio)
	if err != nil {
		return nil, err
	}
	words := in.Granularity != "" || in.Diarization
	granularity := in.Granularity
	if granularity == "" && in.Diarization {
		granularity = speech.TimestampSegment
	}
	config := map[string]any{}
	if in.Language != "" {
		config["languageCodes"] = []string{in.Language}
	}
	if len(in.Vocabulary) > 0 {
		config["customVocabulary"] = in.Vocabulary
	}
	if in.Diarization {
		config["diarization"] = true
	}
	if words {
		config["wordTimestamp"] = true
	}
	body, err := json.Marshal(map[string]any{
		"contents": []any{map[string]any{
			"role": "user", "parts": []any{part},
		}},
		"generationConfig": map[string]any{"audioTranscriptionConfig": config},
	})
	if err != nil {
		return nil, transcribeFail(speech.ErrorInvalidRequest, err)
	}
	if len(body) > maxTranscriptionBodyBytes {
		hint := "use a shorter or more compressed recording"
		if c.config.Vertex {
			hint = "pass a gs:// URL instead"
		}
		return nil, transcribeFail(speech.ErrorInvalidRequest, fmt.Errorf(
			"request exceeds Google's 20 MB inline limit; %s", hint))
	}
	info, _ := c.ModelInfo(in.Model)
	return &preparedGeminiTranscription{
		client: c, body: body, granularity: granularity, words: words,
		summary: speech.TranscriptionSummary{
			Origin:        c.origin(in.Model),
			InputMIMEType: mimeType, InputBytes: inputBytes,
			Language: in.Language, ModelInfo: info,
		},
	}, nil
}

// audioPart returns the request part for the audio, its MIME type, and its
// inline size.
func (c *TranscriptionClient) audioPart(block content.Block) (map[string]any, string, int, error) {
	audio := block.Audio
	source := audio.Source
	declared := ""
	if source.MIMEType != "" {
		declared = normalizeAudioMIME(source.MIMEType)
		if declared == "" {
			return nil, "", 0, transcribeFail(speech.ErrorInvalidRequest,
				errors.New("audio MIME type does not parse"))
		}
	}
	switch {
	case source.Data != nil:
	case source.URL != "" && strings.HasPrefix(source.URL, "gs://") && c.config.Vertex:
		if declared == "" || !strings.HasPrefix(declared, "audio/") {
			return nil, "", 0, transcribeFail(speech.ErrorInvalidRequest,
				errors.New("a gs:// audio URL requires an audio MIME type"))
		}
		return map[string]any{"fileData": map[string]any{
			"fileUri": source.URL, "mimeType": declared,
		}}, declared, 0, nil
	default:
		return nil, "", 0, transcribeFail(speech.ErrorUnsupported, errors.New(
			"transcription takes inline audio, or a gs:// URL on Vertex"))
	}
	data := source.Data
	var mimeType string
	if format := audio.Format; format != nil {
		if format.Encoding != "pcm_s16le" {
			return nil, "", 0, transcribeFail(speech.ErrorUnsupported, fmt.Errorf(
				"raw %s audio is unsupported; use pcm_s16le or a container such as WAV",
				format.Encoding))
		}
		if len(data)%(2*format.Channels) != 0 || len(data) > maxTranscriptionBodyBytes {
			return nil, "", 0, transcribeFail(speech.ErrorInvalidRequest,
				errors.New("pcm_s16le audio must hold whole frames within the inline limit"))
		}
		data = wavFromPCM(data, *format)
		mimeType = "audio/wav"
	} else {
		mimeType = identifyGeminiAudio(data)
		switch {
		case mimeType != "" && declared != "" && declared != mimeType:
			return nil, "", 0, transcribeFail(speech.ErrorInvalidRequest,
				fmt.Errorf("declared audio MIME %q disagrees with the bytes (%s)", declared, mimeType))
		case mimeType == "" && strings.HasPrefix(declared, "audio/"):
			mimeType = declared
		case mimeType == "":
			return nil, "", 0, transcribeFail(speech.ErrorUnsupported, errors.New(
				"audio is not WAV, MP3, FLAC, OGG, AIFF, or AAC; declare its audio MIME type to send it anyway"))
		}
	}
	return map[string]any{"inlineData": map[string]any{
		"mimeType": mimeType, "data": data,
	}}, mimeType, len(source.Data), nil
}

// identifyGeminiAudio names the container from its leading bytes, or "".
func identifyGeminiAudio(data []byte) string {
	switch {
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) &&
		bytes.Equal(data[8:12], []byte("WAVE")):
		return "audio/wav"
	case bytes.HasPrefix(data, []byte("fLaC")):
		return "audio/flac"
	case bytes.HasPrefix(data, []byte("OggS")):
		return "audio/ogg"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("FORM")) &&
		(bytes.Equal(data[8:12], []byte("AIFF")) || bytes.Equal(data[8:12], []byte("AIFC"))):
		return "audio/aiff"
	case bytes.HasPrefix(data, []byte("ID3")):
		return "audio/mpeg"
	case len(data) >= 4 && data[0] == 0xff && data[1]&0xf6 == 0xf0:
		// ADTS: sync word, layer 00.
		return "audio/aac"
	case validMPEGAudioHeader(data):
		return "audio/mpeg"
	}
	return ""
}

// validMPEGAudioHeader checks a first MPEG audio frame header, as tagless MP3
// files start with one.
func validMPEGAudioHeader(data []byte) bool {
	if len(data) < 4 || data[0] != 0xff || data[1]&0xe0 != 0xe0 {
		return false
	}
	version := data[1] >> 3 & 0x03
	layer := data[1] >> 1 & 0x03
	bitrate := data[2] >> 4 & 0x0f
	sampleRate := data[2] >> 2 & 0x03
	return version != 0x01 && layer != 0 && bitrate != 0 &&
		bitrate != 0x0f && sampleRate != 0x03
}

func normalizeAudioMIME(value string) string {
	typeName, _, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	switch typeName {
	case "audio/wave", "audio/x-wav", "audio/vnd.wave":
		return "audio/wav"
	case "audio/mp3", "audio/x-mp3", "audio/mpeg3":
		return "audio/mpeg"
	case "audio/x-flac":
		return "audio/flac"
	case "audio/x-aiff":
		return "audio/aiff"
	case "audio/x-aac", "audio/aacp":
		return "audio/aac"
	}
	return typeName
}

// wavFromPCM wraps little-endian 16-bit PCM in a WAV header.
func wavFromPCM(pcm []byte, format content.AudioFormat) []byte {
	out := make([]byte, 44, 44+len(pcm))
	copy(out[0:], "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+len(pcm)))
	copy(out[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)
	binary.LittleEndian.PutUint16(out[20:], 1)
	binary.LittleEndian.PutUint16(out[22:], uint16(format.Channels))
	binary.LittleEndian.PutUint32(out[24:], uint32(format.SampleRateHz))
	binary.LittleEndian.PutUint32(out[28:], uint32(format.SampleRateHz*format.Channels*2))
	binary.LittleEndian.PutUint16(out[32:], uint16(format.Channels*2))
	binary.LittleEndian.PutUint16(out[34:], 16)
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(len(pcm)))
	return append(out, pcm...)
}

// validLanguageTag checks BCP-47 shape: a 2-3 letter primary subtag and
// alphanumeric subtags of 1-8 characters. It does not check registration.
func validLanguageTag(tag string) bool {
	parts := strings.Split(tag, "-")
	if len(tag) > 35 || len(parts[0]) < 2 || len(parts[0]) > 3 {
		return false
	}
	for i, part := range parts {
		if part == "" || len(part) > 8 {
			return false
		}
		for _, c := range part {
			letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
			if !letter && (i == 0 || c < '0' || c > '9') {
				return false
			}
		}
	}
	return true
}

func transcribeFail(category speech.ErrorCategory, err error) error {
	return &speech.Error{Category: category, Cause: err}
}
