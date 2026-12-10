package geminilive_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/providers/google/geminilive"
	"github.com/deepnoodle-ai/dashi/realtime"
	"github.com/deepnoodle-ai/dashi/speech"
)

// listenConnection plays Gemini's side of a Live transcription session with
// messages shaped as the live probe recorded them, so the example makes no
// billable call.
type listenConnection struct {
	reads  chan string
	audios int
}

func (c *listenConnection) Read(ctx context.Context) ([]byte, error) {
	select {
	case m := <-c.reads:
		return []byte(m), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *listenConnection) Write(_ context.Context, b []byte) error {
	var m struct {
		Setup         any
		RealtimeInput struct {
			Audio          any
			AudioStreamEnd bool
		}
	}
	json.Unmarshal(b, &m)
	switch {
	case m.Setup != nil:
		c.reads <- `{"setupComplete":{}}`
	case m.RealtimeInput.Audio != nil:
		if c.audios++; c.audios == 3 {
			// Voice detection hears the first utterance and its pause.
			c.reads <- `{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.200s"}}`
			c.reads <- `{"serverContent":{"interimInputTranscription":{"text":"Hello"}}}`
			c.reads <- `{"serverContent":{"inputTranscription":{"text":"Hello, Dashi."}}}`
			c.reads <- `{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"2.240s"}}`
			c.reads <- `{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"2.560s"}}`
		}
	case m.RealtimeInput.AudioStreamEnd:
		// The stream end settles the utterance in progress.
		c.reads <- `{"serverContent":{"inputTranscription":{"text":" Streaming works."}}}`
		c.reads <- `{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"3.412812500s"}}`
	}
	return nil
}

func (*listenConnection) Close() error { return nil }

func ExampleClient_Listen() {
	client, err := geminilive.New(geminilive.Config{
		APIKey: "example-fake-key",
		Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
			return &listenConnection{reads: make(chan string, 16)}, nil
		},
	})
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	session, err := client.Listen(ctx, speech.ListenInput{
		Model:      "gemini-transcribe-live-1",
		Vocabulary: []string{"Dashi"},
		Format:     content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1},
	})
	if err != nil {
		panic(err)
	}
	defer session.Close()

	// 100 ms frames of 16 kHz PCM16 mono, as a microphone would deliver them.
	for range 3 {
		if err := session.Send(ctx, make([]byte, 3200)); err != nil {
			panic(err)
		}
	}
	// The speaker stops: Finish settles the last utterance.
	if err := session.Finish(ctx); err != nil {
		panic(err)
	}
	var finals []string
	for {
		event, err := session.Receive(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			panic(err)
		}
		switch event.Kind {
		case speech.ListenEventPartial, speech.ListenEventFinal:
			if event.Kind == speech.ListenEventFinal {
				finals = append(finals, event.Text)
			}
			fmt.Printf("%s %d: %s\n", event.Kind, event.Utterance, event.Text)
		case speech.ListenEventUsage:
			fmt.Printf("usage: %.1f s of audio\n", event.Usage.AudioSeconds)
		default:
			fmt.Printf("%s %d\n", event.Kind, event.Utterance)
		}
	}
	fmt.Println(strings.Join(finals, " "))
	// Output:
	// speech_started 0
	// partial 0: Hello
	// final 0: Hello, Dashi.
	// speech_stopped 0
	// speech_started 1
	// final 1: Streaming works.
	// speech_stopped 1
	// usage: 0.3 s of audio
	// done 0
	// Hello, Dashi. Streaming works.
}
