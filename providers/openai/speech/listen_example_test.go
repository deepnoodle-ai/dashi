package speech_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/deepnoodle-ai/dashi/content"
	openaispeech "github.com/deepnoodle-ai/dashi/providers/openai/speech"
	"github.com/deepnoodle-ai/dashi/realtime"
	"github.com/deepnoodle-ai/dashi/speech"
)

// exampleConnection plays OpenAI's side of a realtime transcription session
// with messages shaped as the live probe recorded them, so the example makes
// no billable call.
type exampleConnection struct {
	reads   chan string
	appends int
}

func (c *exampleConnection) Read(ctx context.Context) ([]byte, error) {
	select {
	case m := <-c.reads:
		return []byte(m), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *exampleConnection) Write(_ context.Context, b []byte) error {
	var m struct{ Type string }
	json.Unmarshal(b, &m)
	switch m.Type {
	case "session.update":
		c.reads <- `{"type":"session.updated","session":{"type":"transcription"}}`
	case "input_audio_buffer.append":
		if c.appends++; c.appends == 3 {
			// Voice detection cuts the first utterance at a pause.
			c.reads <- `{"type":"input_audio_buffer.committed","previous_item_id":null,"item_id":"item_1"}`
			c.reads <- `{"type":"conversation.item.input_audio_transcription.delta","item_id":"item_1","content_index":0,"delta":"Hello"}`
			c.reads <- `{"type":"conversation.item.input_audio_transcription.delta","item_id":"item_1","content_index":0,"delta":" Dashi."}`
			c.reads <- `{"type":"conversation.item.input_audio_transcription.completed","item_id":"item_1","content_index":0,"transcript":"Hello Dashi.","usage":{"type":"tokens","total_tokens":22,"input_tokens":16,"input_token_details":{"text_tokens":3,"audio_tokens":13},"output_tokens":6}}`
		}
	case "input_audio_buffer.commit":
		// Finish cuts the rest of the audio.
		c.reads <- `{"type":"input_audio_buffer.committed","previous_item_id":"item_1","item_id":"item_2"}`
		c.reads <- `{"type":"conversation.item.input_audio_transcription.completed","item_id":"item_2","content_index":0,"transcript":"Streaming works.","usage":{"type":"tokens","total_tokens":21,"input_tokens":16,"input_token_details":{"text_tokens":3,"audio_tokens":13},"output_tokens":5}}`
	case "input_audio_buffer.clear":
		c.reads <- `{"type":"input_audio_buffer.cleared"}`
	}
	return nil
}

func (*exampleConnection) Close() error { return nil }

func ExampleClient_Listen() {
	client, err := openaispeech.New(openaispeech.Config{
		APIKey: "example-fake-key",
		Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
			return &exampleConnection{reads: make(chan string, 16)}, nil
		},
	})
	if err != nil {
		panic(err)
	}
	ctx := context.Background()
	session, err := client.Listen(ctx, speech.ListenInput{
		Model:  "gpt-4o-mini-transcribe",
		Format: content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 1},
	})
	if err != nil {
		panic(err)
	}
	defer session.Close()

	// 100 ms frames of 24 kHz PCM16 mono, as a microphone would deliver them.
	for range 3 {
		if err := session.Send(ctx, make([]byte, 4800)); err != nil {
			panic(err)
		}
	}
	var finals []string
	show := func(event speech.ListenEvent) {
		switch event.Kind {
		case speech.ListenEventPartial, speech.ListenEventFinal:
			if event.Kind == speech.ListenEventFinal {
				finals = append(finals, event.Text)
			}
			fmt.Printf("%s %d: %s\n", event.Kind, event.Utterance, event.Text)
		case speech.ListenEventUsage:
			fmt.Printf("usage: %.1f s of audio\n", event.Usage.AudioSeconds)
		default:
			fmt.Println(event.Kind)
		}
	}
	for range 3 {
		event, err := session.Receive(ctx)
		if err != nil {
			panic(err)
		}
		show(event)
	}

	// The speaker goes on, then stops: Finish cuts the last utterance.
	if err := session.Send(ctx, make([]byte, 4800)); err != nil {
		panic(err)
	}
	if err := session.Finish(ctx); err != nil {
		panic(err)
	}
	for {
		event, err := session.Receive(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			panic(err)
		}
		show(event)
	}
	fmt.Println(strings.Join(finals, " "))
	// Output:
	// partial 0: Hello
	// partial 0: Hello Dashi.
	// final 0: Hello Dashi.
	// final 1: Streaming works.
	// usage: 0.4 s of audio
	// done
	// Hello Dashi. Streaming works.
}
