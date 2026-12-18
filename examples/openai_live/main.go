// Command openai_live runs a live full-duplex voice conversation with
// gpt-live-1.2 over OpenAI's GPT-Live WebSocket API.
//
// It uses ffmpeg to capture 24 kHz mono PCM from the default microphone and
// ffplay to play 24 kHz mono PCM responses while printing live transcripts.
// Use headphones to prevent speaker audio from leaking back into the mic.
//
// Set OPENAI_API_KEY before running. Optional environment variables:
//   - OPENAI_LIVE_VOICE: voice name (default "marin")
//   - OPENAI_LIVE_MIC: ffmpeg input device (default ":default" on macOS, "default" on Linux)
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync"

	openailive "github.com/deepnoodle-ai/dashi/providers/openai/live"
	"github.com/deepnoodle-ai/dashi/realtime"
)

const chunkBytes = 4800 // 100 ms of 24 kHz, 16-bit signed little-endian mono PCM

func main() {
	log.SetFlags(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return errors.New("openai_live requires ffmpeg on PATH for microphone capture")
	}
	ffplayPath, err := exec.LookPath("ffplay")
	if err != nil {
		return errors.New("openai_live requires ffplay on PATH for audio playback")
	}

	client, err := openailive.New(openailive.Config{})
	if err != nil {
		return err
	}
	voice := os.Getenv("OPENAI_LIVE_VOICE")
	if voice == "" {
		voice = openailive.DefaultVoice
	}
	connCtx, cancelConn := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelConn()
	stopConnectCancel := context.AfterFunc(ctx, cancelConn)
	session, err := client.ConnectWithOptions(connCtx, realtime.Config{
		Model:        openailive.DefaultModel,
		Voice:        voice,
		Instructions: "Have a natural, concise spoken conversation.",
	}, openailive.Options{
		DeveloperInput: []string{
			"Greet the caller briefly in English, then pause and listen.",
		},
	})
	stopConnectCancel()
	if err != nil {
		return err
	}
	defer session.Close()

	info := session.Info()
	fmt.Printf("Connected to %s (session %s, voice %s)\n", info.Model, info.SessionID, voice)
	fmt.Println("Speak into your microphone (headphones recommended). Press Ctrl-C to end.")

	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	micCmd, micOut, err := startMic(sessionCtx, ffmpegPath)
	if err != nil {
		return err
	}
	playCmd, playIn, err := startPlayer(sessionCtx, ffplayPath)
	if err != nil {
		_ = micCmd.Process.Kill()
		_ = micCmd.Wait()
		return err
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	// Capture 100 ms 24 kHz PCM chunks from the microphone and stream them to
	// gpt-live-1.2. Continuous audio keeps full-duplex inference advancing.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		buf := make([]byte, chunkBytes)
		for {
			_, err := io.ReadFull(micOut, buf)
			if err != nil {
				if sessionCtx.Err() != nil || errors.Is(err, io.EOF) {
					return
				}
				errCh <- fmt.Errorf("microphone read: %w", err)
				cancel()
				return
			}
			frame := &realtime.AudioFrame{
				Data:   append([]byte(nil), buf...),
				Format: info.InputFormat,
			}
			if err := session.Send(sessionCtx, realtime.Command{
				Kind:  realtime.CommandAudio,
				Audio: frame,
			}); err != nil {
				if sessionCtx.Err() != nil || errors.Is(err, realtime.ErrClosed) {
					return
				}
				errCh <- fmt.Errorf("send audio: %w", err)
				cancel()
				return
			}
		}
	}()

	// Receive 24 kHz PCM audio and overlapping transcripts from the model.
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		defer playIn.Close()
		var lastSpeaker realtime.Speaker
		for {
			event, err := session.Receive(sessionCtx)
			if err != nil {
				if sessionCtx.Err() != nil || errors.Is(err, io.EOF) || errors.Is(err, realtime.ErrClosed) {
					return
				}
				errCh <- fmt.Errorf("receive: %w", err)
				cancel()
				return
			}
			switch event.Kind {
			case realtime.EventAudio:
				if _, err := playIn.Write(event.Audio.Data); err != nil {
					if sessionCtx.Err() != nil {
						return
					}
					errCh <- fmt.Errorf("audio playback: %w", err)
					cancel()
					return
				}
			case realtime.EventTranscript:
				if event.Transcript.Text != "" {
					if event.Transcript.Speaker != lastSpeaker {
						if lastSpeaker != "" {
							fmt.Println()
						}
						fmt.Printf("[%s] ", event.Transcript.Speaker)
						lastSpeaker = event.Transcript.Speaker
					}
					fmt.Print(event.Transcript.Text)
				}
			case realtime.EventError:
				fmt.Fprintf(os.Stderr, "\nserver error: %v\n", event.Error)
			}
		}
	}()

	<-sessionCtx.Done()
	_ = session.Close()
	_ = playIn.Close()
	if micCmd.Process != nil {
		_ = micCmd.Process.Kill()
	}
	if playCmd.Process != nil {
		_ = playCmd.Process.Kill()
	}
	wg.Wait()
	_ = micCmd.Wait()
	_ = playCmd.Wait()
	fmt.Println()

	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

func startMic(ctx context.Context, ffmpegPath string) (*exec.Cmd, io.ReadCloser, error) {
	format, device := micInput()
	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-loglevel", "error",
		"-f", format, "-i", device,
		"-ac", "1", "-ar", "24000", "-f", "s16le", "pipe:1",
	)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start ffmpeg mic capture: %w", err)
	}
	return cmd, out, nil
}

func startPlayer(ctx context.Context, ffplayPath string) (*exec.Cmd, io.WriteCloser, error) {
	cmd := exec.CommandContext(ctx, ffplayPath,
		"-hide_banner", "-loglevel", "error",
		"-nodisp", "-autoexit",
		"-fflags", "nobuffer", "-flags", "low_delay",
		"-f", "s16le", "-ar", "24000", "-ch_layout", "mono",
		"-i", "pipe:0",
	)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start ffplay audio playback: %w", err)
	}
	return cmd, in, nil
}

func micInput() (format, device string) {
	device = os.Getenv("OPENAI_LIVE_MIC")
	switch runtime.GOOS {
	case "darwin":
		if device == "" {
			device = ":default"
		}
		return "avfoundation", device
	default:
		if device == "" {
			device = "default"
		}
		return "pulse", device
	}
}
