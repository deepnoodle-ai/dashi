// Package speech implements ElevenLabs batch speech: text to speech and
// Scribe transcription. Each prepared request owns its wire bytes and Send
// makes one attempt.
//
// Eleven v4 (eleven_v4) is served only by ElevenLabs' Text to Dialogue API.
// The client sends it there as a one-speaker dialogue, so callers use the same
// SynthesizeInput for every model; Synthesis.API says which API was used.
//
// The default HTTP timeout is one hour and covers the upload plus ElevenLabs'
// processing, so large Scribe uploads fit. Shorten it with a ctx deadline or
// Config.Client. A timeout after the upload leaves the outcome unknown: the
// call may have been billed.
package speech

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/model"
	"github.com/deepnoodle-ai/dashi/speech"
)

const (
	// TextToSpeechAPI is POST /v1/text-to-speech/{voice_id}.
	TextToSpeechAPI = "elevenlabs.text_to_speech"
	// TextToDialogueAPI is POST /v1/text-to-dialogue, the only HTTP API that
	// serves Eleven v4.
	TextToDialogueAPI = "elevenlabs.text_to_dialogue"
	// SpeechToTextAPI is POST /v1/speech-to-text (Scribe).
	SpeechToTextAPI = "elevenlabs.speech_to_text"

	provider = "elevenlabs"
	endpoint = "https://api.elevenlabs.io/v1"
	// defaultVoice is George, a premade voice in ElevenLabs' examples.
	defaultVoice = "JBFqnCBsd6RMkjVDRZzb"
	// liveOnlyModel is served only over ElevenLabs' dialogue websocket.
	liveOnlyModel = "eleven_v4_turbo"

	// maxUploadBytes: ElevenLabs takes files under 5.0 GB.
	maxUploadBytes  = 5_000_000_000 - 1
	maxFormOverhead = 256 << 10
	maxJSONBytes    = 32 << 20
	maxErrorBytes   = 64 << 10
	maxKeyterms     = 1000
	maxKeytermRunes = 50
	maxKeytermWords = 5
	minSpeed        = 0.7
	maxSpeed        = 1.2

	// defaultTimeout covers a whole call, upload and processing included.
	defaultTimeout = time.Hour
	// slowestCharsPerSecond is a conservative speaking rate: long, slow
	// speech still fits the synthesis response cap.
	slowestCharsPerSecond = 10
	// synthesisMarginBytes covers ID3 tags and frame padding.
	synthesisMarginBytes = 1 << 20
	// mp3BytesPerSecond is the byte rate of mp3_44100_128.
	mp3BytesPerSecond = 128_000 / 8
)

var documentationDate = time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

// synthesisModel records what Dashi knows about one text-to-speech model.
type synthesisModel struct {
	api string
	// maxRunes is ElevenLabs' documented character limit per request.
	maxRunes int
	// speed reports whether the model applies voice_settings.speed.
	speed bool
	// language reports whether the model accepts language_code.
	language bool
}

var synthesisModels = map[string]synthesisModel{
	"eleven_multilingual_v2": {TextToSpeechAPI, 10_000, true, false},
	"eleven_flash_v2_5":      {TextToSpeechAPI, 40_000, true, true},
	// eleven_turbo_v2_5 is deprecated in favor of eleven_flash_v2_5.
	"eleven_turbo_v2_5": {TextToSpeechAPI, 40_000, true, true},
	"eleven_v3":         {TextToSpeechAPI, 5_000, false, true},
	// ElevenLabs' models page lists 100,000 characters for eleven_v4, but its
	// pricing page (elevenlabs.io/pricing/api, "Maximum request size") and its
	// Go SDK README both say 10,000; Dashi uses the smaller figure.
	"eleven_v4": {TextToDialogueAPI, 10_000, false, true},
}

var transcribeModels = []string{"scribe_v3", "scribe_v2"}

// pcmRates are the sample rates of ElevenLabs' pcm_* output formats.
var pcmRates = []int{8000, 16000, 22050, 24000, 32000, 44100, 48000}

// Config chooses credentials and an optional HTTP transport for the public
// ElevenLabs endpoint.
type Config struct {
	// APIKey falls back to ELEVENLABS_API_KEY.
	APIKey string
	// Client is the HTTP client to use. Its Timeout covers the upload plus
	// ElevenLabs' processing; zero means one hour, long enough for a large
	// Scribe upload. Use a shorter Timeout or a ctx deadline to fail sooner.
	// A timeout after the upload leaves the outcome unknown.
	Client *http.Client
}

// Client is safe for concurrent calls. It has no mutable per-call state.
type Client struct {
	apiKey string
	http   http.Client
	scope  string
}

func (*Client) String() string {
	return "elevenlabs.speech.Client{credentials redacted}"
}

func (c *Client) GoString() string { return c.String() }

var _ speech.Recognizer = (*Client)(nil)
var _ speech.Synthesizer = (*Client)(nil)

// New constructs a public-endpoint client. Missing credentials are permitted
// for offline preparation; Send then fails before dispatch.
func New(config Config) (*Client, error) {
	key := config.APIKey
	if key == "" {
		key = os.Getenv("ELEVENLABS_API_KEY")
	}
	if strings.TrimSpace(key) != key {
		return nil, errors.New("speech: API key has surrounding whitespace")
	}
	httpClient := http.Client{Timeout: defaultTimeout}
	if config.Client != nil {
		httpClient = *config.Client
		if httpClient.Timeout <= 0 {
			httpClient.Timeout = defaultTimeout
		}
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	scopeBytes, _ := json.Marshal([]string{endpoint, key})
	scopeHash := sha256.Sum256(scopeBytes)
	return &Client{apiKey: key, http: httpClient,
		scope: hex.EncodeToString(scopeHash[:])}, nil
}

// ModelInfo returns documentation evidence for the qualified models at the
// public /v1 endpoint: scribe_v3 and scribe_v2 for transcription;
// eleven_multilingual_v2, eleven_flash_v2_5, eleven_turbo_v2_5, eleven_v3,
// and eleven_v4 for synthesis. Evidence.API names the API the client sends
// the model to. It does not claim a live probe.
func (*Client) ModelInfo(name string) (speech.ModelInfo, bool) {
	if slices.Contains(transcribeModels, name) {
		return speech.ModelInfo{
			Recognition: &speech.RecognitionCapabilities{
				Batch:       model.SupportSupported,
				Streaming:   model.SupportUnsupported,
				Diarization: model.SupportSupported,
				Granularities: []speech.TimestampGranularity{
					speech.TimestampSegment, speech.TimestampWord,
				},
				FrameFormats: []content.AudioFormat{scribePCM},
			},
			Evidence: model.ModelEvidence{
				Model: name, API: SpeechToTextAPI, Endpoint: endpoint,
				Owner: "Dashi", Method: model.EvidenceDocumentation,
				Source:      "https://elevenlabs.io/docs/api-reference/speech-to-text/convert",
				QualifiedAt: documentationDate,
			},
		}, true
	}
	m, ok := synthesisModels[name]
	if !ok {
		return speech.ModelInfo{}, false
	}
	formats := make([]content.AudioFormat, 0, len(pcmRates))
	for _, rate := range pcmRates {
		formats = append(formats, content.AudioFormat{
			Encoding: "pcm_s16le", SampleRateHz: rate, Channels: 1,
		})
	}
	source := "https://elevenlabs.io/docs/api-reference/text-to-speech/convert"
	if m.api == TextToDialogueAPI {
		source = "https://elevenlabs.io/docs/api-reference/text-to-dialogue/convert"
	}
	return speech.ModelInfo{
		Synthesis: &speech.SynthesisCapabilities{
			Batch:           model.SupportSupported,
			OutputMIMETypes: []string{"audio/mpeg", "audio/pcm"},
			FrameFormats:    formats,
		},
		Evidence: model.ModelEvidence{
			Model: name, API: m.api, Endpoint: endpoint,
			Owner: "Dashi", Method: model.EvidenceDocumentation,
			Source: source, QualifiedAt: documentationDate,
		},
	}, true
}

// scribePCM is the raw layout Scribe accepts as file_format=pcm_s16le_16.
var scribePCM = content.AudioFormat{
	Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1,
}

type preparedTranscription struct {
	client      *Client
	summary     speech.TranscriptionSummary
	body        []byte
	ctype       string
	granularity speech.TimestampGranularity
	diarize     bool
	keyterms    bool
}

func (*preparedTranscription) String() string {
	return "speech.TranscriptionRequest{body redacted}"
}

func (r *preparedTranscription) GoString() string { return r.String() }

func (r *preparedTranscription) Summary() speech.TranscriptionSummary {
	s := r.summary
	s.ModelInfo = s.ModelInfo.Clone()
	return s
}

type preparedSynthesis struct {
	client  *Client
	summary speech.SynthesisSummary
	// path includes the voice and output_format query.
	path   string
	body   []byte
	format *content.AudioFormat
	// maxBytes caps the audio reply: the largest legal output for this
	// model and output format.
	maxBytes int64
}

func (*preparedSynthesis) String() string {
	return "speech.SynthesisRequest{body redacted}"
}

func (r *preparedSynthesis) GoString() string { return r.String() }

func (r *preparedSynthesis) Summary() speech.SynthesisSummary {
	s := r.summary
	s.ModelInfo = s.ModelInfo.Clone()
	return s
}

// PrepareTranscription validates one complete inline recording and freezes a
// multipart request without remote work. Vocabulary is sent as keyterms;
// Prompt is refused because Scribe has no prompt.
func (c *Client) PrepareTranscription(ctx context.Context,
	in speech.TranscribeInput) (speech.TranscriptionRequest, error) {
	if err := ctx.Err(); err != nil {
		return nil, fail(speech.ErrorCanceled, err)
	}
	if err := in.Validate(); err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	if !slices.Contains(transcribeModels, in.Model) {
		return nil, fail(speech.ErrorUnsupported,
			fmt.Errorf("model %q is not a qualified Scribe batch model", in.Model))
	}
	if in.Prompt != "" {
		return nil, fail(speech.ErrorUnsupported,
			errors.New("Scribe has no prompt; put names and jargon in Vocabulary"))
	}
	if in.Language != "" && !validLanguage(in.Language, 3) {
		return nil, fail(speech.ErrorInvalidRequest,
			errors.New("language must be a lowercase ISO 639-1 or 639-3 code"))
	}
	if err := validKeyterms(in.Vocabulary); err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	source := in.Audio.Audio.Source
	if source.Data == nil {
		return nil, fail(speech.ErrorUnsupported,
			errors.New("transcription requires inline audio"))
	}
	if len(source.Data) > maxUploadBytes {
		return nil, fail(speech.ErrorInvalidRequest,
			errors.New("audio must be under 5.0 GB"))
	}
	var mimeType, filename, fileFormat string
	if format := in.Audio.Audio.Format; format != nil {
		if *format != scribePCM {
			return nil, fail(speech.ErrorUnsupported,
				errors.New("raw audio must be 16 kHz mono pcm_s16le"))
		}
		mimeType, filename, fileFormat = "application/octet-stream", "audio.pcm", "pcm_s16le_16"
	} else {
		var err error
		mimeType, err = inputMIME(source.Data, source.MIMEType)
		if err != nil {
			return nil, fail(speech.ErrorInvalidRequest, err)
		}
		filename = "audio" + extension(mimeType)
	}
	granularity := in.Granularity
	if granularity == "" && in.Diarization {
		granularity = speech.TimestampSegment
	}
	timestamps := "none"
	if granularity != "" {
		timestamps = "word"
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	values := [][]byte{source.Data, []byte(in.Model), []byte(in.Language),
		[]byte(timestamps), []byte(strconv.FormatBool(in.Diarization))}
	for _, term := range in.Vocabulary {
		values = append(values, []byte(term))
	}
	// A boundary derived from the form's values keeps the body the same for
	// the same input.
	err := writer.SetBoundary(providerhttp.MultipartBoundary(values...))
	if err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition",
		fmt.Sprintf(`form-data; name="file"; filename=%q`, filename))
	header.Set("Content-Type", mimeType)
	part, err := writer.CreatePart(header)
	if err == nil {
		_, err = part.Write(source.Data)
	}
	field := func(name, value string) {
		if err == nil {
			err = writer.WriteField(name, value)
		}
	}
	field("model_id", in.Model)
	field("timestamps_granularity", timestamps)
	if fileFormat != "" {
		field("file_format", fileFormat)
	}
	if in.Language != "" {
		field("language_code", in.Language)
	}
	if in.Diarization {
		field("diarize", "true")
	}
	for _, term := range in.Vocabulary {
		field("keyterms", term)
	}
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	if body.Len() > maxUploadBytes+maxFormOverhead {
		return nil, fail(speech.ErrorInvalidRequest,
			errors.New("prepared multipart body exceeds bound"))
	}
	info, _ := c.ModelInfo(in.Model)
	return &preparedTranscription{
		client: c, body: body.Bytes(), ctype: writer.FormDataContentType(),
		granularity: granularity, diarize: in.Diarization,
		keyterms: len(in.Vocabulary) > 0,
		summary: speech.TranscriptionSummary{
			Origin:        c.origin(SpeechToTextAPI, in.Model),
			InputMIMEType: mimeType, InputBytes: len(source.Data),
			Language: in.Language, ModelInfo: info,
		},
	}, nil
}

// PrepareSynthesis validates text and voice controls and freezes one call.
// eleven_v4 goes to Text to Dialogue as a one-speaker dialogue; the other
// models go to Text to Speech. Output is MP3 (44.1 kHz, 128 kb/s) unless
// Format asks for mono pcm_s16le, which returns raw audio/pcm.
func (c *Client) PrepareSynthesis(ctx context.Context,
	in speech.SynthesizeInput) (speech.SynthesisRequest, error) {
	if err := ctx.Err(); err != nil {
		return nil, fail(speech.ErrorCanceled, err)
	}
	if err := in.Validate(); err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	if in.Model == liveOnlyModel {
		return nil, fail(speech.ErrorUnsupported,
			errors.New("eleven_v4_turbo is served only over ElevenLabs' dialogue websocket; use eleven_v4"))
	}
	m, ok := synthesisModels[in.Model]
	if !ok {
		return nil, fail(speech.ErrorUnsupported,
			fmt.Errorf("model %q is not a qualified ElevenLabs synthesis model", in.Model))
	}
	if in.Instructions != "" {
		return nil, fail(speech.ErrorUnsupported,
			errors.New("ElevenLabs has no instructions field; eleven_v3 and eleven_v4 read audio tags such as [whispers] in Text"))
	}
	if !utf8.ValidString(in.Text) || utf8.RuneCountInString(in.Text) > m.maxRunes {
		return nil, fail(speech.ErrorInvalidRequest,
			fmt.Errorf("text must be UTF-8 and at most %d characters for %s",
				m.maxRunes, in.Model))
	}
	if in.Language != "" {
		if !m.language {
			return nil, fail(speech.ErrorUnsupported,
				fmt.Errorf("%s does not accept a language code", in.Model))
		}
		if !validLanguage(in.Language, 2) {
			return nil, fail(speech.ErrorInvalidRequest,
				errors.New("language must be a lowercase ISO 639-1 code"))
		}
	}
	voice := in.Voice
	if voice == "" {
		voice = defaultVoice
	}
	if !validVoiceID(voice) {
		return nil, fail(speech.ErrorInvalidRequest,
			errors.New("voice must be an ElevenLabs voice ID"))
	}
	speed := 1.0
	if in.Speed != nil {
		speed = *in.Speed
		if !m.speed && speed != 1 {
			return nil, fail(speech.ErrorUnsupported,
				fmt.Errorf("%s does not apply speed; use eleven_multilingual_v2 or eleven_flash_v2_5", in.Model))
		}
		if speed < minSpeed || speed > maxSpeed {
			return nil, fail(speech.ErrorUnsupported,
				errors.New("speed must be between 0.7 and 1.2"))
		}
	}
	outputFormat, outputMIME, format, err := synthesisOutput(in)
	if err != nil {
		return nil, err
	}
	bytesPerSecond := mp3BytesPerSecond
	if format != nil {
		bytesPerSecond = format.SampleRateHz * 2
	}

	var path string
	var body []byte
	query := "?output_format=" + url.QueryEscape(outputFormat)
	language := in.Language
	if m.api == TextToDialogueAPI {
		type dialogueInput struct {
			Text    string `json:"text"`
			VoiceID string `json:"voice_id"`
		}
		path = "/text-to-dialogue" + query
		body, err = json.Marshal(struct {
			Inputs       []dialogueInput `json:"inputs"`
			ModelID      string          `json:"model_id"`
			LanguageCode string          `json:"language_code,omitempty"`
		}{[]dialogueInput{{in.Text, voice}}, in.Model, language})
	} else {
		type voiceSettings struct {
			Speed float64 `json:"speed"`
		}
		var settings *voiceSettings
		if in.Speed != nil && m.speed {
			settings = &voiceSettings{speed}
		}
		path = "/text-to-speech/" + url.PathEscape(voice) + query
		body, err = json.Marshal(struct {
			Text          string         `json:"text"`
			ModelID       string         `json:"model_id"`
			LanguageCode  string         `json:"language_code,omitempty"`
			VoiceSettings *voiceSettings `json:"voice_settings,omitempty"`
		}{in.Text, in.Model, language, settings})
	}
	if err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	info, _ := c.ModelInfo(in.Model)
	return &preparedSynthesis{
		client: c, path: path, body: body, format: format,
		maxBytes: synthesisCap(m.maxRunes, bytesPerSecond),
		summary: speech.SynthesisSummary{
			Origin:         c.origin(m.api, in.Model),
			OutputMIMEType: outputMIME, TextRunes: utf8.RuneCountInString(in.Text),
			Voice: voice, Speed: speed, ModelInfo: info,
		},
	}, nil
}

// synthesisCap bounds the reply for maxRunes of text spoken at
// slowestCharsPerSecond in a format of bytesPerSecond.
func synthesisCap(maxRunes, bytesPerSecond int) int64 {
	seconds := int64(maxRunes+slowestCharsPerSecond-1) / slowestCharsPerSecond
	return seconds*int64(bytesPerSecond) + synthesisMarginBytes
}

// synthesisOutput maps the requested media type and layout to an ElevenLabs
// output_format.
func synthesisOutput(in speech.SynthesizeInput) (string, string, *content.AudioFormat, error) {
	if in.Format == nil {
		if in.OutputMIMEType != "" && in.OutputMIMEType != "audio/mpeg" {
			return "", "", nil, fail(speech.ErrorUnsupported,
				errors.New("output must be audio/mpeg, or audio/pcm with a Format"))
		}
		return "mp3_44100_128", "audio/mpeg", nil, nil
	}
	f := *in.Format
	if (in.OutputMIMEType != "" && in.OutputMIMEType != "audio/pcm") ||
		f.Encoding != "pcm_s16le" || f.Channels != 1 ||
		!slices.Contains(pcmRates, f.SampleRateHz) {
		return "", "", nil, fail(speech.ErrorUnsupported,
			errors.New("raw output must be mono pcm_s16le at 8, 16, 22.05, 24, 32, 44.1, or 48 kHz"))
	}
	return "pcm_" + strconv.Itoa(f.SampleRateHz), "audio/pcm", &f, nil
}

func (c *Client) origin(api, name string) content.Origin {
	return content.Origin{
		Provider: provider,
		API:      api,
		Model:    name,
		Scope:    c.scope,
	}
}

func fail(category speech.ErrorCategory, err error) error {
	return &speech.Error{Category: category, Cause: err}
}

// validLanguage accepts a lowercase code of two letters, or of two or three
// letters when maxLen is 3. It does not check that the code is assigned.
func validLanguage(language string, maxLen int) bool {
	if len(language) < 2 || len(language) > maxLen {
		return false
	}
	for _, c := range language {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

// validVoiceID accepts the alphanumeric IDs ElevenLabs assigns.
func validVoiceID(voice string) bool {
	if len(voice) == 0 || len(voice) > 64 {
		return false
	}
	for _, c := range voice {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

// validKeyterms applies ElevenLabs' documented keyterm limits.
func validKeyterms(terms []string) error {
	if len(terms) > maxKeyterms {
		return fmt.Errorf("vocabulary has more than %d terms", maxKeyterms)
	}
	for _, term := range terms {
		if term == "" || !utf8.ValidString(term) ||
			utf8.RuneCountInString(term) > maxKeytermRunes ||
			len(strings.Fields(term)) > maxKeytermWords ||
			strings.ContainsAny(term, `<>{}[]\`) {
			return fmt.Errorf("each vocabulary term must be 1-%d characters, at most %d words, without <>{}[]\\",
				maxKeytermRunes, maxKeytermWords)
		}
	}
	return nil
}

// inputMIME returns the media type to upload: the declared type when it is
// audio or video, else the type sniffed from the bytes. A declared type that
// contradicts MP3 or WAV bytes is refused.
func inputMIME(data []byte, declared string) (string, error) {
	sniffed := normalizeMIME(content.DetectMIMEType(data, ""))
	if !mediaMIME(sniffed) {
		sniffed = ""
		if validMPEGFrameHeader(data) {
			sniffed = "audio/mpeg"
		}
	}
	if declared == "" {
		if sniffed == "" {
			return "", errors.New("audio type is not recognizable; declare an audio MIME type")
		}
		return sniffed, nil
	}
	declared = normalizeMIME(declared)
	if !mediaMIME(declared) {
		return "", errors.New("declared MIME type must be audio or video")
	}
	// Only MP3 and WAV are identified with confidence; MP4 and Ogg
	// containers hold audio or video under several declared names.
	if (sniffed == "audio/mpeg" || sniffed == "audio/wav") && sniffed != declared {
		return "", errors.New("declared audio MIME disagrees with bytes")
	}
	return declared, nil
}

func mediaMIME(value string) bool {
	return strings.HasPrefix(value, "audio/") || strings.HasPrefix(value, "video/") ||
		value == "application/ogg"
}

func normalizeMIME(value string) string {
	typeName, _, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	switch typeName {
	case "audio/wave", "audio/x-wav":
		return "audio/wav"
	case "audio/mp3":
		return "audio/mpeg"
	case "application/ogg":
		return "audio/ogg"
	}
	return typeName
}

func extension(mimeType string) string {
	switch mimeType {
	case "audio/mpeg":
		return ".mp3"
	case "audio/wav":
		return ".wav"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "audio/ogg":
		return ".ogg"
	case "audio/aiff":
		return ".aiff"
	case "audio/mp4", "audio/m4a", "audio/x-m4a", "video/mp4":
		return ".mp4"
	case "audio/webm", "video/webm":
		return ".webm"
	}
	return ""
}

func (c *Client) do(ctx context.Context, path, ctype string,
	body []byte) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		endpoint+path, bytes.NewReader(body))
	if err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	request.Header.Set("xi-api-key", c.apiKey)
	request.Header.Set("Content-Type", ctype)
	response, err := c.http.Do(request)
	if err != nil {
		category := speech.ErrorTransport
		if ctx.Err() != nil {
			category = speech.ErrorCanceled
		}
		return nil, &speech.Error{Category: category, Cause: err,
			RemoteOutcomeUnknown: true}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		raw, readErr := io.ReadAll(io.LimitReader(response.Body, maxErrorBytes+1))
		if readErr != nil {
			category := speech.ErrorTransport
			if ctx.Err() != nil {
				category = speech.ErrorCanceled
			}
			return nil, &speech.Error{
				Category:             category,
				Status:               response.StatusCode,
				RemoteOutcomeUnknown: response.StatusCode >= 500,
				Cause:                readErr,
			}
		}
		return nil, httpFailure(response, raw)
	}
	if response.StatusCode != http.StatusOK {
		// 202 means a webhook delivery Dashi never requests.
		response.Body.Close()
		return nil, &speech.Error{
			Category: speech.ErrorProtocol, Status: response.StatusCode,
			RemoteOutcomeUnknown: true,
			Cause:                fmt.Errorf("unexpected HTTP %d", response.StatusCode),
		}
	}
	return response, nil
}

// httpFailure classifies a rejection. ElevenLabs sends
// {"detail":{"code":...,"status":...}}; status is the legacy name for code.
// The provider's message is omitted.
func httpFailure(response *http.Response, raw []byte) error {
	truncated := len(raw) > maxErrorBytes
	var envelope struct {
		Detail json.RawMessage `json:"detail"`
	}
	var detail struct {
		Code   string `json:"code"`
		Status string `json:"status"`
		Param  string `json:"param"`
	}
	// A 422 from request validation lists the rejected fields by location.
	var fields []struct {
		Loc []any `json:"loc"`
	}
	if !truncated && json.Unmarshal(raw, &envelope) == nil {
		if json.Unmarshal(envelope.Detail, &detail) != nil {
			_ = json.Unmarshal(envelope.Detail, &fields)
		}
	}
	code := safeProviderCode(detail.Code)
	if code == "" {
		code = safeProviderCode(detail.Status)
	}
	param := safeProviderCode(detail.Param)
	if param == "" && len(fields) > 0 {
		param = fieldLocation(fields[0].Loc)
	}
	retryAfter, _ := providerhttp.NewError(response.StatusCode, "",
		providerhttp.WithErrorHeader(response.Header)).RetryAfter()
	// A truncated envelope may hide a terminal code, and a daily generation
	// limit does not clear with a short wait.
	retryable := !truncated && code != "daily_generation_limit_reached" &&
		providerhttp.RetryableStatus(response.StatusCode, code)
	category := speech.ErrorProvider
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound,
		http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		category = speech.ErrorInvalidRequest
	case http.StatusUnauthorized, http.StatusForbidden:
		category = speech.ErrorAuthentication
	case http.StatusPaymentRequired, http.StatusTooManyRequests:
		// 402 is insufficient_credits: quota exhaustion, as for OpenAI's 429.
		category = speech.ErrorRateLimited
	}
	// The cause says what ElevenLabs refused: HTTP 400 code (param name).
	// It holds only codes and field names, never request data or the
	// provider's free-form message.
	cause := fmt.Sprintf("HTTP %d", response.StatusCode)
	if code != "" {
		cause += " " + code
	}
	if param != "" {
		cause += " (param " + param + ")"
	}
	return &speech.Error{
		Category:             category,
		Status:               response.StatusCode,
		Code:                 code,
		RetryAfter:           retryAfter,
		Retryable:            retryable,
		RemoteOutcomeUnknown: response.StatusCode >= 500,
		Cause:                errors.New(cause),
	}
}

// fieldLocation joins a validation error's location, such as
// ["body", "model_id"], into "model_id", dropping the leading "body" and
// any part that is not a plain field name or index.
func fieldLocation(loc []any) string {
	var parts []string
	for i, part := range loc {
		switch v := part.(type) {
		case string:
			if i == 0 && v == "body" {
				continue
			}
			name := safeProviderCode(v)
			if name == "" {
				return strings.Join(parts, ".")
			}
			parts = append(parts, name)
		case float64:
			parts = append(parts, strconv.Itoa(int(v)))
		default:
			return strings.Join(parts, ".")
		}
	}
	return strings.Join(parts, ".")
}

func safeProviderCode(code string) string {
	if len(code) == 0 || len(code) > 128 {
		return ""
	}
	for _, c := range code {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z',
			c >= '0' && c <= '9', c == '_', c == '-', c == '.':
		default:
			return ""
		}
	}
	return code
}
