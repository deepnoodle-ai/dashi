//go:build live

package gemini_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/speech"
)

// Run with DASHI_LIVE_SPEECH=1 and GEMINI_API_KEY; DASHI_LIVE_VERTEX_TEST=1
// adds Vertex AI with ADC and GOOGLE_CLOUD_PROJECT. Each destination makes
// one paid call per model on an 8 s two-speaker clip, under $0.001.
func TestLiveTranscription(t *testing.T) {
	if os.Getenv("DASHI_LIVE_SPEECH") != "1" {
		t.Skip("set DASHI_LIVE_SPEECH=1 to make paid transcription calls")
	}
	clip, err := os.ReadFile("testdata/transcribe/dialog.wav")
	if err != nil {
		t.Fatal(err)
	}
	destinations := map[string]gemini.TranscriptionConfig{}
	if os.Getenv("GEMINI_API_KEY") != "" {
		destinations["gemini"] = gemini.TranscriptionConfig{}
	}
	if os.Getenv("DASHI_LIVE_VERTEX_TEST") == "1" {
		destinations["vertex"] = gemini.TranscriptionConfig{Vertex: true}
	}
	if len(destinations) == 0 {
		t.Fatal("set GEMINI_API_KEY or DASHI_LIVE_VERTEX_TEST=1")
	}
	for name, config := range destinations {
		for _, model := range []string{"gemini-transcribe-1", "gemini-3.5-transcribe"} {
			t.Run(name+"/"+model, func(t *testing.T) {
				client, err := gemini.NewTranscription(config)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				request, err := client.PrepareTranscription(ctx, speech.TranscribeInput{
					Model:       model,
					Audio:       content.AudioBlock(content.Source{Data: clip}),
					Language:    "en-US",
					Vocabulary:  []string{"Dashi", "Kubernetes"},
					Granularity: speech.TimestampSegment,
					Diarization: true,
				})
				if err != nil {
					t.Fatal(err)
				}
				result, err := client.SendTranscription(ctx, request)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("text %q", result.Text)
				for _, s := range result.Segments {
					t.Logf("%v-%v %s %q", s.Start, s.End, s.Speaker, s.Text)
				}
				t.Logf("usage %+v cost %v", result.Usage, result.Cost)
				if !strings.Contains(result.Text, "Kubernetes") ||
					!strings.Contains(result.Text, "Thursday") {
					t.Errorf("transcript missed expected words: %q", result.Text)
				}
				if len(result.Segments) < 2 || result.Segments[0].Speaker == "" ||
					result.Segments[0].Speaker == result.Segments[len(result.Segments)-1].Speaker {
					t.Errorf("want two speakers' segments, got %+v", result.Segments)
				}
				if result.Usage == nil || result.Usage.ProviderTokens == nil || result.Usage.ProviderTokens.InputTokens == 0 {
					t.Errorf("usage = %+v", result.Usage)
				}
				if name == "gemini" && result.Cost == nil {
					t.Error("no list-price estimate on the Gemini API")
				}
			})
		}
	}
}
