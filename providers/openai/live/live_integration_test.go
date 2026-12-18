//go:build live

package live

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/realtime"
)

// TestLiveOpenAISession opens one short gpt-live-1.2 session over OpenAI's
// primary WebSocket, provides a startup developer greeting instruction, streams
// continuous 24 kHz zero-PCM silence chunks, verifies audio and assistant
// transcript output, and closes cleanly. Run with DASHI_LIVE_TEST=1 and
// OPENAI_API_KEY.
func TestLiveOpenAISession(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to open a paid OpenAI GPT-Live session")
	}
	if os.Getenv("OPENAI_API_KEY") == "" {
		t.Fatal("OPENAI_API_KEY is required")
	}
	client, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	sess, err := client.ConnectWithOptions(ctx, realtime.Config{
		Model:        DefaultModel,
		Instructions: "You are a concise voice assistant. Reply in one short sentence.",
		History: []realtime.HistoryItem{
			{Speaker: realtime.SpeakerUser, Text: "My favorite color is teal."},
			{Speaker: realtime.SpeakerAssistant, Text: "Noted, teal it is."},
		},
	}, Options{
		SpeechEagerness: SpeechEagernessMedium,
		DeveloperInput: []string{
			"Greet the caller now in English in one short sentence and mention their favorite color from history, then pause and listen.",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}()
	t.Logf("model %s session %s", sess.Info().Model, sess.Info().SessionID)

	// Stream 100 ms 24 kHz zero-PCM chunks so full-duplex inference advances.
	keepaliveCtx, stopKeepalive := context.WithCancel(ctx)
	defer stopKeepalive()
	go func() {
		silence := make([]byte, 4800) // 100 ms of 24 kHz 16-bit signed LE mono PCM
		frame := &realtime.AudioFrame{Data: silence, Format: sess.Info().InputFormat}
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			if err := sess.Send(keepaliveCtx, realtime.Command{Kind: realtime.CommandAudio, Audio: frame}); err != nil {
				return
			}
			select {
			case <-keepaliveCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()

	var transcript strings.Builder
	audio := 0
	for {
		event, err := sess.Receive(ctx)
		if err != nil {
			t.Fatalf("receive: %v (audio=%d transcript=%q)", err, audio, transcript.String())
		}
		switch event.Kind {
		case realtime.EventAudio:
			audio += len(event.Audio.Data)
		case realtime.EventTranscript:
			if event.Transcript.Speaker == realtime.SpeakerAssistant {
				transcript.WriteString(event.Transcript.Text)
			}
		case realtime.EventError:
			t.Fatalf("error event: %v", event.Error)
		}
		if audio > 0 && strings.TrimSpace(transcript.String()) != "" {
			break
		}
	}
	stopKeepalive()
	t.Logf("openai live transcript %q, %d audio bytes", transcript.String(), audio)
}
