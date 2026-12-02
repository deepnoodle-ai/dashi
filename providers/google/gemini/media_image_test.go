package gemini

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/media"
)

func TestImageErrorNamesFinishReason(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			"finish reason and message",
			`{"candidates":[{"finishReason":"IMAGE_RECITATION","finishMessage":"Unable to show the generated image."}]}`,
			"finish reason IMAGE_RECITATION): Unable to show the generated image.",
		},
		{
			"finish reason only",
			`{"candidates":[{"finishReason":"IMAGE_SAFETY","content":{"parts":[{"text":"no"}]}}]}`,
			"finish reason IMAGE_SAFETY)",
		},
		{
			"blocked prompt",
			`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}`,
			"prompt blocked: PROHIBITED_CONTENT)",
		},
		{
			"no reason",
			`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"ok"}]}}]}`,
			"no image in Gemini response",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			p := newMediaFixture(t, server)
			request, err := p.PrepareImage(t.Context(), media.ImageInput{
				Model:     "gemini-image",
				Operation: media.ImageGenerate,
				Prompt:    []content.Block{content.TextBlock("a red circle")},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = p.SendImage(t.Context(), request)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestImagenErrorNamesReplacement(t *testing.T) {
	var sends int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends++
	}))
	defer server.Close()
	_, err := newMediaFixture(t, server).PrepareImage(t.Context(), media.ImageInput{
		Model:     "imagen-4.0-generate-001",
		Operation: media.ImageGenerate,
		Prompt:    []content.Block{content.TextBlock("a teapot")},
	})
	if err == nil || !strings.Contains(err.Error(), "shut down") ||
		!strings.Contains(err.Error(), "gemini-nano-banana-2.1") || sends != 0 {
		t.Fatalf("error = %v, sends = %d", err, sends)
	}
}

func TestImageVideoPromptUsesFileData(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	p := newMediaFixture(t, server)
	youTube := "https://www.youtube.com/watch?v=UTdfxFyOQTI"
	input := media.ImageInput{
		Model:     "gemini-nano-banana-2.1",
		Operation: media.ImageGenerate,
		Prompt: []content.Block{
			content.VideoBlock(content.Source{URL: youTube}),
			content.TextBlock("A poster of this scene"),
		},
	}
	request, err := p.PrepareImage(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Contents []struct {
			Parts []struct {
				FileData map[string]string `json:"fileData"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(request.Body(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Contents[0].Parts[0].FileData["fileUri"] != youTube {
		t.Fatalf("body = %s", request.Body())
	}
	for _, tc := range []struct {
		name  string
		model string
		video content.Source
		want  string
	}{
		{"other model", "gemini-3-pro-image", content.Source{URL: youTube}, "gemini-nano-banana-2.1"},
		{"inline bytes", "gemini-3.1-flash-image", content.Source{Data: []byte("mp4"), MIMEType: "video/mp4"}, "YouTube"},
		{"other URL", "gemini-3.1-flash-lite-image", content.Source{URL: "https://example.test/v.mp4"}, "YouTube"},
		{"foreign Files URI", "gemini-nano-banana-2.1", content.Source{
			URI:      "https://generativelanguage.googleapis.com/v1beta/files/abc",
			MIMEType: "video/mp4",
			Origin:   content.Origin{Provider: p.Provider(), API: VideoAPI, Model: "m", Scope: "other-key"},
		}, "another destination"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := input.Clone()
			in.Model = tc.model
			in.Prompt[0] = content.VideoBlock(tc.video)
			_, err := p.PrepareImage(t.Context(), in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

// A Files API URI made by this client is sent, and an uppercase YouTube host
// is a YouTube URL.
func TestImageVideoPromptAcceptsOwnFilesAndYouTubeCase(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	p := newMediaFixture(t, server)
	own := content.Source{
		URI:      "https://generativelanguage.googleapis.com/v1beta/files/abc",
		MIMEType: "video/mp4",
		Origin:   p.videoOrigin("gemini-omni-1.2-flash"),
	}
	for _, source := range []content.Source{own, {URL: "https://WWW.YouTube.com/watch?v=UTdfxFyOQTI"}} {
		_, err := p.PrepareImage(t.Context(), media.ImageInput{
			Model:     "gemini-nano-banana-2.1",
			Operation: media.ImageGenerate,
			Prompt: []content.Block{
				content.VideoBlock(source),
				content.TextBlock("A poster of this scene"),
			},
		})
		if err != nil {
			t.Fatalf("source %+v: %v", source, err)
		}
	}
}
