package gemini

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/model"
	"github.com/deepnoodle-ai/dashi/speech"
)

// segmentPause is the silence between words that starts a new segment.
const segmentPause = 500 * time.Millisecond

var errTranscriptionTooLarge = errors.New("transcription response exceeds size limit")

// SendTranscription makes one GenerateContent attempt. A transport failure
// can leave the remote outcome unknown; see speech.Error.
func (c *TranscriptionClient) SendTranscription(ctx context.Context,
	request speech.TranscriptionRequest) (speech.Transcription, error) {
	r, ok := request.(*preparedGeminiTranscription)
	if !ok || r == nil || r.client != c {
		return speech.Transcription{}, transcribeFail(speech.ErrorInvalidRequest,
			errors.New("prepared transcription belongs to another client"))
	}
	if err := ctx.Err(); err != nil {
		return speech.Transcription{}, transcribeFail(speech.ErrorCanceled, err)
	}
	header := http.Header{}
	switch {
	case c.auth != nil:
		h, err := c.auth.header(ctx)
		if err != nil {
			return speech.Transcription{}, transcribeFail(speech.ErrorAuthentication, err)
		}
		header = h
	case !c.config.Vertex:
		if c.config.APIKey == "" && c.config.Client == nil &&
			publicGeminiHost(c.config.Endpoint) {
			return speech.Transcription{}, transcribeFail(speech.ErrorAuthentication,
				fmt.Errorf("%w: set GEMINI_API_KEY or GOOGLE_API_KEY or TranscriptionConfig.APIKey",
					llm.ErrNoAPIKey))
		}
		if c.config.APIKey != "" {
			header.Set("X-Goog-Api-Key", c.config.APIKey)
		}
	}
	name := r.summary.Origin.Model
	body, err := c.post(ctx, c.endpoint(name), header, r.body)
	if err != nil {
		return speech.Transcription{}, err
	}
	result, err := decodeTranscription(body, r)
	if err != nil {
		return speech.Transcription{}, &speech.Error{
			Category: speech.ErrorProtocol, RemoteOutcomeUnknown: true, Cause: err,
		}
	}
	return result, nil
}

func (c *TranscriptionClient) post(ctx context.Context, endpoint string,
	header http.Header, body []byte) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint,
		bytes.NewReader(body))
	if err != nil {
		return nil, transcribeFail(speech.ErrorInvalidRequest, err)
	}
	for key, values := range header {
		request.Header[key] = slices.Clone(values)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return nil, transportFailure(ctx, 0, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		raw, readErr := io.ReadAll(io.LimitReader(response.Body, maxTranscriptionError+1))
		if readErr != nil {
			return nil, transportFailure(ctx, response.StatusCode, readErr)
		}
		return nil, httpFailure(response, raw)
	}
	if ctype := response.Header.Get("Content-Type"); ctype != "" {
		mediaType, _, parseErr := mime.ParseMediaType(ctype)
		if parseErr != nil || mediaType != "application/json" {
			return nil, &speech.Error{
				Category: speech.ErrorProtocol, RemoteOutcomeUnknown: true,
				Cause: errors.New("transcription response is not JSON"),
			}
		}
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxTranscriptionResponse+1))
	if err != nil {
		return nil, transportFailure(ctx, 0, err)
	}
	if len(raw) > maxTranscriptionResponse {
		return nil, &speech.Error{
			Category: speech.ErrorProtocol, RemoteOutcomeUnknown: true,
			Cause: errTranscriptionTooLarge,
		}
	}
	return raw, nil
}

// transportFailure reports a lost request or response; Google may have
// processed the call.
func transportFailure(ctx context.Context, status int, err error) error {
	category := speech.ErrorTransport
	if ctx.Err() != nil {
		category = speech.ErrorCanceled
	}
	return &speech.Error{
		Category: category, Status: status, RemoteOutcomeUnknown: true, Cause: err,
	}
}

// googleErrorWire is Google's error envelope. Only the status name and retry
// delay are kept; the message stays out of errors.
type googleErrorWire struct {
	Error struct {
		Status  string `json:"status"`
		Details []struct {
			Type       string `json:"@type"`
			RetryDelay string `json:"retryDelay"`
		} `json:"details"`
	} `json:"error"`
}

func httpFailure(response *http.Response, raw []byte) error {
	truncated := len(raw) > maxTranscriptionError
	var envelope googleErrorWire
	if !truncated {
		_ = json.Unmarshal(raw, &envelope)
	}
	code := safeGoogleCode(envelope.Error.Status)
	retryAfter, _ := providerhttp.NewError(response.StatusCode, "",
		providerhttp.WithErrorHeader(response.Header)).RetryAfter()
	for _, detail := range envelope.Error.Details {
		if strings.HasSuffix(detail.Type, "google.rpc.RetryInfo") && retryAfter == 0 {
			if delay, err := time.ParseDuration(detail.RetryDelay); err == nil && delay > 0 {
				retryAfter = delay
			}
		}
	}
	category := speech.ErrorProvider
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusRequestEntityTooLarge:
		category = speech.ErrorInvalidRequest
	case http.StatusUnauthorized, http.StatusForbidden:
		category = speech.ErrorAuthentication
	case http.StatusTooManyRequests:
		category = speech.ErrorRateLimited
	}
	return &speech.Error{
		Category:   category,
		Status:     response.StatusCode,
		Code:       code,
		RetryAfter: retryAfter,
		Retryable: !truncated &&
			providerhttp.RetryableStatus(response.StatusCode, code),
		RemoteOutcomeUnknown: response.StatusCode >= 500,
	}
}

// safeGoogleCode keeps a Google status name such as RESOURCE_EXHAUSTED.
func safeGoogleCode(code string) string {
	if len(code) == 0 || len(code) > 64 {
		return ""
	}
	for _, c := range code {
		if (c < 'A' || c > 'Z') && c != '_' {
			return ""
		}
	}
	return code
}

type transcriptionResponseWire struct {
	ResponseID   string `json:"responseId"`
	ModelVersion string `json:"modelVersion"`
	Candidates   []struct {
		FinishReason string `json:"finishReason"`
		Content      *struct {
			Parts []struct {
				Text               string `json:"text"`
				AudioTranscription *struct {
					Text         string `json:"text"`
					LanguageCode string `json:"languageCode"`
					SpeakerLabel string `json:"speakerLabel"`
					Words        []struct {
						Word        string `json:"word"`
						StartOffset string `json:"startOffset"`
						EndOffset   string `json:"endOffset"`
					} `json:"words"`
				} `json:"audioTranscription"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	UsageMetadata  *usageWire `json:"usageMetadata"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
}

type timedWord struct {
	text       string
	start, end time.Duration
	speaker    string
	// partStart marks the first word of a response part, a speaker turn.
	partStart bool
}

func decodeTranscription(raw []byte, r *preparedGeminiTranscription) (speech.Transcription, error) {
	var response transcriptionResponseWire
	if err := json.Unmarshal(raw, &response); err != nil {
		return speech.Transcription{}, errors.New("invalid transcription JSON")
	}
	origin := r.summary.Origin
	result := speech.Transcription{
		Requested:   model.ModelRef{Provider: origin.Provider, Model: origin.Model},
		API:         TranscriptionAPI,
		ResponseID:  response.ResponseID,
		Granularity: r.granularity,
	}
	if response.ModelVersion != "" {
		result.Served = model.ModelRef{Provider: origin.Provider, Model: response.ModelVersion}
	}
	if response.UsageMetadata != nil {
		usage, err := response.UsageMetadata.normalize()
		if err != nil {
			return speech.Transcription{}, err
		}
		result.Usage = usage
		if pricing, ok := transcribePrices[origin.Model]; ok &&
			r.client.config.Provider == "google" &&
			r.client.config.Endpoint == DefaultTranscriptionEndpoint &&
			(result.Served.Model == "" || result.Served.Model == origin.Model) {
			if cost, ok := pricing.Estimate(usage); ok {
				result.Cost = &cost
			}
		}
	}
	if len(response.Candidates) == 0 {
		if response.PromptFeedback != nil && response.PromptFeedback.BlockReason != "" {
			return speech.Transcription{}, fmt.Errorf("audio blocked by Google (%s)",
				safeGoogleCode(response.PromptFeedback.BlockReason))
		}
		return speech.Transcription{}, errors.New("transcription response has no candidates")
	}
	candidate := response.Candidates[0]
	switch candidate.FinishReason {
	case "", "STOP", "FINISH_REASON_UNSPECIFIED":
	default:
		// A cut-off or filtered transcript is not a completed result.
		return speech.Transcription{}, fmt.Errorf("transcription stopped early (%s)",
			safeGoogleCode(candidate.FinishReason))
	}
	var texts []string
	var words []timedWord
	if candidate.Content != nil {
		for _, part := range candidate.Content.Parts {
			at := part.AudioTranscription
			text := part.Text
			if at != nil && at.Text != "" {
				text = at.Text
			}
			if text != "" {
				texts = append(texts, text)
			}
			if at == nil {
				continue
			}
			if result.Language == "" {
				result.Language = at.LanguageCode
			}
			for i, w := range at.Words {
				start, err := parseOffset(w.StartOffset)
				if err != nil {
					return speech.Transcription{}, err
				}
				end, err := parseOffset(w.EndOffset)
				if err != nil {
					return speech.Transcription{}, err
				}
				if end < start {
					end = start
				}
				words = append(words, timedWord{
					text: w.Word, start: start, end: end, speaker: at.SpeakerLabel,
					partStart: i == 0,
				})
			}
		}
	}
	result.Text = strings.Join(texts, "\n")
	if r.words {
		if len(words) == 0 && strings.TrimSpace(result.Text) != "" {
			return speech.Transcription{}, errors.New("transcription response has no word timestamps")
		}
		// Words arrive in time order; sorting guards Validate's ordering
		// rule against a provider that reorders parts.
		slices.SortStableFunc(words, func(a, b timedWord) int {
			return cmp.Compare(a.start, b.start)
		})
		if r.granularity == speech.TimestampWord {
			for _, w := range words {
				result.Segments = append(result.Segments, speech.Segment{
					Start: w.start, End: w.end, Text: w.text, Speaker: w.speaker,
				})
			}
		} else {
			result.Segments = groupWords(words, noSpaceLanguage(result.Language))
		}
	}
	if err := result.Validate(); err != nil {
		return speech.Transcription{}, err
	}
	return result, nil
}

// groupWords joins consecutive words into segments, breaking at a part (a
// new speaker turn), a speaker change, or a pause of segmentPause or more.
func groupWords(words []timedWord, noSpace bool) []speech.Segment {
	separator := " "
	if noSpace {
		separator = ""
	}
	var segments []speech.Segment
	var text []string
	for i, w := range words {
		split := i == 0 || w.partStart ||
			w.speaker != words[i-1].speaker || w.start-words[i-1].end >= segmentPause
		if split && i > 0 {
			segments[len(segments)-1].Text = strings.Join(text, separator)
			text = text[:0]
		}
		if split {
			segments = append(segments, speech.Segment{Start: w.start, Speaker: w.speaker})
		}
		segments[len(segments)-1].End = max(segments[len(segments)-1].End, w.end)
		text = append(text, w.text)
	}
	if len(segments) > 0 {
		segments[len(segments)-1].Text = strings.Join(text, separator)
	}
	return segments
}

// noSpaceLanguage reports languages written without spaces between words,
// so segment text joins their words directly.
func noSpaceLanguage(code string) bool {
	primary, _, _ := strings.Cut(strings.ToLower(code), "-")
	switch primary {
	case "ja", "zh", "cmn", "yue", "th", "lo", "km", "my":
		return true
	}
	return false
}

// parseOffset reads a protobuf Duration such as "1.5s".
func parseOffset(value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	if !strings.HasSuffix(value, "s") {
		return 0, fmt.Errorf("invalid word offset %q", value)
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid word offset %q", value)
	}
	return d, nil
}
