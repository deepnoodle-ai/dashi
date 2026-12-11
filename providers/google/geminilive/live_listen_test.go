//go:build live

package geminilive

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
	"golang.org/x/oauth2/google"
)

// TestLiveListen streams testdata/listen-speech.pcm ("Hello, Dashi.", a
// pause, "Streaming works.") at real-time pace to each Listen model on the
// Gemini API. Run with DASHI_LIVE_SPEECH=1 and GEMINI_API_KEY; add
// DASHI_LIVE_VERTEX_TEST=1 and Application Default Credentials (project
// from GOOGLE_CLOUD_PROJECT) to also run on Vertex in us.
// DASHI_LIVE_RECORD=1 rewrites the replay recordings in testdata/.
func TestLiveListen(t *testing.T) {
	if os.Getenv("DASHI_LIVE_SPEECH") != "1" {
		t.Skip("set DASHI_LIVE_SPEECH=1 for the live listen probe")
	}
	pcm, err := os.ReadFile(filepath.Join("testdata", "listen-speech.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	type destination struct {
		name   string
		vertex *VertexConfig
	}
	destinations := []destination{{name: "gemini"}}
	if os.Getenv("DASHI_LIVE_VERTEX_TEST") == "1" {
		tokens, err := google.DefaultTokenSource(t.Context(), "https://www.googleapis.com/auth/cloud-platform")
		if err != nil {
			t.Fatal(err)
		}
		destinations = append(destinations, destination{name: "vertex", vertex: &VertexConfig{
			Project: os.Getenv("GOOGLE_CLOUD_PROJECT"), Location: "us", TokenSource: tokens}})
	}
	for _, d := range destinations {
		for _, name := range listenModels {
			t.Run(d.name+"/"+name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				var mu sync.Mutex
				var received [][]byte
				client, err := New(Config{Vertex: d.vertex, Dial: func(ctx context.Context, url string,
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
					Model: name, Language: "en", Vocabulary: []string{"Dashi"},
					Format: listenFormat,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer session.Close()
				start := time.Now()
				sendErr := make(chan error, 1)
				go func() {
					const frame = 3200 // 100 ms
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
				partials, started := 0, 0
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
					case speech.ListenEventSpeechStarted:
						started++
					case speech.ListenEventFinal:
						if event.Utterance != len(finals) || event.Failed {
							t.Fatalf("final %+v after %d finals", event, len(finals))
						}
						t.Logf("%5.2fs final %d %q", time.Since(start).Seconds(), event.Utterance, event.Text)
						finals = append(finals, event.Text)
					case speech.ListenEventUsage:
						usage = event.Usage
						t.Logf("%5.2fs usage", time.Since(start).Seconds())
					}
				}
				if err := <-sendErr; err != nil {
					t.Fatal(err)
				}
				text := strings.Map(func(r rune) rune {
					if unicode.IsLetter(r) {
						return unicode.ToLower(r)
					}
					return -1
				}, strings.Join(finals, ""))
				t.Logf("%d partials, %d speech starts, finals %q, usage %+v provider %+v",
					partials, started, finals, usage, usage.ProviderTokens)
				if !strings.HasPrefix(text, "hello") || !strings.HasSuffix(text, "streamingworks") {
					t.Fatalf("finals %q miss the spoken words", finals)
				}
				if want := float64(len(pcm)) / listenBytesPerSecond; usage == nil || usage.AudioSeconds != want {
					t.Fatalf("usage %+v; want %v audio seconds", usage, want)
				}
				if d.vertex != nil && (usage.ProviderTokens == nil || usage.ProviderTokens.InputTokens == 0) {
					t.Fatalf("vertex reported no usage: %+v", usage.ProviderTokens)
				}
				if os.Getenv("DASHI_LIVE_RECORD") == "1" {
					var b bytes.Buffer
					mu.Lock()
					for _, m := range received {
						if err := json.Compact(&b, m); err != nil {
							t.Fatal(err)
						}
						b.WriteByte('\n')
					}
					mu.Unlock()
					file := "listen-" + name + ".jsonl"
					if d.vertex != nil {
						file = "listen-vertex-" + name + ".jsonl"
					}
					if err := os.WriteFile(filepath.Join("testdata", file),
						b.Bytes(), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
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
