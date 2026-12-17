package images

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/media"
	"github.com/deepnoodle-ai/dashi/model"
)

var tinyPNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0, 'I', 'H', 'D', 'R'}

func generateInput() media.ImageInput {
	return media.ImageInput{
		Model:     museImage1,
		Operation: media.ImageGenerate,
		Prompt:    []content.Block{content.TextBlock("A ceramic fox")},
	}
}

func defaultClient(t *testing.T) *Client {
	t.Helper()
	client, err := New(Config{APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func bodyFields(t *testing.T, request media.ImageRequest) map[string]any {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(request.Body(), &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestNewBuiltInEvidenceOnlyAtPublicEndpoint(t *testing.T) {
	client := defaultClient(t)
	info, ok := client.ModelInfo(museImage1)
	if !ok || info.Image.Mask != model.SupportUnsupported ||
		info.Evidence.Endpoint != DefaultEndpoint || info.Image.MaxCount != 10 {
		t.Fatalf("built-in evidence = %+v, %v", info, ok)
	}
	info2, ok := client.ModelInfo(museImage2)
	if !ok || info2.Image.Mask != model.SupportUnsupported ||
		info2.Image.SizeBounds == nil || info2.Image.SizeBounds.MaxAspectRatio != 4 ||
		info2.Image.SizeBounds.MaxPixels != museImage2MaxPixels ||
		info2.Evidence.Endpoint != DefaultEndpoint || info2.Image.MaxCount != 10 {
		t.Fatalf("built-in muse-image-2.0 evidence = %+v, %v", info2, ok)
	}
	if client.Provider() != "meta" || client.API() != API {
		t.Fatalf("identity = %s %s", client.Provider(), client.API())
	}
	gateway, err := New(Config{Provider: "gateway", Endpoint: "https://gateway.example/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := gateway.ModelInfo(museImage1); ok {
		t.Fatal("custom endpoint must not inherit public evidence")
	}
	if _, ok := gateway.ModelInfo(museImage2); ok {
		t.Fatal("custom endpoint must not inherit public muse-image-2.0 evidence")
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
	customMeta, err := New(Config{Provider: "meta", Endpoint: "https://gateway.example/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if customMeta.apiKey != "" {
		t.Fatal("custom endpoint named meta read the Meta key")
	}
	t.Setenv("MODEL_API_KEY", "")
	t.Setenv("META_API_KEY", "")
	client, _ = New(Config{})
	request, err := client.PrepareImage(t.Context(), generateInput())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SendImage(t.Context(), request); !errors.Is(err, llm.ErrNoAPIKey) {
		t.Fatalf("SendImage without key = %v", err)
	}
}

func TestPrepareGenerateBody(t *testing.T) {
	client := defaultClient(t)
	input := generateInput()
	input.Settings = media.ImageSettings{AspectRatio: "16:9", OutputMIMEType: "image/png"}
	temperature, off := 0.5, false
	request, err := client.PrepareImageWithOptions(t.Context(), input, Options{
		ReasoningStrength: "low",
		Temperature:       &temperature,
		ToolEnablement:    &ToolEnablement{WebSearch: &off},
		User:              "user-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	fields := bodyFields(t, request)
	want := map[string]any{
		"model":              museImage1,
		"prompt":             "A ceramic fox",
		"size":               "1824x1026",
		"n":                  float64(1),
		"output_format":      "png",
		"reasoning_strength": "low",
		"temperature":        0.5,
		"tool_enablement":    map[string]any{"enable_web_search": false},
		"user":               "user-1",
	}
	for key, value := range want {
		got, _ := json.Marshal(fields[key])
		expected, _ := json.Marshal(value)
		if string(got) != string(expected) {
			t.Errorf("%s = %s, want %s", key, got, expected)
		}
	}
	if len(fields) != len(want) {
		t.Errorf("fields = %v", fields)
	}
	if _, ok := fields["moderation"]; ok {
		t.Error("moderation must not be sent to Muse Image")
	}
	adjustments := request.Snapshot().Adjustments
	if len(adjustments) != 2 || adjustments[1].Setting != "size" ||
		adjustments[1].Requested != "16:9" {
		t.Fatalf("adjustments = %+v", adjustments)
	}
	if request.ContentType() != "application/json" {
		t.Fatalf("content type = %s", request.ContentType())
	}
	// Aspect ratios are not claimed, so the adjust policy records them.
	if unverified := request.Snapshot().Unverified; len(unverified) != 1 ||
		unverified[0] != "image.aspect_ratio" {
		t.Fatalf("unverified = %v", unverified)
	}
}

func TestPrepareExactSizeSendsAspectRatio(t *testing.T) {
	client := defaultClient(t)
	input := generateInput()
	input.Settings.Size = media.Size{Width: 1792, Height: 1024}
	request, err := client.PrepareImage(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if size := bodyFields(t, request)["size"]; size != "1792x1024" {
		t.Fatalf("size = %v", size)
	}
	input.Settings.Size = media.Size{Width: 1700, Height: 100}
	if _, err := client.PrepareImage(t.Context(), input); err == nil {
		t.Fatal("17:1 size was accepted")
	}
}

func TestPrepareRejectsUnsupportedSettings(t *testing.T) {
	client := defaultClient(t)
	for name, mutate := range map[string]func(*media.ImageInput){
		"quality":      func(in *media.ImageInput) { in.Settings.Quality = "high" },
		"resolution":   func(in *media.ImageInput) { in.Settings.Resolution = "1K" },
		"count":        func(in *media.ImageInput) { in.Settings.Count = 11 },
		"ratio":        func(in *media.ImageInput) { in.Settings.AspectRatio = "17:1" },
		"ratio format": func(in *media.ImageInput) { in.Settings.AspectRatio = "19.5:9" },
		"gif":          func(in *media.ImageInput) { in.Settings.OutputMIMEType = "image/gif" },
		"mask": func(in *media.ImageInput) {
			in.Operation = media.ImageEdit
			in.ReferenceImages = []content.Block{content.ImageBlock(content.Source{Data: tinyPNG})}
			mask := content.ImageBlock(content.Source{Data: tinyPNG})
			in.Mask = &mask
		},
		"generate references": func(in *media.ImageInput) {
			in.ReferenceImages = []content.Block{content.ImageBlock(content.Source{Data: tinyPNG})}
		},
	} {
		t.Run(name, func(t *testing.T) {
			input := generateInput()
			mutate(&input)
			_, err := client.PrepareImage(t.Context(), input)
			var mediaErr *media.Error
			if !errors.As(err, &mediaErr) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestPrepareEditImages(t *testing.T) {
	client := defaultClient(t)
	input := generateInput()
	input.Operation = media.ImageEdit
	input.ReferenceImages = []content.Block{
		content.ImageBlock(content.Source{Data: tinyPNG}),
		content.ImageBlock(content.Source{URL: "https://example.com/cat.webp"}),
		content.ImageBlock(content.Source{ID: "file-1", Origin: client.FileOrigin()}),
	}
	request, err := client.PrepareImage(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	images, _ := json.Marshal(bodyFields(t, request)["images"])
	want := `[{"image_url":"data:image/png;base64,` +
		base64.StdEncoding.EncodeToString(tinyPNG) +
		`"},{"image_url":"https://example.com/cat.webp"},{"file_id":"file-1"}]`
	if string(images) != want {
		t.Fatalf("images = %s", images)
	}

	other, _ := New(Config{APIKey: "other-key"})
	input.ReferenceImages = []content.Block{
		content.ImageBlock(content.Source{ID: "file-1", Origin: other.FileOrigin()}),
	}
	if _, err := client.PrepareImage(t.Context(), input); err == nil {
		t.Fatal("file ID from another credential was accepted")
	}
	input.ReferenceImages = make([]content.Block, 11)
	for i := range input.ReferenceImages {
		input.ReferenceImages[i] = content.ImageBlock(content.Source{Data: tinyPNG})
	}
	if _, err := client.PrepareImage(t.Context(), input); err == nil {
		t.Fatal("11 edit images were accepted")
	}
}

func testServer(t *testing.T, status int, body string,
	check func(*http.Request)) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if check != nil {
			check(r)
		}
		w.Header().Set("X-Request-Id", "req-1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	client, err := New(Config{
		Provider: "meta-test",
		APIKey:   "test-key",
		Endpoint: server.URL + "/v1",
		Client:   server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestSendImageGenerateAndEdit(t *testing.T) {
	body := `{"created":1,"output_format":"png","data":[{"b64_json":"` +
		base64.StdEncoding.EncodeToString(tinyPNG) +
		`"}],"usage":{"input_tokens":9,"output_tokens":7,"total_tokens":16}}`
	for operation, path := range map[media.ImageOperation]string{
		media.ImageGenerate: "/v1/images/generations",
		media.ImageEdit:     "/v1/images/edits",
	} {
		client := testServer(t, http.StatusOK, body, func(r *http.Request) {
			if r.URL.Path != path || r.Header.Get("Authorization") != "Bearer test-key" ||
				r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("request %s %s", r.URL.Path, r.Header)
			}
		})
		input := generateInput()
		input.Operation = operation
		if operation == media.ImageEdit {
			input.ReferenceImages = []content.Block{content.ImageBlock(content.Source{Data: tinyPNG})}
		}
		request, err := client.PrepareImage(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.SendImage(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Content) != 1 || result.Content[0].Image.Source.MIMEType != "image/png" ||
			result.ResponseID != "req-1" || result.API != API ||
			!strings.Contains(string(result.RawUsage), `"total_tokens":16`) {
			t.Fatalf("result = %+v", result)
		}
	}
}

func TestSendImageRejectsOtherDestination(t *testing.T) {
	client := testServer(t, http.StatusOK, "{}", func(*http.Request) {
		t.Error("request was sent")
	})
	request, err := defaultClient(t).PrepareImage(t.Context(), generateInput())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.SendImage(t.Context(), request); err == nil {
		t.Fatal("request prepared for another destination was sent")
	}
}

func TestSendImageErrors(t *testing.T) {
	for _, tc := range []struct {
		status    int
		category  media.ErrorCategory
		retryable bool
	}{
		{400, media.ErrorInvalidRequest, false},
		{401, media.ErrorAuthentication, false},
		{415, media.ErrorUnsupported, false},
		{429, media.ErrorRateLimited, true},
		{500, media.ErrorOverloaded, false},
		{503, media.ErrorOverloaded, true},
	} {
		client := testServer(t, tc.status,
			`{"error":{"type":"invalid_request_error","code":"content_policy_violation","param":"prompt","message":"no"}}`,
			nil)
		request, err := client.PrepareImage(t.Context(), generateInput())
		if err != nil {
			t.Fatal(err)
		}
		_, err = client.SendImage(t.Context(), request)
		var mediaErr *media.Error
		if !errors.As(err, &mediaErr) || mediaErr.Category != tc.category ||
			mediaErr.Retryable != tc.retryable || mediaErr.Status != tc.status {
			t.Errorf("status %d: error = %+v", tc.status, err)
		}
	}
}

func TestMuseImage2ExactSizeAutoAndBounds(t *testing.T) {
	client := defaultClient(t)

	// Exact size is sent verbatim with no size adjustment.
	input := media.ImageInput{
		Model:     museImage2,
		Operation: media.ImageGenerate,
		Prompt:    []content.Block{content.TextBlock("A ceramic fox")},
		Settings:  media.ImageSettings{Size: media.Size{Width: 1280, Height: 720}},
	}
	req, err := client.PrepareImageWithOptions(t.Context(), input, Options{
		SafetyIdentifier: "user-hash-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	fields := bodyFields(t, req)
	if fields["model"] != museImage2 || fields["size"] != "1280x720" ||
		fields["safety_identifier"] != "user-hash-1" {
		t.Fatalf("fields = %v", fields)
	}
	for _, adj := range req.Snapshot().Adjustments {
		if adj.Setting == "size" {
			t.Fatalf("muse-image-2.0 exact size should not emit size adjustment: %+v", adj)
		}
	}

	// Non-multiple-of-16 size whose rounded-up pixel count meets 262,144 succeeds.
	input.Settings = media.ImageSettings{Size: media.Size{Width: 500, Height: 500}}
	if _, err := client.PrepareImage(t.Context(), input); err != nil {
		t.Fatalf("500x500 (rounds to 512x512) rejected: %v", err)
	}

	// Resolution "auto" maps to size: "auto".
	input.Settings = media.ImageSettings{Resolution: "auto"}
	req, err = client.PrepareImage(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	if got := bodyFields(t, req)["size"]; got != "auto" {
		t.Fatalf("auto resolution size = %v", got)
	}

	// Rejects aspect ratios beyond 4:1 and sizes outside pixel bounds.
	for name, settings := range map[string]media.ImageSettings{
		"ratio_5_1": {AspectRatio: "5:1"},
		"size_5_1":  {Size: media.Size{Width: 2560, Height: 512}},
		"too_small": {Size: media.Size{Width: 400, Height: 400}},
		"too_large": {Size: media.Size{Width: 2145, Height: 2145}},
		"bad_res":   {Resolution: "2k"},
	} {
		input.Settings = settings
		if _, err := client.PrepareImage(t.Context(), input); err == nil {
			t.Errorf("%s: invalid muse-image-2.0 setting accepted", name)
		}
	}
}
