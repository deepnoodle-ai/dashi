package speech

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/model"
	"github.com/deepnoodle-ai/dashi/speech"
)

// segmentPause is the silence between words that starts a new segment.
const segmentPause = 500 * time.Millisecond

var errResponseTooLarge = errors.New("speech response exceeds size limit")

// scribeWord is one entry of Scribe's words list: a word, the spacing
// between words, or an audio event such as "(laughter)".
type scribeWord struct {
	Text      string   `json:"text"`
	Start     *float64 `json:"start"`
	End       *float64 `json:"end"`
	Type      string   `json:"type"`
	SpeakerID string   `json:"speaker_id"`
}

type scribeResponse struct {
	Text            *string      `json:"text"`
	LanguageCode    string       `json:"language_code"`
	Words           []scribeWord `json:"words"`
	TranscriptionID string       `json:"transcription_id"`
	// AudioDurationSecs is the input's duration, which Scribe bills.
	AudioDurationSecs *float64 `json:"audio_duration_secs"`
}

// SendTranscription makes one upload attempt and returns a completed result.
// A transport failure can leave the remote outcome unknown. Usage holds the
// audio duration Scribe reported (audio_duration_secs) and Cost its list
// price, including the keyterm add-on when Vocabulary was sent; both are nil
// when the response has no valid duration or reports zero.
func (c *Client) SendTranscription(ctx context.Context,
	request speech.TranscriptionRequest) (speech.Transcription, error) {
	r, ok := request.(*preparedTranscription)
	if !ok || r == nil || r.client != c {
		return speech.Transcription{}, fail(speech.ErrorInvalidRequest,
			errors.New("prepared transcription belongs to another client"))
	}
	if err := ctx.Err(); err != nil {
		return speech.Transcription{}, fail(speech.ErrorCanceled, err)
	}
	if c.apiKey == "" {
		return speech.Transcription{}, fail(speech.ErrorAuthentication,
			errors.New("ELEVENLABS_API_KEY or Config.APIKey is required"))
	}
	response, err := c.do(ctx, "/speech-to-text", r.ctype, r.body)
	if err != nil {
		return speech.Transcription{}, err
	}
	defer response.Body.Close()
	if ctype := response.Header.Get("Content-Type"); ctype != "" {
		mediaType, _, parseErr := mime.ParseMediaType(ctype)
		if parseErr != nil || mediaType != "application/json" {
			return speech.Transcription{}, protocolError(
				errors.New("transcription response is not JSON"))
		}
	}
	body, err := readBounded(response.Body, maxJSONBytes)
	if err != nil {
		return speech.Transcription{}, responseError(ctx, err)
	}
	var wire scribeResponse
	if err := json.Unmarshal(body, &wire); err != nil {
		return speech.Transcription{}, protocolError(
			errors.New("invalid transcription JSON object"))
	}
	if wire.Text == nil {
		return speech.Transcription{}, protocolError(
			errors.New("transcription response has no text string"))
	}
	result := speech.Transcription{
		Text:        *wire.Text,
		Language:    safeProviderCode(wire.LanguageCode),
		Granularity: r.granularity,
		Requested:   model.ModelRef{Provider: provider, Model: r.summary.Origin.Model},
		API:         SpeechToTextAPI,
		ResponseID:  safeProviderCode(wire.TranscriptionID),
	}
	// A missing or zero duration is unmeasured, not free.
	if d := wire.AudioDurationSecs; d != nil && *d > 0 {
		usage := &speech.Usage{ProviderAudioSeconds: *d}
		if usage.Validate() == nil {
			result.Usage = usage
			if cost, ok := transcriptionPricing(r.keyterms).Estimate(usage); ok {
				result.Cost = &cost
			}
		}
	}
	if !r.diarize {
		// Speaker labels were not asked for; do not report them.
		for i := range wire.Words {
			wire.Words[i].SpeakerID = ""
		}
	}
	switch r.granularity {
	case speech.TimestampWord:
		result.Segments, err = wordSegments(wire.Words)
	case speech.TimestampSegment:
		result.Segments, err = groupWords(wire.Words)
	}
	if err != nil {
		return speech.Transcription{}, protocolError(err)
	}
	if err := result.Validate(); err != nil {
		return speech.Transcription{}, protocolError(err)
	}
	return result, nil
}

// wordSegments returns one segment per word or audio event; spacing entries
// are dropped.
func wordSegments(words []scribeWord) ([]speech.Segment, error) {
	var segments []speech.Segment
	for _, w := range words {
		if w.Type == "spacing" {
			continue
		}
		start, end, err := wordTimes(w)
		if err != nil {
			return nil, err
		}
		segments = append(segments, speech.Segment{
			Start: start, End: end, Text: w.Text, Speaker: w.SpeakerID,
		})
	}
	return segments, nil
}

// groupWords joins consecutive entries into segments, breaking at a speaker
// change or a pause of segmentPause or more. Spacing entries supply the text
// between words, so segment text keeps the transcript's own spacing.
func groupWords(words []scribeWord) ([]speech.Segment, error) {
	var segments []speech.Segment
	var text strings.Builder
	flush := func() {
		if len(segments) > 0 {
			segments[len(segments)-1].Text = strings.TrimSpace(text.String())
		}
		text.Reset()
	}
	var last *speech.Segment
	for _, w := range words {
		if w.Type == "spacing" {
			text.WriteString(w.Text)
			continue
		}
		start, end, err := wordTimes(w)
		if err != nil {
			return nil, err
		}
		if last == nil || w.SpeakerID != last.Speaker || start-last.End >= segmentPause {
			flush()
			segments = append(segments, speech.Segment{
				Start: start, Speaker: w.SpeakerID,
			})
		}
		last = &segments[len(segments)-1]
		last.End = max(last.End, end)
		text.WriteString(w.Text)
	}
	flush()
	return segments, nil
}

func wordTimes(w scribeWord) (time.Duration, time.Duration, error) {
	if w.Start == nil || w.End == nil {
		return 0, 0, errors.New("transcription word has no timing")
	}
	start, err := seconds(*w.Start)
	if err != nil {
		return 0, 0, err
	}
	end, err := seconds(*w.End)
	if err != nil {
		return 0, 0, err
	}
	return start, max(start, end), nil
}

func seconds(value float64) (time.Duration, error) {
	if math.IsNaN(value) || value < 0 || value > 1e6 {
		return 0, errors.New("transcription word time is out of range")
	}
	return time.Duration(math.Round(value * float64(time.Second))), nil
}

// SendSynthesis makes one synthesis attempt and returns inline audio: MP3, or
// raw audio/pcm carrying the requested Format. ResponseID is ElevenLabs'
// request-id header when present. Usage counts the input text in runes,
// measured by Dashi, because ElevenLabs reports credits rather than
// characters; Cost is that count at the model's list price.
func (c *Client) SendSynthesis(ctx context.Context,
	request speech.SynthesisRequest) (speech.Synthesis, error) {
	r, ok := request.(*preparedSynthesis)
	if !ok || r == nil || r.client != c {
		return speech.Synthesis{}, fail(speech.ErrorInvalidRequest,
			errors.New("prepared synthesis belongs to another client"))
	}
	if err := ctx.Err(); err != nil {
		return speech.Synthesis{}, fail(speech.ErrorCanceled, err)
	}
	if c.apiKey == "" {
		return speech.Synthesis{}, fail(speech.ErrorAuthentication,
			errors.New("ELEVENLABS_API_KEY or Config.APIKey is required"))
	}
	response, err := c.do(ctx, r.path, "application/json", r.body)
	if err != nil {
		return speech.Synthesis{}, err
	}
	defer response.Body.Close()
	if ctype := response.Header.Get("Content-Type"); ctype != "" {
		mediaType, _, parseErr := mime.ParseMediaType(ctype)
		if parseErr != nil || !acceptedAudioType(mediaType, r.format != nil) {
			return speech.Synthesis{}, protocolError(
				errors.New("speech response media type conflicts with the requested output"))
		}
	}
	body, err := readBounded(response.Body, r.maxBytes)
	if err != nil {
		return speech.Synthesis{}, responseError(ctx, err)
	}
	mimeType := "audio/mpeg"
	if r.format != nil {
		mimeType = "audio/pcm"
		if len(body) == 0 || len(body)%2 != 0 {
			return speech.Synthesis{}, protocolError(
				errors.New("speech response is not whole 16-bit samples"))
		}
	} else if !looksLikeMP3(body) {
		return speech.Synthesis{}, protocolError(
			errors.New("speech response has no MP3 frame"))
	}
	audio := content.AudioBlock(content.Source{Data: body, MIMEType: mimeType})
	if r.format != nil {
		format := *r.format
		audio.Audio.Format = &format
	}
	result := speech.Synthesis{
		Audio:      audio,
		Requested:  model.ModelRef{Provider: provider, Model: r.summary.Origin.Model},
		API:        r.summary.Origin.API,
		ResponseID: safeProviderCode(response.Header.Get("request-id")),
		Usage:      &speech.Usage{TextRunes: r.summary.TextRunes},
	}
	result.Cost = synthesisCost(synthesisPrices, r.summary.Origin.Model, result.Usage)
	if err := result.Validate(); err != nil {
		return speech.Synthesis{}, protocolError(err)
	}
	return result, nil
}

func acceptedAudioType(mediaType string, pcm bool) bool {
	if mediaType == "application/octet-stream" {
		return true
	}
	if pcm {
		return strings.HasPrefix(mediaType, "audio/") && mediaType != "audio/mpeg"
	}
	return mediaType == "audio/mpeg" || mediaType == "audio/mp3"
}

func protocolError(err error) error {
	return &speech.Error{
		Category: speech.ErrorProtocol, RemoteOutcomeUnknown: true, Cause: err,
	}
}

func readBounded(body io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errResponseTooLarge
	}
	return data, nil
}

func responseError(ctx context.Context, err error) error {
	category := speech.ErrorProtocol
	if ctx.Err() != nil {
		category = speech.ErrorCanceled
	} else if !errors.Is(err, errResponseTooLarge) {
		category = speech.ErrorTransport
	}
	return &speech.Error{
		Category: category, RemoteOutcomeUnknown: true, Cause: err,
	}
}
