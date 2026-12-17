// Command openai_video inspects a video with OpenAI's gpt-6.3-astra model and
// the native video_read tool in either client (stateless) or server (hosted)
// execution mode.
//
// In client mode (default), your application keeps the video locally and
// fulfills video_metadata_call and video_read_call tool calls. With no -video
// flag, it synthesizes a 3-second red/green/blue test video in memory (no
// ffmpeg required). With -video, it uses ffprobe and ffmpeg to extract frames
// and audio on demand.
//
// In server mode (-mode server), it uploads the video to the OpenAI Files API
// (synthesizing a short test MP4 with ffmpeg if -video is omitted), lets OpenAI
// run hosted video_read calls, and deletes the uploaded file on exit.
//
// Set OPENAI_API_KEY before running:
//
//	go run ./examples/openai_video
//	go run ./examples/openai_video -video ./clip.mp4 -prompt "What happens in this video?"
//	go run ./examples/openai_video -mode server -video ./clip.mp4 -prompt "Describe each scene with timestamps."
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
	"github.com/deepnoodle-ai/dashi/tool"
)

const (
	defaultModel     = "gpt-6.3-astra"
	openAIFilesURL   = "https://api.openai.com/v1/files"
	maxClientFrames  = 32
	maxClientRounds  = 8
	builtInDurationS = 3.0
)

func main() {
	log.SetFlags(0)
	mode := flag.String("mode", "client", "execution mode: client (local stateless) or server (hosted Files API)")
	videoPath := flag.String("video", "", "local video file path (optional; uses a built-in 3s color video if empty)")
	prompt := flag.String("prompt", "", "question to ask about the video")
	model := flag.String("model", defaultModel, "OpenAI model ID")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *model, *mode, *videoPath, *prompt); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, model, mode, videoPath, prompt string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()

	client, err := responses.New(responses.Config{
		CapabilityPolicy: llm.CapabilityStrict,
	})
	if err != nil {
		return err
	}

	switch mode {
	case "client":
		return runClientMode(ctx, client, model, videoPath, prompt)
	case "server":
		return runServerMode(ctx, client, model, videoPath, prompt)
	default:
		return fmt.Errorf("invalid -mode %q; use client or server", mode)
	}
}

func runClientMode(ctx context.Context, client *responses.Client, model, videoPath, prompt string) error {
	videoTool, err := responses.NewVideoReadTool(responses.VideoReadToolOptions{Execution: "client"})
	if err != nil {
		return err
	}

	var src videoSource
	videoID := "demo-video"
	if videoPath != "" {
		local, err := openLocalVideo(ctx, videoPath)
		if err != nil {
			return err
		}
		src = local
		videoID = filepath.Base(videoPath)
		if prompt == "" {
			prompt = "Describe what happens in this video, including key timestamps."
		}
		fmt.Fprintf(os.Stderr, "Client mode using %s (%.2fs, %dx%d @ %.2ffps, audio=%v)\n",
			videoPath, local.meta.DurationSeconds, local.meta.Width, local.meta.Height, local.meta.SourceFPS, local.meta.HasAudio)
	} else {
		src = builtInColorVideo{}
		if prompt == "" {
			prompt = "Inspect this video and describe the colors in order and what happens to the audio pitch across the clip."
		}
		fmt.Fprintf(os.Stderr, "Client mode using built-in 3s synthetic video (red/green/blue + ascending tones)\n")
	}

	input := llm.Input{
		Model: model,
		Settings: llm.Settings{
			MaxTokens: 1024,
			Reasoning: &llm.ReasoningSettings{Effort: "low"},
		},
		Tools: []tool.Definition{videoTool.Definition},
		Messages: []llm.Message{
			llm.UserMessage(
				llm.Block(responses.ClientVideoBlock(videoID)),
				llm.Text(prompt),
			),
		},
	}

	for round := 1; round <= maxClientRounds; round++ {
		result, err := llm.Generate(ctx, client, input, nil)
		if err != nil {
			return fmt.Errorf("round %d: %w", round, err)
		}
		input.Messages = append(input.Messages, result.Message)

		if result.Stop.Kind == llm.StopFinished {
			fmt.Println(result.Message.Text())
			if u := result.Usage; u != nil {
				fmt.Fprintf(os.Stderr, "\nFinal round tokens: %d in, %d out\n", u.TotalInputTokens(), u.OutputTokens)
			}
			return nil
		}
		if result.Stop.Kind != llm.StopToolUse {
			return fmt.Errorf("round %d stopped unexpectedly: %+v", round, result.Stop)
		}

		var replies []llm.Content
		for _, part := range result.Message.Content {
			if part.ToolCall == nil {
				continue
			}
			call := *part.ToolCall
			switch call.Name {
			case responses.VideoMetadataToolName:
				parsed, err := responses.ParseVideoMetadataCall(call)
				if err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "[round %d] video_metadata(video_id=%q)\n", round, parsed.VideoID)
				out, err := src.Metadata().ToolOutput()
				if err != nil {
					return err
				}
				replies = append(replies, llm.Content{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResult{CallID: call.ID, Output: out},
				})
			case responses.VideoReadToolName:
				parsed, err := responses.ParseVideoReadCall(call)
				if err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "[round %d] video_read(video_id=%q, range=[%.2fs, %.2fs), modalities=%v)\n",
					round, parsed.VideoID, parsed.StartSeconds, parsed.EndSeconds, parsed.Modalities)
				readOut, err := src.Read(ctx, parsed)
				if err != nil {
					return err
				}
				out, err := readOut.ToolOutput()
				if err != nil {
					return err
				}
				replies = append(replies, llm.Content{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResult{CallID: call.ID, Output: out},
				})
			default:
				return fmt.Errorf("unexpected tool call %q", call.Name)
			}
		}
		if len(replies) == 0 {
			return fmt.Errorf("round %d stopped for tool_use with no tool calls", round)
		}
		input.Messages = append(input.Messages, llm.UserMessage(replies...))
	}
	return fmt.Errorf("model did not finish within %d rounds", maxClientRounds)
}

func runServerMode(ctx context.Context, client *responses.Client, model, videoPath, prompt string) error {
	apiKey := os.Getenv("OPENAI_API_KEY")
	if apiKey == "" {
		return errors.New("OPENAI_API_KEY is required for -mode server file upload")
	}
	videoTool, err := responses.NewVideoReadTool(responses.VideoReadToolOptions{Execution: "server"})
	if err != nil {
		return err
	}

	uploadPath := videoPath
	if uploadPath == "" {
		tmpDir, err := os.MkdirTemp("", "dashi-openai-video-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmpDir)
		uploadPath = filepath.Join(tmpDir, "demo.mp4")
		fmt.Fprintln(os.Stderr, "Synthesizing 3s test MP4 with ffmpeg...")
		if err := synthesizeTestMP4(ctx, uploadPath); err != nil {
			return err
		}
		if prompt == "" {
			prompt = "Describe the colors in order and what happens to the audio pitch across this video."
		}
	} else if prompt == "" {
		prompt = "Describe what happens in this video, including key timestamps."
	}

	fmt.Fprintf(os.Stderr, "Uploading %s to OpenAI Files API...\n", uploadPath)
	fileID, err := uploadOpenAIFile(ctx, apiKey, uploadPath)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Uploaded file %s; running hosted video_read on %s...\n", fileID, model)
	defer func() {
		delCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := deleteOpenAIFile(delCtx, apiKey, fileID); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to delete %s: %v\n", fileID, err)
		} else {
			fmt.Fprintf(os.Stderr, "Deleted temporary OpenAI file %s\n", fileID)
		}
	}()

	streamed := false
	result, err := llm.Generate(ctx, client, llm.Input{
		Model: model,
		Settings: llm.Settings{
			MaxTokens: 1024,
			Reasoning: &llm.ReasoningSettings{Effort: "low"},
		},
		Tools: []tool.Definition{videoTool.Definition},
		Messages: []llm.Message{
			llm.UserMessage(
				llm.Block(content.VideoBlock(content.Source{
					ID:     fileID,
					Origin: client.FileOrigin(),
				})),
				llm.Text(prompt),
			),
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
	for _, part := range result.Message.Content {
		if u := part.ProviderToolUse; u != nil {
			fmt.Fprintf(os.Stderr, "[server] %s(%s)\n", u.Name, string(u.Input))
		}
	}
	if u := result.Usage; u != nil {
		fmt.Fprintf(os.Stderr, "\nTokens: %d in, %d out\n", u.TotalInputTokens(), u.OutputTokens)
	}
	return nil
}

type videoSource interface {
	Metadata() responses.VideoMetadataOutput
	Read(ctx context.Context, call responses.VideoReadCall) (responses.VideoReadOutput, error)
}

// builtInColorVideo is a pure-Go 3-second synthetic video (red -> green -> blue
// with 440 Hz -> 554 Hz -> 659 Hz tones) so client mode runs without ffmpeg.
type builtInColorVideo struct{}

func (builtInColorVideo) Metadata() responses.VideoMetadataOutput {
	return responses.VideoMetadataOutput{
		DurationSeconds: builtInDurationS,
		Width:           320,
		Height:          240,
		SourceFPS:       2,
		HasAudio:        true,
	}
}

func (builtInColorVideo) Read(_ context.Context, call responses.VideoReadCall) (responses.VideoReadOutput, error) {
	start := math.Max(0, call.StartSeconds)
	end := math.Min(builtInDurationS, call.EndSeconds)
	if end <= start {
		return responses.VideoReadOutput{
			Error: "Requested interval is outside the 3-second video.",
		}, nil
	}
	wantFrames := len(call.Modalities) == 0 || slices.Contains(call.Modalities, "frames")
	wantAudio := slices.Contains(call.Modalities, "audio")

	var out responses.VideoReadOutput
	if wantFrames {
		fps := 2.0
		w, h := 320, 240
		if call.Frames != nil {
			if call.Frames.FPS > 0 {
				fps = call.Frames.FPS
			}
			if call.Frames.Size != nil && call.Frames.Size.Width > 0 && call.Frames.Size.Height > 0 {
				w, h = call.Frames.Size.Width, call.Frames.Size.Height
			}
		}
		step := 1.0 / fps
		for ts := start; ts < end-1e-9 && len(out.Frames) < maxClientFrames; ts += step {
			rounded := math.Round(ts*1000) / 1000
			if len(out.Frames) > 0 && rounded <= out.Frames[len(out.Frames)-1].TimestampSeconds {
				continue
			}
			c := color.RGBA{R: 220, G: 30, B: 30, A: 255} // [0, 1): red
			if ts >= 2.0 {
				c = color.RGBA{R: 30, G: 60, B: 220, A: 255} // [2, 3): blue
			} else if ts >= 1.0 {
				c = color.RGBA{R: 30, G: 190, B: 60, A: 255} // [1, 2): green
			}
			jpegBytes, err := encodeSolidJPEG(w, h, c)
			if err != nil {
				return responses.VideoReadOutput{}, err
			}
			out.Frames = append(out.Frames, responses.VideoReadFrame{
				TimestampSeconds: rounded,
				Data:             jpegBytes,
				MIMEType:         "image/jpeg",
			})
		}
	}
	if wantAudio && (end-start) >= 0.0125 {
		out.Audio = &responses.VideoReadAudio{
			StartSeconds: start,
			Data:         synthesizeSegmentWAV(start, end),
			MIMEType:     "audio/wav",
		}
	}
	return out, nil
}

// localVideo reads a real video file on disk using ffprobe and ffmpeg.
type localVideo struct {
	path        string
	ffmpegPath  string
	ffprobePath string
	meta        responses.VideoMetadataOutput
}

func openLocalVideo(ctx context.Context, path string) (*localVideo, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, errors.New("reading a local -video in client mode requires ffmpeg on PATH")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		return nil, errors.New("reading a local -video in client mode requires ffprobe on PATH")
	}
	meta, err := probeVideo(ctx, ffprobePath, path)
	if err != nil {
		return nil, err
	}
	return &localVideo{
		path:        path,
		ffmpegPath:  ffmpegPath,
		ffprobePath: ffprobePath,
		meta:        meta,
	}, nil
}

func (v *localVideo) Metadata() responses.VideoMetadataOutput { return v.meta }

func (v *localVideo) Read(ctx context.Context, call responses.VideoReadCall) (responses.VideoReadOutput, error) {
	start := math.Max(0, call.StartSeconds)
	end := math.Min(v.meta.DurationSeconds, call.EndSeconds)
	if end <= start {
		return responses.VideoReadOutput{
			Error: fmt.Sprintf("Requested interval [%.2fs, %.2fs) is outside the %.2fs video.", call.StartSeconds, call.EndSeconds, v.meta.DurationSeconds),
		}, nil
	}

	wantFrames := len(call.Modalities) == 0 || slices.Contains(call.Modalities, "frames")
	wantAudio := slices.Contains(call.Modalities, "audio")

	var out responses.VideoReadOutput
	if wantFrames {
		frames, err := v.extractFrames(ctx, start, end, call.Frames)
		if err != nil {
			if ctx.Err() != nil {
				return responses.VideoReadOutput{}, ctx.Err()
			}
			return responses.VideoReadOutput{Error: err.Error()}, nil
		}
		out.Frames = frames
	}
	if wantAudio && v.meta.HasAudio && (end-start) >= 0.0125 {
		wav, err := v.extractAudioWAV(ctx, start, end-start)
		if err != nil {
			if ctx.Err() != nil {
				return responses.VideoReadOutput{}, ctx.Err()
			}
			return responses.VideoReadOutput{Error: err.Error()}, nil
		}
		if len(wav) > 44 {
			out.Audio = &responses.VideoReadAudio{
				StartSeconds: start,
				Data:         wav,
				MIMEType:     "audio/wav",
			}
		}
	}
	if len(out.Frames) == 0 && out.Audio == nil {
		return responses.VideoReadOutput{
			Error: "No frames or audio could be decoded for that interval.",
		}, nil
	}
	return out, nil
}

func (v *localVideo) extractFrames(ctx context.Context, start, end float64, cfg *responses.VideoReadFrames) ([]responses.VideoReadFrame, error) {
	fps := 2.0
	if cfg != nil && cfg.FPS > 0 {
		fps = cfg.FPS
	}
	dur := end - start
	// Keep frame counts bounded if the model asks for a high FPS over a long range.
	if dur*fps > maxClientFrames {
		fps = float64(maxClientFrames) / dur
	}

	var cropFilter string
	if cfg != nil && len(cfg.Crop) > 0 {
		var err error
		cropFilter, err = parseCropFilter(cfg.Crop, v.meta.Width, v.meta.Height)
		if err != nil {
			return nil, err
		}
	}
	var filters []string
	if cropFilter != "" {
		filters = append(filters, cropFilter)
	}
	filters = append(filters, fmt.Sprintf("fps=%g", fps))
	if cfg != nil && cfg.Size != nil && cfg.Size.Width > 0 && cfg.Size.Height > 0 {
		filters = append(filters, fmt.Sprintf("scale=%d:%d", cfg.Size.Width, cfg.Size.Height))
	}

	tmpDir, err := os.MkdirTemp("", "dashi-frames-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	pattern := filepath.Join(tmpDir, "frame_%04d.jpg")
	cmd := exec.CommandContext(ctx, v.ffmpegPath,
		"-hide_banner", "-loglevel", "error",
		"-ss", fmt.Sprintf("%.6f", start),
		"-t", fmt.Sprintf("%.6f", dur),
		"-i", v.path,
		"-vf", strings.Join(filters, ","),
		"-frames:v", strconv.Itoa(maxClientFrames),
		"-q:v", "4",
		pattern,
	)
	if stderr, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg extract frames: %w (%s)", err, strings.TrimSpace(string(stderr)))
	}

	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jpg") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)

	// If a very short clip yielded 0 frames under the fps filter, grab one frame at start.
	if len(names) == 0 {
		single := filepath.Join(tmpDir, "frame_0001.jpg")
		var singleFilters []string
		if cropFilter != "" {
			singleFilters = append(singleFilters, cropFilter)
		}
		if cfg != nil && cfg.Size != nil && cfg.Size.Width > 0 && cfg.Size.Height > 0 {
			singleFilters = append(singleFilters, fmt.Sprintf("scale=%d:%d", cfg.Size.Width, cfg.Size.Height))
		}
		args := []string{
			"-hide_banner", "-loglevel", "error",
			"-ss", fmt.Sprintf("%.6f", start),
			"-i", v.path,
			"-frames:v", "1",
			"-q:v", "4",
		}
		if len(singleFilters) > 0 {
			args = append(args, "-vf", strings.Join(singleFilters, ","))
		}
		args = append(args, single)
		if stderr, err := exec.CommandContext(ctx, v.ffmpegPath, args...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("ffmpeg extract single frame: %w (%s)", err, strings.TrimSpace(string(stderr)))
		}
		if _, err := os.Stat(single); err == nil {
			names = []string{"frame_0001.jpg"}
		}
	}

	step := 1.0 / fps
	frames := make([]responses.VideoReadFrame, 0, len(names))
	for i, name := range names {
		ts := start + float64(i)*step
		if i > 0 && ts >= end {
			break
		}
		rounded := math.Round(ts*1000) / 1000
		if len(frames) > 0 && rounded <= frames[len(frames)-1].TimestampSeconds {
			continue
		}
		data, err := os.ReadFile(filepath.Join(tmpDir, name))
		if err != nil {
			return nil, err
		}
		frames = append(frames, responses.VideoReadFrame{
			TimestampSeconds: rounded,
			Data:             data,
			MIMEType:         "image/jpeg",
		})
	}
	return frames, nil
}

func (v *localVideo) extractAudioWAV(ctx context.Context, start, dur float64) ([]byte, error) {
	cmd := exec.CommandContext(ctx, v.ffmpegPath,
		"-hide_banner", "-loglevel", "error",
		"-ss", fmt.Sprintf("%.6f", start),
		"-t", fmt.Sprintf("%.6f", dur),
		"-i", v.path,
		"-vn", "-ac", "1", "-ar", "16000", "-f", "wav", "pipe:1",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg extract audio: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func parseCropFilter(raw json.RawMessage, srcW, srcH int) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var c struct {
		X      int `json:"x"`
		Y      int `json:"y"`
		Left   int `json:"left"`
		Top    int `json:"top"`
		Width  int `json:"width"`
		Height int `json:"height"`
	}
	if err := json.Unmarshal(trimmed, &c); err != nil {
		return "", fmt.Errorf("invalid crop specification: %w", err)
	}
	if c.Width <= 0 || c.Height <= 0 {
		return "", errors.New("crop width and height must be positive")
	}
	x := max(0, max(c.X, c.Left))
	y := max(0, max(c.Y, c.Top))
	w := min(c.Width, srcW-x)
	h := min(c.Height, srcH-y)
	if w <= 0 || h <= 0 {
		return "", fmt.Errorf("requested crop falls outside the %dx%d frame", srcW, srcH)
	}
	return fmt.Sprintf("crop=%d:%d:%d:%d", w, h, x, y), nil
}

func probeVideo(ctx context.Context, ffprobePath, path string) (responses.VideoMetadataOutput, error) {
	cmd := exec.CommandContext(ctx, ffprobePath,
		"-v", "error",
		"-show_format", "-show_streams",
		"-of", "json",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return responses.VideoMetadataOutput{}, fmt.Errorf("ffprobe %s: %w", path, err)
	}
	var parsed struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType    string `json:"codec_type"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			AvgFrameRate string `json:"avg_frame_rate"`
			RFrameRate   string `json:"r_frame_rate"`
			Duration     string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return responses.VideoMetadataOutput{}, fmt.Errorf("parse ffprobe JSON: %w", err)
	}

	var meta responses.VideoMetadataOutput
	meta.DurationSeconds, _ = strconv.ParseFloat(parsed.Format.Duration, 64)
	for _, s := range parsed.Streams {
		switch s.CodecType {
		case "video":
			if meta.Width == 0 && s.Width > 0 && s.Height > 0 {
				meta.Width = s.Width
				meta.Height = s.Height
				meta.SourceFPS = parseRate(s.AvgFrameRate)
				if meta.SourceFPS <= 0 {
					meta.SourceFPS = parseRate(s.RFrameRate)
				}
				if meta.DurationSeconds <= 0 {
					meta.DurationSeconds, _ = strconv.ParseFloat(s.Duration, 64)
				}
			}
		case "audio":
			meta.HasAudio = true
		}
	}
	if meta.SourceFPS <= 0 {
		meta.SourceFPS = 30
	}
	if err := meta.Validate(); err != nil {
		return responses.VideoMetadataOutput{}, fmt.Errorf("video metadata invalid: %w", err)
	}
	return meta, nil
}

func parseRate(s string) float64 {
	numStr, denStr, ok := strings.Cut(s, "/")
	if !ok {
		v, _ := strconv.ParseFloat(s, 64)
		return v
	}
	num, err1 := strconv.ParseFloat(numStr, 64)
	den, err2 := strconv.ParseFloat(denStr, 64)
	if err1 != nil || err2 != nil || den <= 0 {
		return 0
	}
	return num / den
}

func synthesizeTestMP4(ctx context.Context, outPath string) error {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return errors.New("-mode server without -video requires ffmpeg on PATH to generate a test MP4")
	}
	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=red:s=320x240:d=1:r=2",
		"-f", "lavfi", "-i", "color=c=green:s=320x240:d=1:r=2",
		"-f", "lavfi", "-i", "color=c=blue:s=320x240:d=1:r=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=1:sample_rate=16000",
		"-f", "lavfi", "-i", "sine=frequency=554:duration=1:sample_rate=16000",
		"-f", "lavfi", "-i", "sine=frequency=659:duration=1:sample_rate=16000",
		"-filter_complex", "[0:v][1:v][2:v]concat=n=3:v=1:a=0[v];[3:a][4:a][5:a]concat=n=3:v=0:a=1[a]",
		"-map", "[v]", "-map", "[a]",
		"-pix_fmt", "yuv420p", "-c:v", "libx264", "-c:a", "aac",
		outPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg synthesize test MP4: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func uploadOpenAIFile(ctx context.Context, apiKey, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("purpose", "user_data"); err != nil {
		return "", err
	}
	part, err := writer.CreateFormFile("file", filepath.Base(path))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, f); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, openAIFilesURL, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("upload file HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.ID == "" {
		return "", fmt.Errorf("unexpected upload response: %s", strings.TrimSpace(string(raw)))
	}
	return parsed.ID, nil
}

func deleteOpenAIFile(ctx context.Context, apiKey, fileID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, openAIFilesURL+"/"+fileID, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return nil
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

// synthesizeSegmentWAV generates a mono 16 kHz PCM WAV clip matching the built-in
// video's pitch per second (440 Hz in [0,1), 554 Hz in [1,2), 659 Hz in [2,3)).
func synthesizeSegmentWAV(start, end float64) []byte {
	const sampleRate = 16000
	samples := max(int(math.Ceil((end-start)*sampleRate)), sampleRate/50)
	dataBytes := samples * 2
	buf := make([]byte, 44+dataBytes)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataBytes))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate*2)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataBytes))

	for i := range samples {
		t := start + float64(i)/float64(sampleRate)
		freq := 440.0
		if t >= 2.0 {
			freq = 659.25
		} else if t >= 1.0 {
			freq = 554.37
		}
		sample := int16(10000 * math.Sin(2*math.Pi*freq*t))
		binary.LittleEndian.PutUint16(buf[44+i*2:46+i*2], uint16(sample))
	}
	return buf
}
