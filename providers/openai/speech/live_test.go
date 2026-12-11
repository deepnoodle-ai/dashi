package speech

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/deepnoodle-ai/dashi/internal/realtimewire"
	"github.com/deepnoodle-ai/dashi/realtime"
	"github.com/deepnoodle-ai/dashi/speech"
)

// TestLiveBatchSpeechEndpoints is an explicitly opt-in, billable provider
// probe. Fixture tests alone do not prove remote model acceptance.
func TestLiveBatchSpeechEndpoints(t *testing.T) {
	if os.Getenv("DASHI_LIVE_SPEECH") != "1" {
		t.Skip("set DASHI_LIVE_SPEECH=1 for the live batch speech probe")
	}
	if os.Getenv("OPENAI_API_KEY") == "" {
		t.Skip("OPENAI_API_KEY is required for the live batch speech probe")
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
			Model: synthesisModel,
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
	})
	if generated.Audio.Audio == nil {
		t.Fatal("synthesis did not yield audio for transcription probe")
	}
	t.Run("Transcription", func(t *testing.T) {
		request, err := client.PrepareTranscription(ctx, speech.TranscribeInput{
			Model:    transcribeModel,
			Audio:    generated.Audio.Clone(),
			Language: "en",
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.SendTranscription(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if result.Text == "" {
			t.Fatal("provider returned no transcript for generated speech")
		}
		t.Logf("%s: %q", transcribeModel, result.Text)
	})
}

// TestLiveListen is an explicitly opt-in, billable probe of Listen against
// each streaming model. It streams about 3 s of synthesized speech, two
// phrases apart, at real-time pace, and checks the finals, their order and
// the usage. With DASHI_LIVE_RECORD=1 it rewrites
// testdata/listen-<model>.jsonl with the server messages it received, which
// the fake-connection tests replay.
func TestLiveListen(t *testing.T) {
	if os.Getenv("DASHI_LIVE_SPEECH") != "1" {
		t.Skip("set DASHI_LIVE_SPEECH=1 for the live listen probe")
	}
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		t.Skip("OPENAI_API_KEY is required for the live listen probe")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	pcm := liveSpeechPCM(ctx, t, key)
	for _, name := range listenModels {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var received [][]byte
			client, err := New(Config{Dial: func(ctx context.Context, url string,
				header http.Header, client *http.Client) (realtime.Connection, error) {
				conn, err := realtimewire.Dial(ctx, url, header, client)
				if err != nil {
					return nil, err
				}
				return recordingConnection{conn, func(b []byte) {
					mu.Lock()
					received = append(received, slices.Clone(b))
					mu.Unlock()
				}}, nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			session, err := client.Listen(ctx, speech.ListenInput{
				Model: name, Language: "en", Prompt: "Dashi",
				Format: listenFormat,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			sendErr := make(chan error, 1)
			go func() {
				const frame = 4800 // 100 ms
				for i := 0; i < len(pcm); i += frame {
					if err := session.Send(ctx, pcm[i:min(i+frame, len(pcm))]); err != nil {
						sendErr <- err
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
				sendErr <- session.Finish(ctx)
			}()
			var finals []string
			var usage *speech.ListenUsage
			partials := 0
			for {
				event, err := session.Receive(ctx)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				switch event.Kind {
				case speech.ListenEventPartial:
					partials++
				case speech.ListenEventFinal:
					if event.Utterance != len(finals) || event.Failed {
						t.Fatalf("final %+v after %d finals", event, len(finals))
					}
					finals = append(finals, event.Text)
				case speech.ListenEventUsage:
					usage = event.Usage
				}
			}
			if err := <-sendErr; err != nil {
				t.Fatal(err)
			}
			// Letters only: a model may write "StreamingWorks" or "Dashy".
			text := strings.Map(func(r rune) rune {
				if unicode.IsLetter(r) {
					return unicode.ToLower(r)
				}
				return -1
			}, strings.Join(finals, ""))
			t.Logf("%d partials, finals %q, usage %+v provider %+v", partials, finals, usage, usage.ProviderTokens)
			if !strings.HasPrefix(text, "hello") || !strings.HasSuffix(text, "streamingworks") {
				t.Fatalf("finals %q miss the spoken words", finals)
			}
			want := float64(len(pcm)) / 48000
			if usage == nil || usage.AudioSeconds != want {
				t.Fatalf("usage %+v; want %v audio seconds", usage, want)
			}
			// gpt-live-transcribe and gpt-transcribe report billed seconds;
			// the others tokens.
			seconds := !voiceDetection(name)
			if seconds && (usage.ProviderTokens != nil || usage.ProviderAudioSeconds < want-1) ||
				!seconds && (usage.ProviderTokens == nil || usage.ProviderAudioSeconds != 0) {
				t.Fatalf("provider usage %+v, %v s", usage.ProviderTokens, usage.ProviderAudioSeconds)
			}
			if os.Getenv("DASHI_LIVE_RECORD") == "1" {
				var b bytes.Buffer
				for _, m := range received {
					b.Write(m)
					b.WriteByte('\n')
				}
				if err := os.WriteFile(filepath.Join("testdata", "listen-"+name+".jsonl"),
					b.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

type recordingConnection struct {
	realtime.Connection
	record func([]byte)
}

func (c recordingConnection) Read(ctx context.Context) ([]byte, error) {
	b, err := c.Connection.Read(ctx)
	if err == nil {
		c.record(b)
	}
	return b, err
}

// liveSpeechPCM synthesizes two phrases as 24 kHz PCM16 mono and joins them
// with 0.8 s of silence, so voice detection cuts two utterances.
func liveSpeechPCM(ctx context.Context, t *testing.T, key string) []byte {
	t.Helper()
	var pcm []byte
	for i, text := range []string{"Hello, Dashi.", "Streaming works."} {
		if i > 0 {
			pcm = append(pcm, make([]byte, 48000*6/10)...)
		}
		body, _ := json.Marshal(map[string]any{"model": synthesisModel,
			"input": text, "voice": "alloy", "speed": 1.5, "response_format": "pcm"})
		request, err := http.NewRequestWithContext(ctx, http.MethodPost,
			endpoint+"/audio/speech", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+key)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		audio, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("synthesis: HTTP %d, %v", response.StatusCode, err)
		}
		pcm = append(pcm, audio[:len(audio)&^1]...)
	}
	return append(pcm, make([]byte, 48000*3/10)...)
}
