//go:build live

package geminilive

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/realtime"
)

// TestLiveConversation opens one short Gemini Live session on the Gemini
// API: it seeds History, waits, then asks one text question that needs the
// History, and expects exactly one response. Run with DASHI_LIVE_TEST=1
// and GEMINI_API_KEY; GEMINI_LIVE_MODEL overrides DefaultModel.
func TestLiveConversation(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to open a paid Live session")
	}
	if os.Getenv("GEMINI_API_KEY") == "" {
		t.Fatal("GEMINI_API_KEY is required")
	}
	modelName := os.Getenv("GEMINI_LIVE_MODEL")
	client, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	live, err := client.Connect(ctx, realtime.Config{
		Model:        modelName,
		Instructions: "Answer in one short sentence.",
		History: []realtime.HistoryItem{
			{Speaker: realtime.SpeakerUser, Text: "My favorite color is teal."},
			{Speaker: realtime.SpeakerAssistant, Text: "Noted, teal it is."},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	t.Logf("model %s", live.Info().Model)

	// A canceled Receive closes the socket, so wait without reading: a reply
	// to History would arrive before the answer and count as a second
	// response below.
	time.Sleep(4 * time.Second)
	if err := live.Send(ctx, realtime.Command{
		Kind: realtime.CommandText,
		Text: "What is my favorite color?",
	}); err != nil {
		t.Fatal(err)
	}
	var transcript strings.Builder
	audio, responses := 0, 0
	for {
		event, err := live.Receive(ctx)
		if err != nil {
			t.Fatalf("receive: %v (transcript %q)", err, transcript.String())
		}
		switch event.Kind {
		case realtime.EventResponseStarted:
			responses++
		case realtime.EventAudio:
			audio += len(event.Audio.Data)
		case realtime.EventTranscript:
			if event.Transcript.Speaker != realtime.SpeakerAssistant {
				continue
			}
			if event.Transcript.Mode == realtime.TranscriptModeReplace {
				transcript.Reset()
			}
			transcript.WriteString(event.Transcript.Text)
		case realtime.EventUsage:
			t.Logf("usage %+v", *event.Usage)
		case realtime.EventError:
			t.Fatalf("error event: %v", event.Error)
		}
		if event.Kind == realtime.EventResponseCompleted {
			break
		}
	}
	t.Logf("transcript %q, %d audio bytes", transcript.String(), audio)
	if responses != 1 {
		t.Fatalf("%d responses; the model answered History", responses)
	}
	if audio == 0 || !strings.Contains(strings.ToLower(transcript.String()), "teal") {
		t.Fatal("answer did not use the seeded History")
	}
}

// TestLiveDuplexConversation opens one short gemini-live-duplex-1 session over
// the Live Interactions WebSocket API, instructs the model to greet first using
// seeded silent History, streams 16 kHz zero-PCM keepalive chunks, and verifies
// audio and transcript output. Run with DASHI_LIVE_TEST=1 and GEMINI_API_KEY.
func TestLiveDuplexConversation(t *testing.T) {
	if os.Getenv("DASHI_LIVE_TEST") != "1" {
		t.Skip("set DASHI_LIVE_TEST=1 to open a paid Live Duplex session")
	}
	if os.Getenv("GEMINI_API_KEY") == "" {
		t.Fatal("GEMINI_API_KEY is required")
	}
	client, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	live, err := client.Connect(ctx, realtime.Config{
		Model:        "gemini-live-duplex-1",
		Instructions: "Greet the user in one short sentence as soon as the session starts, mentioning their favorite color from history.",
		History: []realtime.HistoryItem{
			{Speaker: realtime.SpeakerUser, Text: "My favorite color is teal."},
			{Speaker: realtime.SpeakerAssistant, Text: "Noted, teal it is."},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	t.Logf("model %s session %s", live.Info().Model, live.Info().SessionID)

	// Stream 100 ms zero-PCM silence chunks so full-duplex inference advances.
	keepaliveCtx, stopKeepalive := context.WithCancel(ctx)
	defer stopKeepalive()
	go func() {
		silence := make([]byte, 3200) // 100 ms of 16 kHz 16-bit mono PCM
		frame := &realtime.AudioFrame{Data: silence, Format: live.Info().InputFormat}
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			if err := live.Send(keepaliveCtx, realtime.Command{Kind: realtime.CommandAudio, Audio: frame}); err != nil {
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
		event, err := live.Receive(ctx)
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
		if audio > 0 && strings.Contains(strings.ToLower(transcript.String()), "teal") {
			break
		}
	}
	t.Logf("duplex transcript %q, %d audio bytes", transcript.String(), audio)
}
