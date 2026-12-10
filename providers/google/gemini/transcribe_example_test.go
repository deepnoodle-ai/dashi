package gemini_test

import (
	"context"
	"fmt"
	"os"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
	"github.com/deepnoodle-ai/dashi/speech"
)

func ExampleNewTranscription() {
	ctx := context.Background()
	// The zero config reads GEMINI_API_KEY. For Vertex AI, set Vertex and
	// Project; the location defaults to the us multi-region.
	client, err := gemini.NewTranscription(gemini.TranscriptionConfig{})
	if err != nil {
		panic(err)
	}
	clip, err := os.ReadFile("testdata/transcribe/dialog.wav")
	if err != nil {
		panic(err)
	}
	request, err := client.PrepareTranscription(ctx, speech.TranscribeInput{
		Model:       "gemini-transcribe-1",
		Audio:       content.AudioBlock(content.Source{Data: clip}),
		Language:    "en-US",
		Vocabulary:  []string{"Dashi", "Kubernetes"},
		Granularity: speech.TimestampSegment,
		Diarization: true,
	})
	if err != nil {
		panic(err)
	}
	// Summary is safe to log: it holds no audio or credentials.
	summary := request.Summary()
	fmt.Println(summary.Origin.Model, summary.InputMIMEType, summary.InputBytes)

	// SendTranscription makes one paid call. Each segment is one speaker's
	// stretch of speech; Cost is a list-price estimate.
	//
	//	result, err := client.SendTranscription(ctx, request)
	//	for _, s := range result.Segments {
	//		fmt.Println(s.Start, s.Speaker, s.Text)
	//	}
	//	fmt.Println(result.Cost)

	// Output:
	// gemini-transcribe-1 audio/wav 136392
}
