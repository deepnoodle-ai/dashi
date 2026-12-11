package speech

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/model"
	"github.com/deepnoodle-ai/dashi/speech"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

var fixtureMP3 = []byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 0}

// MPEG-1 Layer III, 128 kb/s at 44.1 kHz: one 417-byte frame.
var fixtureFrameMP3 = append([]byte{0xff, 0xfb, 0x90, 0x64}, make([]byte, 413)...)
var fixtureWAV = []byte{'R', 'I', 'F', 'F', 4, 0, 0, 0, 'W', 'A', 'V', 'E'}

func testClient(t *testing.T, f roundTripFunc) *Client {
	t.Helper()
	c, err := New(Config{APIKey: "test-key", Client: &http.Client{Transport: f}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func noNetwork(t *testing.T) *Client {
	return testClient(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("network request during Prepare")
		return nil, nil
	})
}

func audioInput(data []byte, mimeType string) speech.TranscribeInput {
	return speech.TranscribeInput{
		Model: "scribe_v3",
		Audio: content.AudioBlock(content.Source{Data: data, MIMEType: mimeType}),
	}
}

func response(status int, ctype string, body io.Reader) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{ctype}},
		Body:       io.NopCloser(body),
	}
}

// readForm returns the multipart fields (repeated names keep every value)
// and the file part.
func readForm(t *testing.T, r *http.Request) (map[string][]string, *multipart.Part, []byte) {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		t.Fatalf("bad multipart content type %q: %v", mediaType, err)
	}
	reader := multipart.NewReader(r.Body, params["boundary"])
	fields := map[string][]string{}
	var file *multipart.Part
	var data []byte
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		value, err := io.ReadAll(part)
		if err != nil {
			t.Fatal(err)
		}
		if part.FormName() == "file" {
			file, data = part, value
			continue
		}
		fields[part.FormName()] = append(fields[part.FormName()], string(value))
	}
	return fields, file, data
}

const diarizedResponse = `{
  "language_code": "eng", "language_probability": 0.98,
  "text": "Hi there. Hello.",
  "transcription_id": "tr_123",
  "words": [
    {"text": "Hi", "start": 0.0, "end": 0.2, "type": "word", "speaker_id": "speaker_0", "logprob": 0},
    {"text": " ", "start": 0.2, "end": 0.3, "type": "spacing", "speaker_id": "speaker_0", "logprob": 0},
    {"text": "there.", "start": 0.3, "end": 0.6, "type": "word", "speaker_id": "speaker_0", "logprob": 0},
    {"text": " ", "start": 0.6, "end": 0.7, "type": "spacing", "speaker_id": "speaker_1", "logprob": 0},
    {"text": "Hello.", "start": 0.7, "end": 1.0, "type": "word", "speaker_id": "speaker_1", "logprob": 0},
    {"text": " ", "start": 1.0, "end": 2.0, "type": "spacing", "speaker_id": "speaker_1", "logprob": 0},
    {"text": "(laughter)", "start": 2.0, "end": 2.5, "type": "audio_event", "speaker_id": "speaker_1", "logprob": 0}
  ]
}`

func TestTranscriptionWireAndDiarizedSegments(t *testing.T) {
	calls := 0
	original := slices.Clone(fixtureMP3)
	c := testClient(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodPost ||
			r.URL.String() != endpoint+"/speech-to-text" ||
			r.Header.Get("xi-api-key") != "test-key" ||
			r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		fields, file, data := readForm(t, r)
		if file == nil || file.FileName() != "audio.mp3" ||
			file.Header.Get("Content-Type") != "audio/mpeg" ||
			!bytes.Equal(data, original) {
			t.Errorf("prepared upload changed: %v %x", file, data)
		}
		want := map[string][]string{
			"model_id":               {"scribe_v3"},
			"timestamps_granularity": {"word"},
			"language_code":          {"en"},
			"diarize":                {"true"},
			"keyterms":               {"Dashi", "Deep Noodle"},
		}
		if fmt.Sprint(fields) != fmt.Sprint(want) {
			t.Errorf("multipart fields = %v, want %v", fields, want)
		}
		return response(200, "application/json",
			strings.NewReader(diarizedResponse)), nil
	})
	in := audioInput(slices.Clone(original), "audio/mpeg")
	in.Language, in.Diarization = "en", true
	in.Vocabulary = []string{"Dashi", "Deep Noodle"}
	prepared, err := c.PrepareTranscription(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	in.Audio.Audio.Source.Data[0] = 0
	summary := prepared.Summary()
	if summary.Origin.Provider != "elevenlabs" ||
		summary.Origin.API != SpeechToTextAPI ||
		summary.InputBytes != len(original) ||
		summary.InputMIMEType != "audio/mpeg" ||
		summary.ModelInfo.Evidence.Method != model.EvidenceDocumentation {
		t.Fatalf("wrong summary: %+v", summary)
	}
	serialized, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"test-key", "ID3", "Deep Noodle"} {
		if bytes.Contains(serialized, []byte(secret)) ||
			strings.Contains(fmt.Sprintf("%+v %#v", prepared, prepared), secret) {
			t.Fatalf("summary or request exposed %q", secret)
		}
	}
	result, err := c.SendTranscription(t.Context(), prepared)
	if err != nil || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	want := []speech.Segment{
		{Start: 0, End: 600 * time.Millisecond, Text: "Hi there.", Speaker: "speaker_0"},
		{Start: 700 * time.Millisecond, End: time.Second, Text: "Hello.", Speaker: "speaker_1"},
		{Start: 2 * time.Second, End: 2500 * time.Millisecond, Text: "(laughter)", Speaker: "speaker_1"},
	}
	if !slices.Equal(result.Segments, want) || result.Text != "Hi there. Hello." ||
		result.Language != "eng" || result.ResponseID != "tr_123" ||
		result.Granularity != speech.TimestampSegment ||
		result.Requested != (model.ModelRef{Provider: "elevenlabs", Model: "scribe_v3"}) ||
		result.API != SpeechToTextAPI || result.Usage != nil || result.Cost != nil {
		t.Fatalf("result = %+v", result)
	}
}

func TestTranscriptionWordSegmentsAndPlain(t *testing.T) {
	var fields map[string][]string
	c := testClient(t, func(r *http.Request) (*http.Response, error) {
		fields, _, _ = readForm(t, r)
		return response(200, "application/json",
			strings.NewReader(diarizedResponse)), nil
	})
	in := audioInput(fixtureMP3, "")
	in.Model, in.Granularity = "scribe_v2", speech.TimestampWord
	result, err := send(t, c, in)
	if err != nil {
		t.Fatal(err)
	}
	if fields["timestamps_granularity"][0] != "word" || fields["diarize"] != nil {
		t.Fatalf("fields = %v", fields)
	}
	if len(result.Segments) != 4 || result.Segments[1].Text != "there." ||
		result.Segments[1].Speaker != "" || result.Granularity != speech.TimestampWord {
		t.Fatalf("word segments = %+v", result.Segments)
	}

	in.Granularity = ""
	result, err = send(t, c, in)
	if err != nil {
		t.Fatal(err)
	}
	if fields["timestamps_granularity"][0] != "none" || result.Segments != nil ||
		result.Granularity != "" {
		t.Fatalf("plain: fields=%v result=%+v", fields, result)
	}
}

func TestTranscriptionRawPCM(t *testing.T) {
	c := testClient(t, func(r *http.Request) (*http.Response, error) {
		fields, file, _ := readForm(t, r)
		if fields["file_format"][0] != "pcm_s16le_16" || file.FileName() != "audio.pcm" {
			t.Errorf("fields = %v file = %q", fields, file.FileName())
		}
		return response(200, "application/json", strings.NewReader(`{"text":"hi"}`)), nil
	})
	in := audioInput(make([]byte, 3200), "")
	in.Audio.Audio.Format = &content.AudioFormat{
		Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1,
	}
	if result, err := send(t, c, in); err != nil || result.Text != "hi" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func send(t *testing.T, c *Client, in speech.TranscribeInput) (speech.Transcription, error) {
	t.Helper()
	prepared, err := c.PrepareTranscription(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return c.SendTranscription(t.Context(), prepared)
}

func TestTranscriptionPreflightRefusals(t *testing.T) {
	c := noNetwork(t)
	cases := []struct {
		name     string
		edit     func(*speech.TranscribeInput)
		category speech.ErrorCategory
	}{
		{"model", func(in *speech.TranscribeInput) { in.Model = "scribe_v1" }, speech.ErrorUnsupported},
		{"prompt", func(in *speech.TranscribeInput) { in.Prompt = "context" }, speech.ErrorUnsupported},
		{"URL", func(in *speech.TranscribeInput) {
			in.Audio.Audio.Source = content.Source{URL: "https://example.com/a.mp3"}
		}, speech.ErrorUnsupported},
		{"format", func(in *speech.TranscribeInput) {
			in.Audio.Audio.Format = &content.AudioFormat{
				Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 1,
			}
		}, speech.ErrorUnsupported},
		{"declared mismatch", func(in *speech.TranscribeInput) {
			in.Audio.Audio.Source.MIMEType = "audio/wav"
		}, speech.ErrorInvalidRequest},
		{"declared non-audio", func(in *speech.TranscribeInput) {
			in.Audio.Audio.Source = content.Source{Data: []byte("x"), MIMEType: "text/plain"}
		}, speech.ErrorInvalidRequest},
		{"unknown bytes", func(in *speech.TranscribeInput) {
			in.Audio.Audio.Source = content.Source{Data: []byte("unknown")}
		}, speech.ErrorInvalidRequest},
		{"language", func(in *speech.TranscribeInput) { in.Language = "en-US" }, speech.ErrorInvalidRequest},
		{"long term", func(in *speech.TranscribeInput) {
			in.Vocabulary = []string{strings.Repeat("a", maxKeytermRunes+1)}
		}, speech.ErrorInvalidRequest},
		{"many words", func(in *speech.TranscribeInput) {
			in.Vocabulary = []string{"one two three four five six"}
		}, speech.ErrorInvalidRequest},
		{"bad character", func(in *speech.TranscribeInput) {
			in.Vocabulary = []string{"[tag]"}
		}, speech.ErrorInvalidRequest},
		{"too many terms", func(in *speech.TranscribeInput) {
			in.Vocabulary = make([]string, maxKeyterms+1)
			for i := range in.Vocabulary {
				in.Vocabulary[i] = "term"
			}
		}, speech.ErrorInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := audioInput(slices.Clone(fixtureMP3), "audio/mpeg")
			tc.edit(&in)
			_, err := c.PrepareTranscription(t.Context(), in)
			var speechErr *speech.Error
			if !errors.As(err, &speechErr) || speechErr.Category != tc.category {
				t.Fatalf("err = %v, want %s", err, tc.category)
			}
		})
	}
	in := audioInput(fixtureWAV, "audio/x-wav")
	in.Language = "yue" // ISO 639-3 is accepted.
	request, err := c.PrepareTranscription(t.Context(), in)
	if err != nil || request.Summary().InputMIMEType != "audio/wav" {
		t.Fatalf("WAV alias: %v", err)
	}
	// Go sniffs an MP4 container as video/mp4; a declared audio/mp4 stands.
	m4a := append([]byte{0, 0, 0, 0x18}, []byte("ftypM4A \x00\x00\x00\x00isomM4A ")...)
	request, err = c.PrepareTranscription(t.Context(), audioInput(m4a, "audio/mp4"))
	if err != nil || request.Summary().InputMIMEType != "audio/mp4" {
		t.Fatalf("declared audio/mp4: %v", err)
	}
}

func TestTranscriptionBodyIsSameForSameInput(t *testing.T) {
	c := noNetwork(t)
	in := audioInput(fixtureMP3, "audio/mpeg")
	in.Vocabulary = []string{"Dashi"}
	first, err := c.PrepareTranscription(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.PrepareTranscription(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	a, b := first.(*preparedTranscription), second.(*preparedTranscription)
	if !bytes.Equal(a.body, b.body) || a.ctype != b.ctype {
		t.Fatal("same input prepared different multipart bodies")
	}
}

func TestSynthesisTextToSpeechWire(t *testing.T) {
	calls := 0
	c := testClient(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodPost ||
			r.URL.String() != endpoint+"/text-to-speech/voice123?output_format=mp3_44100_128" ||
			r.Header.Get("xi-api-key") != "test-key" ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		body, _ := io.ReadAll(r.Body)
		want := `{"text":"Private words","model_id":"eleven_flash_v2_5",` +
			`"language_code":"de","voice_settings":{"speed":1.1}}`
		if string(body) != want {
			t.Errorf("body = %s", body)
		}
		resp := response(200, "audio/mpeg", bytes.NewReader(fixtureFrameMP3))
		resp.Header.Set("request-id", "req_abc")
		return resp, nil
	})
	speed := 1.1
	in := speech.SynthesizeInput{
		Model: "eleven_flash_v2_5", Text: "Private words", Voice: "voice123",
		Language: "de", Speed: &speed,
	}
	prepared, err := c.PrepareSynthesis(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	summary := prepared.Summary()
	if summary.Voice != "voice123" || summary.Speed != 1.1 ||
		summary.TextRunes != len("Private words") ||
		summary.OutputMIMEType != "audio/mpeg" ||
		summary.Origin.API != TextToSpeechAPI ||
		summary.ModelInfo.Evidence.API != TextToSpeechAPI {
		t.Fatalf("wrong summary: %+v", summary)
	}
	serialized, _ := json.Marshal(summary)
	if bytes.Contains(serialized, []byte("Private words")) ||
		strings.Contains(fmt.Sprintf("%+v %#v", prepared, prepared), "Private words") {
		t.Fatal("summary or request exposed text")
	}
	result, err := c.SendSynthesis(t.Context(), prepared)
	if err != nil || calls != 1 ||
		!bytes.Equal(result.Audio.Audio.Source.Data, fixtureFrameMP3) ||
		result.Audio.Audio.Source.MIMEType != "audio/mpeg" ||
		result.API != TextToSpeechAPI || result.ResponseID != "req_abc" ||
		result.Requested.Model != "eleven_flash_v2_5" {
		t.Fatalf("result=%+v err=%v calls=%d", result, err, calls)
	}
}

// eleven_v4 is served only by Text to Dialogue; the client sends the same
// input there as a one-speaker dialogue.
func TestSynthesisV4RoutesToDialogue(t *testing.T) {
	c := testClient(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != endpoint+"/text-to-dialogue?output_format=pcm_24000" {
			t.Errorf("url = %s", r.URL)
		}
		body, _ := io.ReadAll(r.Body)
		want := `{"inputs":[{"text":"[warmly] Hello.","voice_id":"` + defaultVoice +
			`"}],"model_id":"eleven_v4"}`
		if string(body) != want {
			t.Errorf("body = %s", body)
		}
		return response(200, "application/octet-stream",
			bytes.NewReader(make([]byte, 480))), nil
	})
	one := 1.0
	format := content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 1}
	prepared, err := c.PrepareSynthesis(t.Context(), speech.SynthesizeInput{
		Model: "eleven_v4", Text: "[warmly] Hello.", Speed: &one, Format: &format,
	})
	if err != nil {
		t.Fatal(err)
	}
	if s := prepared.Summary(); s.Origin.API != TextToDialogueAPI ||
		s.OutputMIMEType != "audio/pcm" || s.Voice != defaultVoice ||
		s.ModelInfo.Evidence.API != TextToDialogueAPI {
		t.Fatalf("summary = %+v", s)
	}
	result, err := c.SendSynthesis(t.Context(), prepared)
	if err != nil || result.API != TextToDialogueAPI ||
		result.Audio.Audio.Source.MIMEType != "audio/pcm" ||
		result.Audio.Audio.Format == nil || *result.Audio.Audio.Format != format ||
		len(result.Audio.Audio.Source.Data) != 480 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestSynthesisPreflightRefusals(t *testing.T) {
	c := noNetwork(t)
	speed := func(v float64) *float64 { return &v }
	cases := []struct {
		name     string
		in       speech.SynthesizeInput
		category speech.ErrorCategory
	}{
		{"unknown model", speech.SynthesizeInput{Model: "tts-1"}, speech.ErrorUnsupported},
		{"v4 turbo", speech.SynthesizeInput{Model: "eleven_v4_turbo"}, speech.ErrorUnsupported},
		{"instructions", speech.SynthesizeInput{Instructions: "whisper"}, speech.ErrorUnsupported},
		{"speed out of range", speech.SynthesizeInput{Speed: speed(1.5)}, speech.ErrorUnsupported},
		{"speed on v4", speech.SynthesizeInput{Model: "eleven_v4", Speed: speed(1.1)}, speech.ErrorUnsupported},
		{"speed on v3", speech.SynthesizeInput{Model: "eleven_v3", Speed: speed(0.8)}, speech.ErrorUnsupported},
		{"language on multilingual_v2", speech.SynthesizeInput{Model: "eleven_multilingual_v2", Language: "en"}, speech.ErrorUnsupported},
		{"bad language", speech.SynthesizeInput{Language: "en-US"}, speech.ErrorInvalidRequest},
		{"bad voice", speech.SynthesizeInput{Voice: "../models"}, speech.ErrorInvalidRequest},
		{"WAV", speech.SynthesizeInput{OutputMIMEType: "audio/wav"}, speech.ErrorUnsupported},
		{"stereo PCM", speech.SynthesizeInput{Format: &content.AudioFormat{
			Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 2}}, speech.ErrorUnsupported},
		{"odd rate", speech.SynthesizeInput{Format: &content.AudioFormat{
			Encoding: "pcm_s16le", SampleRateHz: 11025, Channels: 1}}, speech.ErrorUnsupported},
		{"long text", speech.SynthesizeInput{Model: "eleven_v3",
			Text: strings.Repeat("é", 5001)}, speech.ErrorInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if in.Model == "" {
				in.Model = "eleven_flash_v2_5"
			}
			if in.Text == "" {
				in.Text = "hello"
			}
			_, err := c.PrepareSynthesis(t.Context(), in)
			var speechErr *speech.Error
			if !errors.As(err, &speechErr) || speechErr.Category != tc.category {
				t.Fatalf("err = %v, want %s", err, tc.category)
			}
		})
	}
	if _, err := c.PrepareSynthesis(t.Context(), speech.SynthesizeInput{
		Model: "eleven_v3", Text: strings.Repeat("é", 5000),
	}); err != nil {
		t.Fatalf("5000-character boundary failed: %v", err)
	}
}

func TestSendRejectsWrongClientAndCanceledContext(t *testing.T) {
	c1 := testClient(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("network request on canceled context")
		return nil, nil
	})
	c2 := testClient(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("network request on wrong client")
		return nil, nil
	})
	request, err := c1.PrepareTranscription(t.Context(),
		audioInput(fixtureMP3, "audio/mpeg"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.SendTranscription(t.Context(), request); err == nil {
		t.Fatal("another client accepted prepared request")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c1.SendTranscription(ctx, request); err == nil {
		t.Fatal("canceled send dispatched")
	}
}

func TestSendTranscriptionFailureClasses(t *testing.T) {
	tests := []struct {
		name           string
		status         int
		ctype          string
		body           string
		transportError error
		category       speech.ErrorCategory
		code           string
		retryable      bool
		outcomeUnknown bool
	}{
		{"missing text", 200, "application/json", `{}`, nil,
			speech.ErrorProtocol, "", false, true},
		{"null text", 200, "application/json", `{"text":null}`, nil,
			speech.ErrorProtocol, "", false, true},
		{"wrong text", 200, "application/json", `{"text":9}`, nil,
			speech.ErrorProtocol, "", false, true},
		{"wrong media", 200, "text/plain", `{"text":"ok"}`, nil,
			speech.ErrorProtocol, "", false, true},
		{"untimed word", 200, "application/json",
			`{"text":"a","words":[{"text":"a","type":"word"}]}`, nil,
			speech.ErrorProtocol, "", false, true},
		{"accepted for webhook", 202, "application/json", `{}`, nil,
			speech.ErrorProtocol, "", false, true},
		{"oversized JSON", 200, "application/json",
			strings.Repeat("x", maxJSONBytes+1), nil,
			speech.ErrorProtocol, "", false, true},
		{"auth", 401, "application/json",
			`{"detail":{"type":"authentication_error","code":"invalid_api_key","message":"private"}}`, nil,
			speech.ErrorAuthentication, "invalid_api_key", false, false},
		{"validation", 422, "application/json",
			`{"detail":[{"loc":["body","model_id"],"msg":"private","type":"missing"}]}`, nil,
			speech.ErrorInvalidRequest, "", false, false},
		{"legacy status", 400, "application/json",
			`{"detail":{"status":"invalid_parameters","message":"private"}}`, nil,
			speech.ErrorInvalidRequest, "invalid_parameters", false, false},
		{"rate limit", 429, "application/json",
			`{"detail":{"code":"rate_limit_exceeded"}}`, nil,
			speech.ErrorRateLimited, "rate_limit_exceeded", true, false},
		{"daily limit", 429, "application/json",
			`{"detail":{"code":"daily_generation_limit_reached"}}`, nil,
			speech.ErrorRateLimited, "daily_generation_limit_reached", false, false},
		{"credits", 402, "application/json",
			`{"detail":{"code":"insufficient_credits"}}`, nil,
			speech.ErrorRateLimited, "insufficient_credits", false, false},
		{"server error", 503, "application/json",
			`{"detail":{"code":"maintenance"}}`, nil,
			speech.ErrorProvider, "maintenance", true, true},
		{"lost response", 0, "", "", errors.New("lost"),
			speech.ErrorTransport, "", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := testClient(t, func(*http.Request) (*http.Response, error) {
				calls++
				if tc.transportError != nil {
					return nil, tc.transportError
				}
				return response(tc.status, tc.ctype, strings.NewReader(tc.body)), nil
			})
			in := audioInput(fixtureMP3, "audio/mpeg")
			in.Granularity = speech.TimestampWord
			_, err := send(t, c, in)
			var speechErr *speech.Error
			if !errors.As(err, &speechErr) || calls != 1 ||
				speechErr.Category != tc.category ||
				speechErr.Code != tc.code ||
				speechErr.Retryable != tc.retryable ||
				speechErr.RemoteOutcomeUnknown != tc.outcomeUnknown ||
				strings.Contains(err.Error(), "private") {
				t.Fatalf("err=%v calls=%d detail=%+v", err, calls, speechErr)
			}
		})
	}
}

func TestRejectionsSayWhatWentWrong(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
	}{
		{"too long", `{"detail":{"code":"text_too_long","param":"text","message":"secret text"}}`,
			"speech: invalid_request: HTTP 400 text_too_long (param text)"},
		{"bad voice", `{"detail":{"code":"invalid_voice_id","param":"voice_id"}}`,
			"speech: invalid_request: HTTP 400 invalid_voice_id (param voice_id)"},
		{"validation", `{"detail":[{"loc":["body","inputs",0,"text"],"msg":"secret text"}]}`,
			"speech: invalid_request: HTTP 400 (param inputs.0.text)"},
		{"unsafe param", `{"detail":{"code":"bad","param":"secret text"}}`,
			"speech: invalid_request: HTTP 400 bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(*http.Request) (*http.Response, error) {
				return response(400, "application/json", strings.NewReader(tc.body)), nil
			})
			_, err := send(t, c, audioInput(fixtureMP3, "audio/mpeg"))
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSendRetryAfterAndTruncatedRejection(t *testing.T) {
	c := testClient(t, func(*http.Request) (*http.Response, error) {
		r := response(429, "application/json",
			strings.NewReader(`{"detail":{"code":"system_busy"}}`))
		r.Header.Set("Retry-After", "3")
		return r, nil
	})
	_, err := send(t, c, audioInput(fixtureMP3, "audio/mpeg"))
	var speechErr *speech.Error
	if !errors.As(err, &speechErr) || speechErr.RetryAfter != 3*time.Second ||
		!speechErr.Retryable {
		t.Fatalf("retry-after: %+v", speechErr)
	}
	c = testClient(t, func(*http.Request) (*http.Response, error) {
		return response(429, "application/json",
			strings.NewReader(strings.Repeat("x", maxErrorBytes+10))), nil
	})
	_, err = send(t, c, audioInput(fixtureMP3, "audio/mpeg"))
	if !errors.As(err, &speechErr) || speechErr.Retryable || speechErr.Code != "" {
		t.Fatalf("truncated rejection: %+v", speechErr)
	}
}

func TestDocumentationEvidenceAndMissingKey(t *testing.T) {
	t.Setenv("ELEVENLABS_API_KEY", "")
	c, err := New(Config{Client: &http.Client{Transport: roundTripFunc(
		func(*http.Request) (*http.Response, error) {
			t.Fatal("missing key dispatched a request")
			return nil, nil
		})}})
	if err != nil {
		t.Fatal(err)
	}
	names := slices.Clone(transcribeModels)
	for name := range synthesisModels {
		names = append(names, name)
	}
	for _, name := range names {
		info, found := c.ModelInfo(name)
		if !found || info.Evidence.Method != model.EvidenceDocumentation ||
			info.Evidence.Endpoint != endpoint || info.Validate() != nil {
			t.Fatalf("invalid documentation evidence for %q: %+v", name, info)
		}
	}
	for _, name := range []string{"other", liveOnlyModel, "scribe_v1"} {
		if _, found := c.ModelInfo(name); found {
			t.Fatalf("%s inherited documentation evidence", name)
		}
	}
	request, err := c.PrepareSynthesis(t.Context(),
		speech.SynthesizeInput{Model: "eleven_flash_v2_5", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.SendSynthesis(t.Context(), request)
	var speechErr *speech.Error
	if !errors.As(err, &speechErr) ||
		speechErr.Category != speech.ErrorAuthentication ||
		speechErr.RemoteOutcomeUnknown {
		t.Fatalf("missing key error: %v", err)
	}
	if _, err := New(Config{APIKey: " key"}); err == nil {
		t.Fatal("whitespace key accepted")
	}
}

func TestSendSynthesisRejectsWrongBodyAndBoundsResponse(t *testing.T) {
	pcm := &content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1}
	for _, tc := range []struct {
		name, ctype string
		format      *content.AudioFormat
		body        io.Reader
	}{
		{"wrong media", "audio/wav", nil, bytes.NewReader(fixtureFrameMP3)},
		{"JSON body", "application/json", nil, strings.NewReader(`{}`)},
		{"wrong bytes", "application/octet-stream", nil, strings.NewReader("not audio")},
		{"empty", "audio/mpeg", nil, strings.NewReader("")},
		{"ID3 only", "audio/mpeg", nil, bytes.NewReader(fixtureMP3)},
		{"MP3 for PCM", "audio/mpeg", pcm, bytes.NewReader(fixtureFrameMP3)},
		{"odd PCM", "application/octet-stream", pcm, strings.NewReader("abc")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(*http.Request) (*http.Response, error) {
				return response(200, tc.ctype, tc.body), nil
			})
			request, err := c.PrepareSynthesis(t.Context(), speech.SynthesizeInput{
				Model: "eleven_flash_v2_5", Text: "hello", Format: tc.format,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.SendSynthesis(t.Context(), request)
			var speechErr *speech.Error
			if !errors.As(err, &speechErr) ||
				speechErr.Category != speech.ErrorProtocol ||
				!speechErr.RemoteOutcomeUnknown {
				t.Fatalf("err=%v", err)
			}
		})
	}
	tagged := append(slices.Clone(fixtureMP3), fixtureFrameMP3...)
	c := testClient(t, func(*http.Request) (*http.Response, error) {
		return response(200, "audio/mpeg", bytes.NewReader(tagged)), nil
	})
	request, _ := c.PrepareSynthesis(t.Context(),
		speech.SynthesizeInput{Model: "eleven_multilingual_v2", Text: "hello"})
	if _, err := c.SendSynthesis(t.Context(), request); err != nil {
		t.Fatalf("tagged MP3: %v", err)
	}
}

func TestSynthesisCapFitsLargestLegalOutput(t *testing.T) {
	for _, tc := range []struct {
		model  string
		format *content.AudioFormat
		want   int64
	}{
		// 10,000 characters at 10 per second is 1,000 s of audio.
		{"eleven_v4", nil, 1_000*16_000 + synthesisMarginBytes},
		{"eleven_v4", &content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 48000, Channels: 1},
			1_000*96_000 + synthesisMarginBytes},
		{"eleven_flash_v2_5", &content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1},
			4_000*32_000 + synthesisMarginBytes},
		{"eleven_v3", nil, 500*16_000 + synthesisMarginBytes},
	} {
		request, err := noNetwork(t).PrepareSynthesis(t.Context(), speech.SynthesizeInput{
			Model: tc.model, Text: "hello", Format: tc.format,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := request.(*preparedSynthesis).maxBytes; got != tc.want {
			t.Errorf("%s %v: cap %d, want %d", tc.model, tc.format, got, tc.want)
		}
	}
}

func TestSendSynthesisEnforcesPreparedCap(t *testing.T) {
	// A small cap stands in for the real one, which is hundreds of MB.
	const limit = 4096
	for _, tc := range []struct {
		name string
		size int
		ok   bool
	}{
		{"just under", limit, true},
		{"just over", limit + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := append(slices.Clone(fixtureFrameMP3),
				make([]byte, tc.size-len(fixtureFrameMP3))...)
			c := testClient(t, func(*http.Request) (*http.Response, error) {
				return response(200, "audio/mpeg", bytes.NewReader(body)), nil
			})
			request, err := c.PrepareSynthesis(t.Context(), speech.SynthesizeInput{
				Model: "eleven_flash_v2_5", Text: "hello",
			})
			if err != nil {
				t.Fatal(err)
			}
			request.(*preparedSynthesis).maxBytes = limit
			_, err = c.SendSynthesis(t.Context(), request)
			var speechErr *speech.Error
			switch {
			case tc.ok && err != nil:
				t.Fatalf("body at cap refused: %v", err)
			case !tc.ok && (!errors.As(err, &speechErr) ||
				speechErr.Category != speech.ErrorProtocol ||
				!speechErr.RemoteOutcomeUnknown):
				t.Fatalf("body over cap: err=%v", err)
			}
		})
	}
}

func TestNewDefaultTimeout(t *testing.T) {
	c, err := New(Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Timeout != time.Hour {
		t.Fatalf("default timeout %v", c.http.Timeout)
	}
	c, err = New(Config{APIKey: "k", Client: &http.Client{}})
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Timeout != time.Hour {
		t.Fatalf("zero caller timeout became %v", c.http.Timeout)
	}
	c, err = New(Config{APIKey: "k", Client: &http.Client{Timeout: 30 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Timeout != 30*time.Second {
		t.Fatalf("caller timeout became %v", c.http.Timeout)
	}
}
