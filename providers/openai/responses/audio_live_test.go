//go:build live

package responses

import (
	"encoding/binary"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
)

// TestLiveAudioUnderstanding is an opt-in, paid probe of Responses API
// input_audio with gpt-6.3-astra. It synthesizes a 0.5 s 16 kHz mono PCM tone
// in memory and checks that the API accepts it and returns a response.
func TestLiveAudioUnderstanding(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to make paid calls")
	}
	if os.Getenv("OPENAI_API_KEY") == "" {
		t.Skip("OPENAI_API_KEY is required")
	}
	client, err := New(Config{
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		t.Fatal(err)
	}

	const sampleRate = 16000
	samples := sampleRate / 2 // 0.5 s
	pcm := make([]byte, samples*2)
	for i := range samples {
		v := int16(12000 * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)))
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
	}

	input := llm.Input{
		Model: "gpt-6.3-astra",
		Settings: llm.Settings{
			MaxTokens: 512,
			Reasoning: &llm.ReasoningSettings{Effort: "low"},
		},
		Messages: []llm.Message{
			llm.UserMessage(
				llm.Block(content.Block{
					Kind: content.KindAudio,
					Audio: &content.Audio{
						Source: content.Source{
							Data:     pcm,
							MIMEType: "audio/pcm",
						},
						Format: &content.AudioFormat{
							Encoding:     "pcm_s16le",
							SampleRateHz: sampleRate,
							Channels:     1,
						},
					},
				}),
				llm.Text("What do you hear in this short audio clip? Reply in one brief sentence."),
			),
		},
	}

	result, err := llm.Generate(t.Context(), client, input, nil)
	if err != nil {
		t.Fatalf("gpt-6.3-astra audio call failed: %v (stop=%+v)", err, result.Stop)
	}
	answer := strings.TrimSpace(result.Message.Text())
	if result.Stop.Kind != llm.StopFinished || answer == "" {
		t.Fatalf("stop=%+v answer=%q", result.Stop, answer)
	}
	if result.Usage == nil || result.Usage.InputTokens <= 0 {
		t.Fatalf("usage=%+v, want positive input tokens", result.Usage)
	}
	t.Logf(
		"date=%s model=%s served=%s answer=%q usage=%+v",
		time.Now().UTC().Format(time.RFC3339),
		input.Model,
		result.Served.Model,
		answer,
		result.Usage,
	)
}
