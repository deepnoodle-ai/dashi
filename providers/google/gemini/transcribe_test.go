package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/speech"
)

// fixtureWAV is a valid WAV header with a few silent samples.
var fixtureWAV = wavFromPCM(make([]byte, 64), content.AudioFormat{
	Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1,
})

// transcribeServer answers every request with fixture and records the last
// request.
type transcribeServer struct {
	*httptest.Server
	status  int
	fixture []byte
	header  http.Header
	body    map[string]any
	path    string
	calls   int
}

func newTranscribeServer(t *testing.T, status int, fixture string) *transcribeServer {
	t.Helper()
	s := &transcribeServer{status: status}
	if fixture != "" {
		raw, err := os.ReadFile("testdata/transcribe/" + fixture)
		if err != nil {
			t.Fatal(err)
		}
		s.fixture = raw
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls++
		s.header = r.Header.Clone()
		s.path = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		s.body = nil
		_ = json.Unmarshal(raw, &s.body)
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		if s.status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(s.status)
		_, _ = w.Write(s.fixture)
	}))
	t.Cleanup(s.Close)
	return s
}

// rewrite sends every request to the test server, so a client keeps its
// default endpoint.
type rewrite struct{ target *url.URL }

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = r.target.Scheme, r.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

// newDefaultTranscription is a Gemini API client on the default endpoint
// whose transport reaches server.
func newDefaultTranscription(t *testing.T, server *transcribeServer) *TranscriptionClient {
	t.Helper()
	target, _ := url.Parse(server.URL)
	c, err := NewTranscription(TranscriptionConfig{
		APIKey: "fixture-key",
		Client: &http.Client{Transport: rewrite{target}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func transcribeInput(in speech.TranscribeInput) speech.TranscribeInput {
	if in.Model == "" {
		in.Model = transcribeModel
	}
	if in.Audio.Kind == "" {
		in.Audio = content.AudioBlock(content.Source{Data: fixtureWAV})
	}
	return in
}

func transcribe(t *testing.T, c *TranscriptionClient, in speech.TranscribeInput) (speech.Transcription, error) {
	t.Helper()
	request, err := c.PrepareTranscription(t.Context(), transcribeInput(in))
	if err != nil {
		t.Fatal(err)
	}
	return c.SendTranscription(t.Context(), request)
}

func audioConfig(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	config, ok := body["generationConfig"].(map[string]any)["audioTranscriptionConfig"].(map[string]any)
	if !ok {
		t.Fatalf("body has no audioTranscriptionConfig: %v", body)
	}
	return config
}

func TestTranscribeWordsWithSpeakers(t *testing.T) {
	server := newTranscribeServer(t, 200, "diarized-words.json")
	c := newDefaultTranscription(t, server)
	result, err := transcribe(t, c, speech.TranscribeInput{
		Language:    "en-US",
		Vocabulary:  []string{"Dashi", "Kubernetes"},
		Granularity: speech.TimestampWord,
		Diarization: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if server.path != "/v1beta/models/gemini-transcribe-1:generateContent" ||
		server.header.Get("X-Goog-Api-Key") != "fixture-key" {
		t.Fatalf("path %q, key %q", server.path, server.header.Get("X-Goog-Api-Key"))
	}
	config := audioConfig(t, server.body)
	want := `{"customVocabulary":["Dashi","Kubernetes"],"diarization":true,"languageCodes":["en-US"],"wordTimestamp":true}`
	if got, _ := json.Marshal(config); string(got) != want {
		t.Fatalf("config = %s, want %s", got, want)
	}
	part := server.body["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)
	inline := part["inlineData"].(map[string]any)
	if inline["mimeType"] != "audio/wav" || inline["data"] != base64.StdEncoding.EncodeToString(fixtureWAV) {
		t.Fatalf("inline part = %v", inline["mimeType"])
	}
	if result.Text != "Hello, this is Dashi calling about the Kubernetes migration.\n"+
		"Thanks. Let's schedule it for Thursday afternoon." {
		t.Fatalf("text = %q", result.Text)
	}
	if len(result.Segments) != 16 || result.Granularity != speech.TimestampWord {
		t.Fatalf("segments = %d, granularity %q", len(result.Segments), result.Granularity)
	}
	first, last := result.Segments[0], result.Segments[15]
	if first != (speech.Segment{Start: 80 * time.Millisecond, End: 720 * time.Millisecond,
		Text: "Hello,", Speaker: "spk:0"}) ||
		last.Text != "afternoon." || last.Speaker != "spk:1" || last.End != 7400*time.Millisecond {
		t.Fatalf("first %+v, last %+v", first, last)
	}
	if result.Served.Model != transcribeModel || result.ResponseID != "ceEaa7WPI7K5uMYPyLiA4Q4" ||
		result.API != TranscriptionAPI || result.Requested.Provider != "google" {
		t.Fatalf("origin = %+v %+v %q %q", result.Requested, result.Served, result.API, result.ResponseID)
	}
	if result.Usage == nil || result.Usage.ProviderTokens.InputTokens != 208 || result.Usage.ProviderTokens.OutputTokens != 23 {
		t.Fatalf("usage = %+v", result.Usage)
	}
	// 208 × $1.25 + 23 × $7.50 per million tokens.
	if result.Cost == nil || result.Cost.Total.String() != "0.0004325" ||
		result.Cost.Source != llm.CostSourceListPriceEstimate {
		t.Fatalf("cost = %+v", result.Cost)
	}
	if clone := result.Clone(); clone.Usage == result.Usage || clone.Cost == result.Cost {
		t.Fatal("Clone shares usage or cost")
	}
}

func TestTranscribeSegments(t *testing.T) {
	t.Run("speaker turns", func(t *testing.T) {
		server := newTranscribeServer(t, 200, "diarized-words.json")
		// Diarization alone asks for word timing and returns segments.
		result, err := transcribe(t, newDefaultTranscription(t, server),
			speech.TranscribeInput{Diarization: true})
		if err != nil {
			t.Fatal(err)
		}
		if audioConfig(t, server.body)["wordTimestamp"] != true {
			t.Fatal("diarization did not request word timestamps")
		}
		want := []speech.Segment{
			{Start: 80 * time.Millisecond, End: 4360 * time.Millisecond, Speaker: "spk:0",
				Text: "Hello, this is Dashi calling about the Kubernetes migration."},
			{Start: 4360 * time.Millisecond, End: 7400 * time.Millisecond, Speaker: "spk:1",
				Text: "Thanks. Let's schedule it for Thursday afternoon."},
		}
		if result.Granularity != speech.TimestampSegment || fmt.Sprint(result.Segments) != fmt.Sprint(want) {
			t.Fatalf("segments = %+v", result.Segments)
		}
	})
	t.Run("pauses", func(t *testing.T) {
		server := newTranscribeServer(t, 200, "legacy-words.json")
		result, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{
			Model: legacyTranscribeModel, Granularity: speech.TimestampSegment,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Segments) != 2 ||
			result.Segments[0].Text != "Hello, this is Dashi calling about the Kubernetes migration." ||
			result.Segments[1].Start != 4300*time.Millisecond || result.Segments[1].Speaker != "" {
			t.Fatalf("segments = %+v", result.Segments)
		}
		// 208 × $2 + 22 × $12 per million tokens.
		if result.Cost == nil || result.Cost.Total.String() != "0.00068" {
			t.Fatalf("cost = %+v", result.Cost)
		}
	})
	t.Run("requested language", func(t *testing.T) {
		// Transcribe 1 omits the language when the request names one; 3.5
		// never reports it. Segment text still joins Japanese words.
		for _, model := range []string{transcribeModel, legacyTranscribeModel} {
			server := newTranscribeServer(t, 200, "")
			server.fixture = []byte(japaneseWords)
			result, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{
				Model: model, Language: "ja", Granularity: speech.TimestampSegment,
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Segments) != 1 || result.Segments[0].Text != "こんにちは世界" {
				t.Fatalf("%s segments = %+v", model, result.Segments)
			}
		}
	})
	t.Run("no language", func(t *testing.T) {
		// With no language at all, the words' script decides.
		server := newTranscribeServer(t, 200, "")
		server.fixture = []byte(japaneseWords)
		result, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{
			Model: legacyTranscribeModel, Granularity: speech.TimestampSegment,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Segments) != 1 || result.Segments[0].Text != "こんにちは世界" {
			t.Fatalf("segments = %+v", result.Segments)
		}
		latin := []timedWord{{text: "Hello"}, {text: "世界"}, {text: "again"}}
		if noSpaceWords("", "", latin) || !noSpaceWords("", "th", latin) || noSpaceWords("en", "ja", latin) {
			t.Fatal("noSpaceWords ignored the reported or requested language")
		}
	})
	t.Run("no spaces", func(t *testing.T) {
		words := []timedWord{
			{text: "こんにちは", end: time.Second, partStart: true},
			{text: "世界", start: time.Second, end: 2 * time.Second},
		}
		if got := groupWords(words, noSpaceLanguage("ja-JP")); got[0].Text != "こんにちは世界" {
			t.Fatalf("text = %q", got[0].Text)
		}
	})
}

// japaneseWords is a response with word timing and no languageCode.
const japaneseWords = `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"audioTranscription":{` +
	`"text":"こんにちは世界","words":[` +
	`{"word":"こんにちは","startOffset":"0.1s","endOffset":"0.9s"},` +
	`{"word":"世界","startOffset":"0.9s","endOffset":"1.4s"}]}}]}}]}`

func TestTranscribePlain(t *testing.T) {
	server := newTranscribeServer(t, 200, "plain.json")
	result, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(audioConfig(t, server.body)); string(got) != "{}" {
		t.Fatalf("config = %s", got)
	}
	if result.Language != "en" || len(result.Segments) != 0 || result.Granularity != "" ||
		!strings.HasPrefix(result.Text, "Hello, this is Dashi") {
		t.Fatalf("result = %+v", result)
	}
}

func TestTranscribeVertex(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_LOCATION", "")
	t.Setenv("GOOGLE_CLOUD_REGION", "")
	c, err := NewTranscription(TranscriptionConfig{Vertex: true, Project: "my-project",
		Location: "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	want := "https://aiplatform.us.rep.googleapis.com/v1/projects/my-project/locations/us/publishers/google/models/gemini-transcribe-1:generateContent"
	if got := c.endpoint(transcribeModel); got != want || c.Provider() != "google-vertex" || c.auth == nil {
		t.Fatalf("endpoint %q, provider %q", got, c.Provider())
	}

	server := newTranscribeServer(t, 200, "vertex-diarized-words.json")
	c, err = NewTranscription(TranscriptionConfig{
		Vertex: true, Project: "my-project", Provider: "vertex-test",
		Endpoint: server.URL + "/v1/projects/my-project/locations/eu/publishers/google/models/{model}:generateContent",
		Client:   server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := c.PrepareTranscription(t.Context(), transcribeInput(speech.TranscribeInput{
		Audio: content.AudioBlock(content.Source{
			URL: "gs://bucket/call.flac", MIMEType: "audio/x-flac",
		}),
		Granularity: speech.TimestampWord,
	}))
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.SendTranscription(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	part := server.body["contents"].([]any)[0].(map[string]any)["parts"].([]any)[0].(map[string]any)
	if got, _ := json.Marshal(part); string(got) != `{"fileData":{"fileUri":"gs://bucket/call.flac","mimeType":"audio/flac"}}` {
		t.Fatalf("part = %s", got)
	}
	if server.header.Get("Authorization") != "" || server.header.Get("X-Goog-Api-Key") != "" {
		t.Fatal("a configured Client got a credential from Dashi")
	}
	if len(result.Segments) != 16 || result.Usage.ProviderTokens.InputTokens != 241 || result.Cost != nil {
		t.Fatalf("segments %d, usage %+v, cost %+v", len(result.Segments), result.Usage, result.Cost)
	}
}

func TestTranscriptionLocation(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_LOCATION", "")
	t.Setenv("GOOGLE_CLOUD_REGION", "europe-west4")
	for configured, want := range map[string]string{
		"": "eu", "global": "us", "us": "us", "us-east5": "us", "eu": "eu", "europe-west1": "eu",
	} {
		if got, err := transcriptionLocation(configured); err != nil || got != want {
			t.Errorf("%q: got %q, %v; want %q", configured, got, err, want)
		}
	}
	if _, err := transcriptionLocation("asia-northeast1"); err == nil ||
		!strings.Contains(err.Error(), "us and eu") {
		t.Fatalf("err = %v", err)
	}
}

func TestPrepareTranscriptionRejects(t *testing.T) {
	gemini, err := NewTranscription(TranscriptionConfig{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	many := make([]string, 1001)
	for i := range many {
		many[i] = fmt.Sprint("term", i)
	}
	for _, tc := range []struct {
		name     string
		in       speech.TranscribeInput
		category speech.ErrorCategory
	}{
		{"prompt", speech.TranscribeInput{Prompt: "names: Dashi"}, speech.ErrorUnsupported},
		{"vocabulary size", speech.TranscribeInput{Vocabulary: many}, speech.ErrorInvalidRequest},
		{"blank term", speech.TranscribeInput{Vocabulary: []string{" "}}, speech.ErrorInvalidRequest},
		{"language", speech.TranscribeInput{Language: "english"}, speech.ErrorInvalidRequest},
		{"model path", speech.TranscribeInput{Model: "models/x"}, speech.ErrorInvalidRequest},
		{"https URL", speech.TranscribeInput{Audio: content.AudioBlock(content.Source{
			URL: "https://example.com/a.wav"})}, speech.ErrorUnsupported},
		{"gs URL off Vertex", speech.TranscribeInput{Audio: content.AudioBlock(content.Source{
			URL: "gs://b/a.wav", MIMEType: "audio/wav"})}, speech.ErrorUnsupported},
		{"MIME mismatch", speech.TranscribeInput{Audio: content.AudioBlock(content.Source{
			Data: fixtureWAV, MIMEType: "audio/mpeg"})}, speech.ErrorInvalidRequest},
		{"unknown bytes", speech.TranscribeInput{Audio: content.AudioBlock(content.Source{
			Data: []byte("not audio")})}, speech.ErrorUnsupported},
		{"raw float", speech.TranscribeInput{Audio: content.Block{Kind: content.KindAudio,
			Audio: &content.Audio{Source: content.Source{Data: make([]byte, 8)},
				Format: &content.AudioFormat{Encoding: "pcm_f32le", SampleRateHz: 16000, Channels: 1}}}},
			speech.ErrorUnsupported},
		{"too large", speech.TranscribeInput{Audio: content.AudioBlock(content.Source{
			Data: append(append([]byte{}, fixtureWAV...), make([]byte, 15_000_000)...)})},
			speech.ErrorInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := gemini.PrepareTranscription(t.Context(), transcribeInput(tc.in))
			failure, ok := errors.AsType[*speech.Error](err)
			if !ok || failure.Category != tc.category {
				t.Fatalf("err = %v, want %s", err, tc.category)
			}
		})
	}
}

func TestPrepareTranscriptionAudio(t *testing.T) {
	c, err := NewTranscription(TranscriptionConfig{APIKey: "secret-key"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		block  content.Block
		mime   string
		prefix string
	}{
		{"declared other audio", content.AudioBlock(content.Source{
			Data: []byte("webm bytes"), MIMEType: "audio/webm"}), "audio/webm", ""},
		{"pcm", content.Block{Kind: content.KindAudio, Audio: &content.Audio{
			Source: content.Source{Data: make([]byte, 32)},
			Format: &content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 1}}},
			"audio/wav", "RIFF"},
		{"flac", content.AudioBlock(content.Source{Data: []byte("fLaC\x00\x00\x00\x22")}), "audio/flac", "fLaC"},
		{"mp3 alias", content.AudioBlock(content.Source{
			Data: []byte("ID3\x04\x00\x00\x00\x00\x00\x00"), MIMEType: "audio/mp3"}), "audio/mpeg", "ID3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request, err := c.PrepareTranscription(t.Context(), transcribeInput(
				speech.TranscribeInput{Audio: tc.block}))
			if err != nil {
				t.Fatal(err)
			}
			r := request.(*preparedGeminiTranscription)
			var body struct {
				Contents []struct {
					Parts []struct {
						InlineData struct {
							MIMEType string `json:"mimeType"`
							Data     []byte `json:"data"`
						} `json:"inlineData"`
					} `json:"parts"`
				} `json:"contents"`
			}
			if err := json.Unmarshal(r.body, &body); err != nil {
				t.Fatal(err)
			}
			inline := body.Contents[0].Parts[0].InlineData
			if inline.MIMEType != tc.mime || request.Summary().InputMIMEType != tc.mime ||
				!strings.HasPrefix(string(inline.Data), tc.prefix) {
				t.Fatalf("sent %q (%q...)", inline.MIMEType, inline.Data[:4])
			}
		})
	}
	request, err := c.PrepareTranscription(t.Context(), transcribeInput(speech.TranscribeInput{
		Language: "cmn-Hans-CN",
	}))
	if err != nil {
		t.Fatal(err)
	}
	summary := request.Summary()
	if summary.InputBytes != len(fixtureWAV) || summary.Language != "cmn-Hans-CN" ||
		summary.ModelInfo.Validate() != nil || summary.Origin.Provider != "google" {
		t.Fatalf("summary = %+v", summary)
	}
	for _, text := range []string{fmt.Sprint(request), fmt.Sprintf("%#v", request), fmt.Sprint(c)} {
		if strings.Contains(text, "secret-key") || strings.Contains(text, "RIFF") ||
			!strings.Contains(text, "redacted") {
			t.Fatalf("String leaks or lacks redaction: %s", text)
		}
	}
}

func TestSendTranscriptionErrors(t *testing.T) {
	t.Run("rejection", func(t *testing.T) {
		server := newTranscribeServer(t, 400, "error-smart-timestamps.json")
		_, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{})
		failure, ok := errors.AsType[*speech.Error](err)
		if !ok || failure.Category != speech.ErrorInvalidRequest || failure.Code != "INVALID_ARGUMENT" ||
			failure.Retryable || failure.RemoteOutcomeUnknown {
			t.Fatalf("err = %#v", err)
		}
		want := "speech: invalid_request: HTTP 400 INVALID_ARGUMENT: " +
			"Transcription mode SMART is incompatible with word timestamps."
		if err.Error() != want {
			t.Fatalf("err = %q\nwant %q", err, want)
		}
	})
	t.Run("quoted values removed", func(t *testing.T) {
		server := newTranscribeServer(t, 400, "")
		audio := strings.Repeat("UklGRiQAAABXQVZF", 8)
		server.fixture = []byte(`{"error":{"code":400,"status":"INVALID_ARGUMENT","message":` +
			`"Invalid value at 'contents[0].parts[0].inline_data.data' (TYPE_BYTES), ` +
			`Base64 decoding failed for \"` + audio + `\" key AIzaSyA0123456789abcdefghijklmnopqrstu\nsecond line"}}`)
		_, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{})
		text := err.Error()
		if strings.Contains(text, "UklGR") || strings.Contains(text, "AIza") ||
			strings.Contains(text, "second line") || !strings.Contains(text, "Base64 decoding failed") {
			t.Fatalf("err = %q", text)
		}
	})
	t.Run("permission", func(t *testing.T) {
		server := newTranscribeServer(t, 403, "error-permission-denied.json")
		_, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{})
		failure, ok := errors.AsType[*speech.Error](err)
		if !ok || failure.Category != speech.ErrorAuthentication || failure.Code != "PERMISSION_DENIED" ||
			!strings.Contains(err.Error(), "HTTP 403 PERMISSION_DENIED (ACCESS_DENIED): Permission denied") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("rate limited", func(t *testing.T) {
		server := newTranscribeServer(t, 429, "")
		server.fixture = []byte(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`)
		_, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{})
		failure, ok := errors.AsType[*speech.Error](err)
		if !ok || failure.Category != speech.ErrorRateLimited || !failure.Retryable ||
			failure.RetryAfter != 7*time.Second {
			t.Fatalf("err = %#v", err)
		}
	})
	t.Run("retry info", func(t *testing.T) {
		server := newTranscribeServer(t, 503, "")
		server.fixture = []byte(`{"error":{"code":503,"status":"UNAVAILABLE","details":[` +
			`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"12s"}]}}`)
		_, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{})
		failure, ok := errors.AsType[*speech.Error](err)
		if !ok || failure.Category != speech.ErrorProvider || !failure.RemoteOutcomeUnknown ||
			failure.RetryAfter != 12*time.Second || failure.Code != "UNAVAILABLE" {
			t.Fatalf("err = %#v", err)
		}
	})
	t.Run("stopped early", func(t *testing.T) {
		server := newTranscribeServer(t, 200, "")
		server.fixture = []byte(`{"candidates":[{"finishReason":"MAX_TOKENS","content":{"parts":[{"text":"Hel"}]}}]}`)
		_, err := transcribe(t, newDefaultTranscription(t, server), speech.TranscribeInput{})
		failure, ok := errors.AsType[*speech.Error](err)
		if !ok || failure.Category != speech.ErrorProtocol || !failure.RemoteOutcomeUnknown ||
			!strings.Contains(err.Error(), "MAX_TOKENS") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("missing word timing", func(t *testing.T) {
		server := newTranscribeServer(t, 200, "plain.json")
		_, err := transcribe(t, newDefaultTranscription(t, server),
			speech.TranscribeInput{Granularity: speech.TimestampWord})
		if failure, ok := errors.AsType[*speech.Error](err); !ok || failure.Category != speech.ErrorProtocol {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("transport", func(t *testing.T) {
		server := newTranscribeServer(t, 200, "plain.json")
		c := newDefaultTranscription(t, server)
		server.Close()
		_, err := transcribe(t, c, speech.TranscribeInput{})
		failure, ok := errors.AsType[*speech.Error](err)
		if !ok || failure.Category != speech.ErrorTransport || !failure.RemoteOutcomeUnknown {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no key", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GOOGLE_API_KEY", "")
		c, err := NewTranscription(TranscriptionConfig{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = transcribe(t, c, speech.TranscribeInput{})
		failure, ok := errors.AsType[*speech.Error](err)
		if !ok || failure.Category != speech.ErrorAuthentication || !errors.Is(err, llm.ErrNoAPIKey) ||
			failure.RemoteOutcomeUnknown {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("foreign request", func(t *testing.T) {
		a, _ := NewTranscription(TranscriptionConfig{APIKey: "a"})
		b, _ := NewTranscription(TranscriptionConfig{APIKey: "b"})
		request, err := a.PrepareTranscription(t.Context(), transcribeInput(speech.TranscribeInput{}))
		if err != nil {
			t.Fatal(err)
		}
		_, err = b.SendTranscription(context.Background(), request)
		if failure, ok := errors.AsType[*speech.Error](err); !ok || failure.Category != speech.ErrorInvalidRequest {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestNewTranscriptionConfig(t *testing.T) {
	if _, err := NewTranscription(TranscriptionConfig{Endpoint: "https://proxy.example/v1beta/models/{model}:generateContent"}); err == nil {
		t.Fatal("custom endpoint without provider accepted")
	}
	if _, err := NewTranscription(TranscriptionConfig{Vertex: true, Project: "p", APIKey: "k"}); err == nil {
		t.Fatal("Vertex with API key accepted")
	}
	if _, err := NewTranscription(TranscriptionConfig{Vertex: true, Project: "p", Provider: "x",
		Endpoint: "https://proxy.example/v1/projects/p/locations/us/publishers/google/models/{model}:generateContent"}); err == nil {
		t.Fatal("Vertex token would go to a non-Vertex host")
	}
	t.Setenv("GEMINI_API_KEY", "env-key")
	c, err := NewTranscription(TranscriptionConfig{})
	if err != nil || c.config.APIKey != "env-key" {
		t.Fatalf("key from env: %v", err)
	}
	c, err = NewTranscription(TranscriptionConfig{Provider: "proxy",
		Endpoint: "https://proxy.example/v1beta/models/{model}:generateContent"})
	if err != nil || c.config.APIKey != "" {
		t.Fatalf("Gemini key sent to another provider: %v", err)
	}
	if _, ok := c.ModelInfo("gemini-2.5-flash"); ok {
		t.Fatal("chat model has transcription info")
	}
}
