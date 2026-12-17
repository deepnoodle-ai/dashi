// Command openai_audio sends an audio clip to OpenAI's gpt-6.3-astra model
// over the Responses API and streams the answer.
//
// With no flags, it synthesizes a short 3-note ascending chime WAV in memory
// so it runs without local files or external tools. Pass -audio to analyze a
// local WAV, MP3, M4A, WebM, or OGG file, or -file-id for an OpenAI Files API
// upload. Set OPENAI_API_KEY before running.
//
//	go run ./examples/openai_audio
//	go run ./examples/openai_audio -audio ./clip.mp3 -prompt "Summarize what the speaker says."
//	go run ./examples/openai_audio -file-id file-abc123 -prompt "What interrupted the speaker?"
package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
)

const defaultModel = "gpt-6.3-astra"

func main() {
	log.SetFlags(0)
	audioPath := flag.String("audio", "", "local WAV, MP3, M4A, WebM, or OGG file (optional; synthesizes a chime if empty)")
	fileID := flag.String("file-id", "", "OpenAI Files API file ID (optional; mutually exclusive with -audio)")
	prompt := flag.String("prompt", "", "question to ask about the audio")
	model := flag.String("model", defaultModel, "OpenAI model ID")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *model, *audioPath, *fileID, *prompt); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, model, audioPath, fileID, prompt string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	if audioPath != "" && fileID != "" {
		return errors.New("pass at most one of -audio or -file-id")
	}

	client, err := responses.New(responses.Config{
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		return err
	}

	var audioBlock content.Block
	switch {
	case fileID != "":
		if prompt == "" {
			prompt = "Describe what you hear in this recording."
		}
		fmt.Fprintf(os.Stderr, "Sending OpenAI file %s to %s...\n", fileID, model)
		audioBlock = content.AudioBlock(content.Source{
			ID:     fileID,
			Origin: client.FileOrigin(),
		})
	case audioPath != "":
		if prompt == "" {
			prompt = "Describe what you hear in this recording."
		}
		data, err := os.ReadFile(audioPath)
		if err != nil {
			return err
		}
		mimeType := audioMIMEType(audioPath)
		fmt.Fprintf(os.Stderr, "Sending %s (%d bytes) to %s...\n", audioPath, len(data), model)
		audioBlock = content.AudioBlock(content.Source{
			Data:     data,
			MIMEType: mimeType,
		})
	default:
		if prompt == "" {
			prompt = "Describe the sounds and pitch progression in this short audio clip."
		}
		wav := synthesizeAscendingChimeWAV()
		fmt.Fprintf(os.Stderr, "Synthesized 2.4s 3-note ascending chime WAV (%d bytes); sending to %s...\n", len(wav), model)
		audioBlock = content.AudioBlock(content.Source{
			Data:     wav,
			MIMEType: "audio/wav",
		})
	}

	streamed := false
	result, err := llm.Generate(ctx, client, llm.Input{
		Model: model,
		Settings: llm.Settings{
			MaxTokens: 1024,
			Reasoning: &llm.ReasoningSettings{Effort: "low"},
		},
		Messages: []llm.Message{
			llm.UserMessage(llm.Block(audioBlock), llm.Text(prompt)),
		},
	}, func(d llm.Delta) {
		if d.Kind == llm.DeltaText && d.Text != "" {
			fmt.Print(d.Text)
			streamed = true
		}
	})
	if err != nil {
		return err
	}
	if streamed {
		fmt.Println()
	} else {
		fmt.Println(result.Message.Text())
	}
	if u := result.Usage; u != nil {
		fmt.Fprintf(os.Stderr, "\nTokens: %d in, %d out\n", u.TotalInputTokens(), u.OutputTokens)
	}
	return nil
}

func audioMIMEType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".wav":
		return "audio/wav"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a", ".mp4":
		return "audio/mp4"
	case ".webm":
		return "audio/webm"
	case ".ogg", ".opus":
		return "audio/ogg"
	default:
		return ""
	}
}

// synthesizeAscendingChimeWAV builds a 2.4-second 16 kHz mono 16-bit PCM WAV
// playing three distinct ascending tones (330 Hz, 523 Hz, 784 Hz) separated by
// brief pauses.
func synthesizeAscendingChimeWAV() []byte {
	const sampleRate = 16000
	notes := []float64{329.63, 523.25, 783.99} // E4 -> C5 -> G5
	toneSamples := (sampleRate * 7) / 10       // 0.7 s tone
	gapSamples := (sampleRate * 15) / 100      // 0.15 s silence between notes
	totalSamples := len(notes)*toneSamples + (len(notes)-1)*gapSamples
	dataBytes := totalSamples * 2

	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1) // mono
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate*2)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))

	offset := 44
	for idx, freq := range notes {
		for i := range toneSamples {
			t := float64(i) / float64(sampleRate)
			env := 1.0
			if i < 400 {
				env = float64(i) / 400.0
			} else if i > toneSamples-400 {
				env = float64(toneSamples-i) / 400.0
			}
			sample := int16(12000 * env * math.Sin(2*math.Pi*freq*t))
			binary.LittleEndian.PutUint16(buf[offset:offset+2], uint16(sample))
			offset += 2
		}
		if idx < len(notes)-1 {
			offset += gapSamples * 2 // zero-initialized silence
		}
	}
	return buf
}
