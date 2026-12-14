package speech

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/speech"
)

// TestLiveBatchSpeechEndpoints is an explicitly opt-in, billable provider
// probe: it synthesizes one short sentence with eleven_v4 (Text to Dialogue)
// and transcribes it with scribe_v3. Fixture tests alone do not prove remote
// model acceptance.
func TestLiveBatchSpeechEndpoints(t *testing.T) {
	if os.Getenv("DASHI_LIVE_SPEECH") != "1" {
		t.Skip("set DASHI_LIVE_SPEECH=1 for the live batch speech probe")
	}
	if os.Getenv("ELEVENLABS_API_KEY") == "" {
		t.Skip("ELEVENLABS_API_KEY is required for the live batch speech probe")
	}
	client, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var generated speech.Synthesis
	t.Run("Synthesis", func(t *testing.T) {
		request, err := client.PrepareSynthesis(ctx, speech.SynthesizeInput{
			Model: "eleven_v4",
			Text:  "Hello from the Dashi live speech probe.",
		})
		if err != nil {
			t.Fatal(err)
		}
		generated, err = client.SendSynthesis(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if err := generated.Validate(); err != nil {
			t.Fatal(err)
		}
		if generated.Usage == nil || generated.Cost == nil {
			t.Fatalf("synthesis has no usage or cost: %+v %+v", generated.Usage, generated.Cost)
		}
		t.Logf("%s: %d bytes, request %q, %d runes, cost %s", generated.API,
			len(generated.Audio.Audio.Source.Data), generated.ResponseID,
			generated.Usage.TextRunes, generated.Cost)
	})
	if generated.Audio.Audio == nil {
		t.Fatal("synthesis did not yield audio for transcription probe")
	}
	t.Run("Transcription", func(t *testing.T) {
		request, err := client.PrepareTranscription(ctx, speech.TranscribeInput{
			Model:       "scribe_v3",
			Audio:       generated.Audio.Clone(),
			Language:    "en",
			Granularity: speech.TimestampSegment,
			Vocabulary:  []string{"Dashi"},
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.SendTranscription(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if result.Text == "" || len(result.Segments) == 0 {
			t.Fatalf("provider returned no transcript for generated speech: %+v", result)
		}
		if result.Usage == nil || result.Usage.ProviderAudioSeconds <= 0 || result.Cost == nil {
			t.Fatalf("transcription has no duration or cost: %+v %+v", result.Usage, result.Cost)
		}
		t.Logf("scribe_v3: %q (%d segments), %.2f s, cost %s", result.Text,
			len(result.Segments), result.Usage.ProviderAudioSeconds, result.Cost)
	})
}
