package videos

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/media"
	"github.com/deepnoodle-ai/dashi/model"
)

var tinyPNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0, 'I', 'H', 'D', 'R'}

func defaultClient(t *testing.T) *Client {
	t.Helper()
	client, err := New(Config{APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func generateInput() media.VideoInput {
	return media.VideoInput{
		Model:     museVideo2,
		Operation: media.VideoGenerate,
		Prompt:    []content.Block{content.TextBlock("A lighthouse keeper climbs spiral stairs at dawn.")},
	}
}

func bodyFields(t *testing.T, request media.VideoRequest) map[string]any {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(request.Body(), &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestNewBuiltInEvidenceOnlyAtPublicEndpoint(t *testing.T) {
	client := defaultClient(t)
	info, ok := client.ModelInfo(museVideo2)
	if !ok || info.Video == nil ||
		info.Video.Generate != model.SupportSupported ||
		info.Video.Edit != model.SupportSupported ||
		info.Video.Extend != model.SupportSupported ||
		info.Video.FirstFrame != model.SupportUnsupported ||
		info.Video.MinDuration != 4*time.Second ||
		info.Video.MaxDuration != 30*time.Second ||
		info.Evidence.Endpoint != DefaultEndpoint {
		t.Fatalf("built-in evidence = %+v, %v", info, ok)
	}
	if client.Provider() != "meta" || client.API() != API {
		t.Fatalf("identity = %s %s", client.Provider(), client.API())
	}
	gateway, err := New(Config{Provider: "gateway", Endpoint: "https://gateway.example/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := gateway.ModelInfo(museVideo2); ok {
		t.Fatal("custom endpoint must not inherit public evidence")
	}
	if _, err := New(Config{Endpoint: "https://gateway.example/v1"}); err == nil {
		t.Fatal("custom endpoint without provider identity was accepted")
	}
}

func TestNewReadsMetaKeysOnlyForMeta(t *testing.T) {
	t.Setenv("MODEL_API_KEY", "")
	t.Setenv("META_API_KEY", "meta-secret")
	client, err := New(Config{})
	if err != nil || client.apiKey != "meta-secret" {
		t.Fatalf("meta key = %q, %v", client.apiKey, err)
	}
	t.Setenv("MODEL_API_KEY", "model-secret")
	client, _ = New(Config{})
	if client.apiKey != "model-secret" {
		t.Fatalf("MODEL_API_KEY should win, got %q", client.apiKey)
	}
	gateway, _ := New(Config{Provider: "gateway", Endpoint: "https://gateway.example/v1"})
	if gateway.apiKey != "" {
		t.Fatal("another destination read the Meta key")
	}
	t.Setenv("MODEL_API_KEY", "")
	t.Setenv("META_API_KEY", "")
	client, _ = New(Config{})
	req, err := client.PrepareVideo(t.Context(), generateInput())
	if err != nil {
		t.Fatal(err)
	}
	sub, err := client.SubmitVideo(t.Context(), req)
	if !errors.Is(err, llm.ErrNoAPIKey) || sub.State != media.SubmissionRejected {
		t.Fatalf("SubmitVideo without key = %+v, %v", sub, err)
	}
}

func TestPrepareGenerateEditAndExtend(t *testing.T) {
	client := defaultClient(t)

	// Generate with references, audio, settings, and safety_identifier.
	input := generateInput()
	input.Settings = media.VideoSettings{
		Duration:    10 * time.Second,
		AspectRatio: "16:9",
		Resolution:  "720p",
	}
	input.ReferenceImages = []content.Block{
		content.ImageBlock(content.Source{ID: "file-img-1", Origin: client.FileOrigin()}),
		content.ImageBlock(content.Source{Data: tinyPNG}),
	}
	req, err := client.PrepareVideoWithOptions(t.Context(), input, Options{
		ReferenceAudios: []content.Block{
			content.AudioBlock(content.Source{URL: "https://example.com/voice.wav"}),
			content.AudioBlock(content.Source{ID: "file-aud-1", Origin: client.FileOrigin()}),
		},
		SafetyIdentifier: "user-hash-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	fields := bodyFields(t, req)
	if fields["model"] != museVideo2 ||
		fields["duration"] != float64(10) ||
		fields["ratio"] != "16:9" ||
		fields["resolution"] != "720p" ||
		fields["safety_identifier"] != "user-hash-1" {
		t.Fatalf("generate fields = %v", fields)
	}
	if refs, ok := fields["reference_images"].([]any); !ok || len(refs) != 2 {
		t.Fatalf("reference_images = %v", fields["reference_images"])
	}
	if refs, ok := fields["reference_audios"].([]any); !ok || len(refs) != 2 {
		t.Fatalf("reference_audios = %v", fields["reference_audios"])
	}

	// Extend maps SourceVideo (by Meta video_id) to previous_video.
	source := content.VideoBlock(content.Source{
		ID:     "video_abc123",
		Origin: client.origin(museVideo2),
	})
	extendInput := media.VideoInput{
		Model:       museVideo2,
		Operation:   media.VideoExtend,
		Prompt:      []content.Block{content.TextBlock("Continue the previous video.")},
		SourceVideo: &source,
		Settings:    media.VideoSettings{Duration: 6 * time.Second, AspectRatio: "16:9"},
	}
	req, err = client.PrepareVideo(t.Context(), extendInput)
	if err != nil {
		t.Fatal(err)
	}
	fields = bodyFields(t, req)
	prev, ok := fields["previous_video"].(map[string]any)
	if !ok || prev["video_id"] != "video_abc123" {
		t.Fatalf("previous_video = %v", fields["previous_video"])
	}

	// Edit places SourceVideo first in reference_videos.
	editInput := media.VideoInput{
		Model:       museVideo2,
		Operation:   media.VideoEdit,
		Prompt:      []content.Block{content.TextBlock("Restyle @Video1 as watercolor.")},
		SourceVideo: &source,
	}
	req, err = client.PrepareVideo(t.Context(), editInput)
	if err != nil {
		t.Fatal(err)
	}
	fields = bodyFields(t, req)
	refVideos, ok := fields["reference_videos"].([]any)
	if !ok || len(refVideos) != 1 {
		t.Fatalf("reference_videos = %v", fields["reference_videos"])
	}
}

func TestPrepareRejectsInvalidSettings(t *testing.T) {
	client := defaultClient(t)
	frame := content.ImageBlock(content.Source{Data: tinyPNG})
	cases := map[string]struct {
		input   media.VideoInput
		options Options
	}{
		"first_frame": {
			input: media.VideoInput{
				Model:      museVideo2,
				Operation:  media.VideoGenerate,
				Prompt:     []content.Block{content.TextBlock("prompt")},
				FirstFrame: &frame,
			},
		},
		"exact_size": {
			input: media.VideoInput{
				Model:     museVideo2,
				Operation: media.VideoGenerate,
				Prompt:    []content.Block{content.TextBlock("prompt")},
				Settings:  media.VideoSettings{Size: media.Size{Width: 1280, Height: 720}},
			},
		},
		"disable_audio": {
			input: media.VideoInput{
				Model:     museVideo2,
				Operation: media.VideoGenerate,
				Prompt:    []content.Block{content.TextBlock("prompt")},
				Settings:  media.VideoSettings{DisableAudio: true},
			},
		},
		"resolution_1080p": {
			input: media.VideoInput{
				Model:     museVideo2,
				Operation: media.VideoGenerate,
				Prompt:    []content.Block{content.TextBlock("prompt")},
				Settings:  media.VideoSettings{Resolution: "1080p"},
			},
		},
		"duration_short": {
			input: media.VideoInput{
				Model:     museVideo2,
				Operation: media.VideoGenerate,
				Prompt:    []content.Block{content.TextBlock("prompt")},
				Settings:  media.VideoSettings{Duration: 3 * time.Second},
			},
		},
		"duration_long": {
			input: media.VideoInput{
				Model:     museVideo2,
				Operation: media.VideoGenerate,
				Prompt:    []content.Block{content.TextBlock("prompt")},
				Settings:  media.VideoSettings{Duration: 31 * time.Second},
			},
		},
		"bad_ratio": {
			input: media.VideoInput{
				Model:     museVideo2,
				Operation: media.VideoGenerate,
				Prompt:    []content.Block{content.TextBlock("prompt")},
				Settings:  media.VideoSettings{AspectRatio: "5:4"},
			},
		},
		"safety_id_long": {
			input:   generateInput(),
			options: Options{SafetyIdentifier: strings.Repeat("a", 65)},
		},
	}
	for name, tc := range cases {
		if _, err := client.PrepareVideoWithOptions(t.Context(), tc.input, tc.options); err == nil {
			t.Errorf("%s: invalid video request accepted", name)
		}
	}
}

func TestSubmitPollAndFetchLifecycle(t *testing.T) {
	fakeMP4 := []byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}
	pollCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("unexpected auth header %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/videos":
			raw, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(raw), `"model":"muse-video-2.0"`) {
				t.Errorf("unexpected submit body: %s", raw)
			}
			w.Header().Set("X-Request-Id", "req-video-1")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"video_abc123","model":"muse-video-2.0","status":"queued","progress":0}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/video_abc123":
			pollCount++
			if pollCount == 1 {
				_, _ = w.Write([]byte(`{"id":"video_abc123","model":"muse-video-2.0","status":"in_progress","progress":0}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"video_abc123","model":"muse-video-2.0","status":"completed","progress":100,"size":"1280x720","seconds":"10"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/videos/video_abc123/content":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(fakeMP4)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := New(Config{
		Provider: "meta-test",
		APIKey:   "test-key",
		Endpoint: server.URL + "/v1",
		Client:   server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := client.PrepareVideo(t.Context(), generateInput())
	if err != nil {
		t.Fatal(err)
	}
	sub, err := client.SubmitVideo(t.Context(), req)
	if err != nil || sub.State != media.SubmissionAccepted || sub.Job == nil || sub.Job.ID != "video_abc123" {
		t.Fatalf("submit = %+v, %v", sub, err)
	}
	poll1, err := client.PollVideo(t.Context(), *sub.Job)
	if err != nil || poll1.State != media.JobPending {
		t.Fatalf("poll1 = %+v, %v", poll1, err)
	}
	poll2, err := client.PollVideo(t.Context(), *sub.Job)
	if err != nil || poll2.State != media.JobSucceeded {
		t.Fatalf("poll2 = %+v, %v", poll2, err)
	}
	result, err := client.FetchVideo(t.Context(), poll2)
	if err != nil || len(result.Content) != 1 ||
		string(result.Content[0].Video.Source.Data) != string(fakeMP4) ||
		result.Content[0].Video.Source.MIMEType != "video/mp4" ||
		result.ResponseID != "video_abc123" ||
		result.Served.Model != museVideo2 {
		t.Fatalf("fetch = %+v, %v", result, err)
	}
}

func TestSubmitRejectedVsUnknownAndPollFailed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		state     media.SubmissionState
		category  media.ErrorCategory
		retryable bool
	}{
		{"bad_request", 400, media.SubmissionRejected, media.ErrorInvalidRequest, false},
		{"rate_limited", 429, media.SubmissionUnknown, media.ErrorRateLimited, true},
		{"overloaded", 503, media.SubmissionUnknown, media.ErrorOverloaded, true},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(`{"error":{"code":"err","message":"nope"}}`))
		}))
		client, err := New(Config{
			Provider: "meta-test",
			APIKey:   "test-key",
			Endpoint: server.URL + "/v1",
			Client:   server.Client(),
		})
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		req, err := client.PrepareVideo(t.Context(), generateInput())
		if err != nil {
			server.Close()
			t.Fatal(err)
		}
		sub, err := client.SubmitVideo(t.Context(), req)
		server.Close()
		var mediaErr *media.Error
		if !errors.As(err, &mediaErr) || sub.State != tc.state ||
			mediaErr.Category != tc.category || mediaErr.Retryable != tc.retryable {
			t.Errorf("%s: sub=%+v err=%+v", tc.name, sub, err)
		}
	}

	// Failed poll carries provider failure message.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"video_fail","model":"muse-video-2.0","status":"failed","error":{"code":"content_policy_violation","message":"blocked by policy","retryable":false}}`))
	}))
	defer server.Close()
	client, err := New(Config{
		Provider: "meta-test",
		APIKey:   "test-key",
		Endpoint: server.URL + "/v1",
		Client:   server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	job := media.Job{ID: "video_fail", Kind: media.KindVideo, Origin: client.origin(museVideo2)}
	poll, err := client.PollVideo(t.Context(), job)
	if err != nil || poll.State != media.JobFailed || poll.Failure != "blocked by policy" {
		t.Fatalf("failed poll = %+v, %v", poll, err)
	}
}

func TestPollIgnoresUnusedFieldTypesAndParsesStringError(t *testing.T) {
	responses := []string{
		`{"id":"video_1","model":"muse-video-2.0","status":"completed","seconds":10,"size":[1280,720],"error":"ignored"}`,
		`{"id":"video_2","model":"muse-video-2.0","status":"failed","error":"render timed out"}`,
	}
	call := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(responses[call]))
		call++
	}))
	defer server.Close()

	client, err := New(Config{
		Provider: "meta-test",
		APIKey:   "test-key",
		Endpoint: server.URL + "/v1",
		Client:   server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	poll1, err := client.PollVideo(t.Context(), media.Job{
		ID:     "video_1",
		Kind:   media.KindVideo,
		Origin: client.origin(museVideo2),
	})
	if err != nil || poll1.State != media.JobSucceeded {
		t.Fatalf("completed poll with numeric seconds and string error = %+v, %v", poll1, err)
	}
	poll2, err := client.PollVideo(t.Context(), media.Job{
		ID:     "video_2",
		Kind:   media.KindVideo,
		Origin: client.origin(museVideo2),
	})
	if err != nil || poll2.State != media.JobFailed || poll2.Failure != "render timed out" {
		t.Fatalf("failed poll with string error = %+v, %v", poll2, err)
	}
}
