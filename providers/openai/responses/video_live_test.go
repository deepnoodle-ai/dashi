//go:build live

package responses

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// TestLiveVideoUnderstanding is an opt-in, paid probe of Responses API
// client-executed video_read with gpt-6.3-astra. It synthesizes tiny solid-color
// JPEG frames (red for [0s, 1s), blue for [1s, 2s)) and silent WAV audio in
// memory, answers the model's video_metadata_call and video_read_call items,
// and verifies the model reads the video and completes its answer.
func TestLiveVideoUnderstanding(t *testing.T) {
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
	videoTool, err := NewVideoReadTool(VideoReadToolOptions{Execution: "client"})
	if err != nil {
		t.Fatal(err)
	}

	const (
		videoID     = "color-shift"
		durationSec = 2.0
		sourceW     = 320
		sourceH     = 240
		sourceFPS   = 2.0
	)

	input := llm.Input{
		Model: "gpt-6.3-astra",
		Settings: llm.Settings{
			MaxTokens: 1024,
			Reasoning: &llm.ReasoningSettings{Effort: "low"},
		},
		Tools: []tool.Definition{videoTool.Definition},
		Messages: []llm.Message{
			llm.UserMessage(
				llm.Block(ClientVideoBlock(videoID)),
				llm.Text(
					"This short 2-second test video shows one solid background color for the first second and a different solid background color for the second second. Inspect the video and state both colors in order in one brief sentence.",
				),
			),
		},
	}

	var callsSeen []string
	var final llm.Result
	for round := 1; round <= 6; round++ {
		result, err := llm.Generate(t.Context(), client, input, nil)
		if err != nil {
			t.Fatalf("round %d gpt-6.3-astra video call failed: %v (stop=%+v)", round, err, result.Stop)
		}
		final = result
		input.Messages = append(input.Messages, result.Message)
		if result.Stop.Kind == llm.StopFinished {
			break
		}
		if result.Stop.Kind != llm.StopToolUse {
			t.Fatalf("round %d unexpected stop=%+v", round, result.Stop)
		}

		var replies []llm.Content
		for _, part := range result.Message.Content {
			if part.ToolCall == nil {
				continue
			}
			call := *part.ToolCall
			callsSeen = append(callsSeen, call.Name)
			switch call.Name {
			case VideoMetadataToolName:
				parsed, err := ParseVideoMetadataCall(call)
				if err != nil {
					t.Fatalf("ParseVideoMetadataCall: %v", err)
				}
				if parsed.VideoID != videoID {
					t.Fatalf("metadata call video_id = %q, want %q", parsed.VideoID, videoID)
				}
				out, err := VideoMetadataOutput{
					DurationSeconds: durationSec,
					Width:           sourceW,
					Height:          sourceH,
					SourceFPS:       sourceFPS,
					HasAudio:        true,
				}.ToolOutput()
				if err != nil {
					t.Fatalf("VideoMetadataOutput.ToolOutput: %v", err)
				}
				replies = append(replies, llm.Content{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResult{CallID: call.ID, Output: out},
				})
			case VideoReadToolName:
				parsed, err := ParseVideoReadCall(call)
				if err != nil {
					t.Fatalf("ParseVideoReadCall: %v", err)
				}
				if parsed.VideoID != videoID {
					t.Fatalf("read call video_id = %q, want %q", parsed.VideoID, videoID)
				}
				out, err := synthesizeLiveVideoRead(parsed, durationSec, sourceW, sourceH, sourceFPS)
				if err != nil {
					t.Fatalf("synthesizeLiveVideoRead: %v", err)
				}
				replies = append(replies, llm.Content{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResult{CallID: call.ID, Output: out},
				})
			default:
				t.Fatalf("unexpected tool call %q", call.Name)
			}
		}
		if len(replies) == 0 {
			t.Fatalf("round %d stopped with tool_use but emitted no tool calls", round)
		}
		input.Messages = append(input.Messages, llm.UserMessage(replies...))
	}

	answer := strings.TrimSpace(final.Message.Text())
	if final.Stop.Kind != llm.StopFinished || answer == "" {
		t.Fatalf("stop=%+v answer=%q calls=%v", final.Stop, answer, callsSeen)
	}
	if !slices.Contains(callsSeen, VideoReadToolName) {
		t.Fatalf("expected at least one %s call, saw %v", VideoReadToolName, callsSeen)
	}
	if final.Usage == nil || final.Usage.InputTokens <= 0 {
		t.Fatalf("usage=%+v, want positive input tokens", final.Usage)
	}
	t.Logf(
		"date=%s model=%s served=%s calls=%v answer=%q usage=%+v",
		time.Now().UTC().Format(time.RFC3339),
		input.Model,
		final.Served.Model,
		callsSeen,
		answer,
		final.Usage,
	)
}

func synthesizeLiveVideoRead(
	call VideoReadCall,
	durationSec float64,
	defaultW, defaultH int,
	defaultFPS float64,
) (tool.Output, error) {
	start := math.Max(0, call.StartSeconds)
	end := math.Min(durationSec, call.EndSeconds)
	if end <= start {
		return VideoReadOutput{
			Error: "Requested interval is outside the 2-second clip.",
		}.ToolOutput()
	}

	wantFrames := len(call.Modalities) == 0 || slices.Contains(call.Modalities, "frames")
	wantAudio := slices.Contains(call.Modalities, "audio")

	var out VideoReadOutput
	if wantFrames {
		fps := defaultFPS
		w, h := defaultW, defaultH
		if call.Frames != nil {
			if call.Frames.FPS > 0 {
				fps = call.Frames.FPS
			}
			if call.Frames.Size != nil && call.Frames.Size.Width > 0 && call.Frames.Size.Height > 0 {
				w, h = call.Frames.Size.Width, call.Frames.Size.Height
			}
		}
		step := 1.0 / fps
		for ts := start; ts < end-1e-9; ts += step {
			c := color.RGBA{R: 220, G: 20, B: 20, A: 255} // red for [0, 1)
			if ts >= 1.0 {
				c = color.RGBA{R: 20, G: 20, B: 220, A: 255} // blue for [1, 2)
			}
			jpegBytes, err := encodeSolidJPEG(w, h, c)
			if err != nil {
				return tool.Output{}, err
			}
			out.Frames = append(out.Frames, VideoReadFrame{
				TimestampSeconds: math.Round(ts*1000) / 1000,
				Data:             jpegBytes,
				MIMEType:         "image/jpeg",
			})
			if len(out.Frames) >= 16 {
				break
			}
		}
	}
	if wantAudio && (end-start) >= 0.0125 {
		out.Audio = &VideoReadAudio{
			StartSeconds: start,
			Data:         encodeSilentWAV(16000, end-start),
			MIMEType:     "audio/wav",
		}
	}
	return out.ToolOutput()
}

func encodeSolidJPEG(w, h int, c color.RGBA) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodeSilentWAV(sampleRate int, durationSec float64) []byte {
	samples := max(int(math.Ceil(float64(sampleRate)*durationSec)), sampleRate/50) // >= 20 ms
	dataBytes := samples * 2                                                       // 16-bit mono PCM
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16) // PCM fmt chunk size
	binary.LittleEndian.PutUint16(buf[20:22], 1)  // PCM format
	binary.LittleEndian.PutUint16(buf[22:24], 1)  // mono
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*2)) // byte rate
	binary.LittleEndian.PutUint16(buf[32:34], 2)                    // block align
	binary.LittleEndian.PutUint16(buf[34:36], 16)                   // bits per sample
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))
	return buf
}
