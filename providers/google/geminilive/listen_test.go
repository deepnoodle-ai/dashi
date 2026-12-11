package geminilive

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/realtime"
	"github.com/deepnoodle-ai/dashi/speech"
)

// fakeListenConn plays Gemini's side of a Live transcription session.
// respond answers each message the client writes with server messages.
type fakeListenConn struct {
	reads   chan []byte
	drops   chan error
	written chan map[string]any
	closed  chan struct{}
	once    sync.Once
	// gate, when set, holds every audio write until it is closed.
	gate    chan struct{}
	respond func(kind string, m map[string]any) []string

	mu     sync.Mutex
	writes []map[string]any
}

const setupComplete = `{"setupComplete":{}}`

func newFakeListenConn(respond func(kind string, m map[string]any) []string) *fakeListenConn {
	return &fakeListenConn{
		reads:   make(chan []byte, 1024),
		drops:   make(chan error, 1),
		written: make(chan map[string]any, 1024),
		closed:  make(chan struct{}),
		respond: func(kind string, m map[string]any) []string {
			if kind == "setup" {
				return []string{setupComplete}
			}
			if respond == nil {
				return nil
			}
			return respond(kind, m)
		},
	}
}

// kind names a client message: setup, audio or end.
func kind(m map[string]any) string {
	if _, ok := m["setup"]; ok {
		return "setup"
	}
	input, _ := m["realtimeInput"].(map[string]any)
	if _, ok := input["audio"]; ok {
		return "audio"
	}
	if input["audioStreamEnd"] == true {
		return "end"
	}
	return "other"
}

func (c *fakeListenConn) Read(ctx context.Context) ([]byte, error) {
	select {
	case b := <-c.reads:
		return b, nil
	case err := <-c.drops:
		return nil, err
	case <-c.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *fakeListenConn) Write(ctx context.Context, b []byte) error {
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	k := kind(m)
	if k == "audio" && c.gate != nil {
		select {
		case <-c.gate:
		case <-c.closed:
			return net.ErrClosed
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case <-c.closed:
		return net.ErrClosed
	default:
	}
	c.mu.Lock()
	c.writes = append(c.writes, m)
	c.mu.Unlock()
	c.written <- m
	c.push(c.respond(k, m)...)
	return nil
}

func (c *fakeListenConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *fakeListenConn) push(messages ...string) {
	for _, m := range messages {
		c.reads <- []byte(m)
	}
}

func (c *fakeListenConn) kinds() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var kinds []string
	for _, w := range c.writes {
		kinds = append(kinds, kind(w))
	}
	return kinds
}

// waitWrite returns the next written message of kind k.
func (c *fakeListenConn) waitWrite(t *testing.T, k string) map[string]any {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m := <-c.written:
			if kind(m) == k {
				return m
			}
		case <-timeout:
			t.Fatalf("no %s written", k)
		}
	}
}

func (c *fakeListenConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// fast marks fastTimings applied for the running test.
var fast bool

// fastTimings shortens the session's waits for a test. A test that tunes
// them further does so after fastTimings and before Listen, since the
// session reads them from its own goroutines.
func fastTimings(t *testing.T) {
	t.Helper()
	if fast {
		return
	}
	fast = true
	settle, finish, setup := listenSettle, listenFinishWait, listenSetupWait
	after, by, retry, tick := rotateAfter, rotateBy, rotateRetry, writerTick
	listenSettle, listenFinishWait, listenSetupWait = 20*time.Millisecond, 2*time.Second, 2*time.Second
	writerTick = 10 * time.Millisecond
	t.Cleanup(func() {
		fast = false
		listenSettle, listenFinishWait, listenSetupWait = settle, finish, setup
		rotateAfter, rotateBy, rotateRetry, writerTick = after, by, retry, tick
	})
}

// listenClient dials conns in turn on the Gemini API.
func listenClient(t *testing.T, conns ...*fakeListenConn) *Client {
	t.Helper()
	var mu sync.Mutex
	c, err := New(Config{APIKey: "test-key", Dial: func(_ context.Context,
		url string, header http.Header, _ *http.Client) (realtime.Connection, error) {
		if url != DefaultEndpoint || header.Get("x-goog-api-key") != "test-key" {
			t.Errorf("dialed %s with %q", url, header.Get("x-goog-api-key"))
		}
		mu.Lock()
		defer mu.Unlock()
		if len(conns) == 0 {
			return nil, realtime.Fail(realtime.ErrorTransport)
		}
		conn := conns[0]
		conns = conns[1:]
		return conn, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func listenInput(name string) speech.ListenInput {
	return speech.ListenInput{Model: name, Format: listenFormat}
}

func openListen(t *testing.T, conns ...*fakeListenConn) speech.ListenSession {
	t.Helper()
	fastTimings(t)
	session, err := listenClient(t, conns...).Listen(t.Context(), listenInput("gemini-transcribe-live-1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func receiveAll(t *testing.T, session speech.ListenSession) []speech.ListenEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var events []speech.ListenEvent
	for {
		event, err := session.Receive(ctx)
		if err == io.EOF {
			return events
		}
		if err != nil {
			t.Fatalf("receive after %+v: %v", events, err)
		}
		events = append(events, event)
	}
}

// receiveUntil returns the events up to and including the first of kind.
func receiveUntil(t *testing.T, session speech.ListenSession, k speech.ListenEventKind) []speech.ListenEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var events []speech.ListenEvent
	for {
		event, err := session.Receive(ctx)
		if err != nil {
			t.Fatalf("receive after %+v: %v", events, err)
		}
		events = append(events, event)
		if event.Kind == k {
			return events
		}
	}
}

func finals(events []speech.ListenEvent) []string {
	var texts []string
	for _, e := range events {
		if e.Kind == speech.ListenEventFinal {
			texts = append(texts, e.Text)
		}
	}
	return texts
}

func wantCategory(t *testing.T, err error, category speech.ErrorCategory) *speech.Error {
	t.Helper()
	var speechErr *speech.Error
	if !errors.As(err, &speechErr) || speechErr.Category != category {
		t.Fatalf("error %v; want category %s", err, category)
	}
	return speechErr
}

func readFixture(t *testing.T, name string) []string {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

func TestListenReplaysRecordedSessions(t *testing.T) {
	for _, file := range []string{
		"listen-gemini-transcribe-live-1.jsonl",
		"listen-gemini-3.5-transcribe-live.jsonl",
		"listen-vertex-gemini-transcribe-live-1.jsonl",
		"listen-vertex-gemini-3.5-transcribe-live.jsonl",
	} {
		t.Run(file, func(t *testing.T) {
			lines := readFixture(t, file)
			if lines[0] != setupComplete && !strings.HasPrefix(lines[0], `{"setupComplete":`) {
				t.Fatalf("recording starts %s", lines[0])
			}
			// Gemini sends the rest while the audio streams.
			audio := 0
			conn := newFakeListenConn(func(k string, _ map[string]any) []string {
				if k == "audio" {
					if audio++; audio == 1 {
						return lines[1:]
					}
				}
				return nil
			})
			session := openListen(t, conn)
			sent := 0
			for _, n := range []int{3200, 3200, 3200, 1000} {
				if err := session.Send(t.Context(), make([]byte, n)); err != nil {
					t.Fatal(err)
				}
				sent += n
			}
			if err := session.Finish(t.Context()); err != nil {
				t.Fatal(err)
			}
			events := receiveAll(t, session)
			var texts []string
			lastPartial := ""
			for _, e := range events {
				switch e.Kind {
				case speech.ListenEventPartial:
					if e.Utterance != len(texts) || e.Text == lastPartial || e.Text != strings.TrimSpace(e.Text) {
						t.Fatalf("partial %+v after %d finals and %q", e, len(texts), lastPartial)
					}
					lastPartial = e.Text
				case speech.ListenEventFinal:
					if e.Utterance != len(texts) || e.Failed {
						t.Fatalf("final %+v after %d finals", e, len(texts))
					}
					texts = append(texts, e.Text)
					lastPartial = ""
				}
			}
			if got := strings.Join(texts, " "); got != "Hello, Dashi. Streaming works." {
				t.Fatalf("finals %q", texts)
			}
			usage, done := events[len(events)-2], events[len(events)-1]
			if usage.Kind != speech.ListenEventUsage || done.Kind != speech.ListenEventDone {
				t.Fatalf("last events %+v, %+v", usage, done)
			}
			if usage.Usage.AudioSeconds != float64(sent)/32000 || usage.Usage.ProviderAudioSeconds != 0 {
				t.Fatalf("usage %+v", usage.Usage)
			}
			// Vertex reports tokens with each final; the Gemini API none.
			p := usage.Usage.ProviderTokens
			if strings.Contains(file, "vertex") {
				if p == nil || p.InputTokens != 86 || p.OutputTokens != 8 ||
					p.ModalityTokens["audio"].InputTokens != 86 {
					t.Fatalf("provider usage %+v", p)
				}
			} else if p != nil {
				t.Fatalf("provider usage %+v", p)
			}
			if got := conn.kinds(); got[len(got)-1] != "end" {
				t.Fatalf("writes end %q", got)
			}
		})
	}
}

func TestListenSetupWire(t *testing.T) {
	fastTimings(t)
	conn := newFakeListenConn(nil)
	session, err := listenClient(t, conn).Listen(t.Context(), speech.ListenInput{
		Model: "gemini-transcribe-live-1", Language: "en", Vocabulary: []string{"Dashi", "Kernel"},
		Format: listenFormat,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	setup := conn.waitWrite(t, "setup")["setup"].(map[string]any)
	got, _ := json.Marshal(setup)
	want := `{"generationConfig":{"responseModalities":["TEXT"]},"inputAudioTranscription":{"customVocabulary":["Dashi","Kernel"],"languageCodes":["en"]},"model":"models/gemini-transcribe-live-1"}`
	if string(got) != want {
		t.Fatalf("setup %s", got)
	}
	info := session.Info()
	if info.Provider != "google" || info.Model != "gemini-transcribe-live-1" || info.Format != listenFormat ||
		info.Origin.API != ListenAPI || len(info.Origin.Scope) != 64 {
		t.Fatalf("info %+v", info)
	}
	if strings.Contains(info.Origin.Scope, "test-key") {
		t.Fatal("scope reveals the key")
	}
	if err := session.Send(t.Context(), []byte{1, 2, 3, 4}); err != nil {
		t.Fatal(err)
	}
	audio := conn.waitWrite(t, "audio")["realtimeInput"].(map[string]any)["audio"].(map[string]any)
	pcm, _ := base64.StdEncoding.DecodeString(audio["data"].(string))
	if audio["mimeType"] != "audio/pcm;rate=16000" || string(pcm) != "\x01\x02\x03\x04" {
		t.Fatalf("audio %v", audio)
	}
	// No language and no vocabulary leave transcription empty.
	conn = newFakeListenConn(nil)
	session, err = listenClient(t, conn).Listen(t.Context(), listenInput("gemini-3.5-transcribe-live"))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	setup = conn.waitWrite(t, "setup")["setup"].(map[string]any)
	if got, _ := json.Marshal(setup["inputAudioTranscription"]); string(got) != `{}` {
		t.Fatalf("transcription %s", got)
	}
}

func TestListenVertex(t *testing.T) {
	fastTimings(t)
	// Listen maps a location to its multi-region the way the batch client
	// does, so one client serves Connect in a region and Listen.
	for location, region := range map[string]string{"us": "us", "eu": "eu", "us-central1": "us", "global": "us", "europe-west4": "eu"} {
		host := "aiplatform." + region + ".rep.googleapis.com"
		conn := newFakeListenConn(nil)
		var url string
		c, err := New(Config{Vertex: &VertexConfig{Project: "p1", Location: location, TokenSource: &countingTokens{}},
			Dial: func(_ context.Context, u string, h http.Header, _ *http.Client) (realtime.Connection, error) {
				url = u
				if h.Get("Authorization") != "Bearer secret-token-1" {
					t.Errorf("headers %v", h)
				}
				return conn, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		session, err := c.Listen(t.Context(), listenInput("gemini-transcribe-live-1"))
		if err != nil {
			t.Fatal(err)
		}
		session.Close()
		if want := "wss://" + host + "/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent"; url != want {
			t.Fatalf("url %s", url)
		}
		model := conn.waitWrite(t, "setup")["setup"].(map[string]any)["model"]
		if want := "projects/p1/locations/" + region + "/publishers/google/models/gemini-transcribe-live-1"; model != want {
			t.Fatalf("model %v", model)
		}
	}
}

func TestListenRefusesBeforeDialing(t *testing.T) {
	dialed := false
	dial := func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
		dialed = true
		return newFakeListenConn(nil), nil
	}
	c, err := New(Config{APIKey: "k", Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	many := make([]string, maxVocabularyTerms+1)
	for i := range many {
		many[i] = "term"
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx      context.Context
		in       speech.ListenInput
		category speech.ErrorCategory
	}{
		"canceled":     {canceled, listenInput("gemini-transcribe-live-1"), speech.ErrorCanceled},
		"no model":     {t.Context(), listenInput(""), speech.ErrorInvalidRequest},
		"other model":  {t.Context(), listenInput("gemini-4-live"), speech.ErrorUnsupported},
		"prompt":       {t.Context(), speech.ListenInput{Model: "gemini-transcribe-live-1", Prompt: "Dashi", Format: listenFormat}, speech.ErrorUnsupported},
		"no format":    {t.Context(), speech.ListenInput{Model: "gemini-transcribe-live-1"}, speech.ErrorInvalidRequest},
		"wrong rate":   {t.Context(), speech.ListenInput{Model: "gemini-transcribe-live-1", Format: withRate(24000)}, speech.ErrorUnsupported},
		"language":     {t.Context(), speech.ListenInput{Model: "gemini-transcribe-live-1", Language: "en-US", Format: listenFormat}, speech.ErrorInvalidRequest},
		"blank term":   {t.Context(), speech.ListenInput{Model: "gemini-transcribe-live-1", Vocabulary: []string{" "}, Format: listenFormat}, speech.ErrorInvalidRequest},
		"many terms":   {t.Context(), speech.ListenInput{Model: "gemini-transcribe-live-1", Vocabulary: many, Format: listenFormat}, speech.ErrorInvalidRequest},
		"invalid utf8": {t.Context(), speech.ListenInput{Model: "gemini-transcribe-live-1", Vocabulary: []string{"\xff"}, Format: listenFormat}, speech.ErrorInvalidRequest},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.Listen(tc.ctx, tc.in)
			wantCategory(t, err, tc.category)
		})
	}
	if dialed {
		t.Fatal("dialed for refused input")
	}
	vertex, err := New(Config{Vertex: &VertexConfig{Project: "p", Location: "asia-northeast1", TokenSource: &countingTokens{}}, Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	_, err = vertex.Listen(t.Context(), listenInput("gemini-transcribe-live-1"))
	wantCategory(t, err, speech.ErrorUnsupported)
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	keyless, err := New(Config{Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	_, err = keyless.Listen(t.Context(), listenInput("gemini-transcribe-live-1"))
	wantCategory(t, err, speech.ErrorAuthentication)
	if !errors.Is(err, llm.ErrNoAPIKey) || !strings.Contains(err.Error(), "GEMINI_API_KEY") {
		t.Fatalf("missing-key error does not name the key: %v", err)
	}
	if dialed {
		t.Fatal("dialed for refused input")
	}
}

func withRate(rate int) content.AudioFormat {
	f := listenFormat
	f.SampleRateHz = rate
	return f
}

func TestListenSetupErrors(t *testing.T) {
	fastTimings(t)
	refused := newFakeListenConn(nil)
	refused.respond = func(string, map[string]any) []string { return nil }
	refused.drops <- websocket.CloseError{Code: websocket.StatusInvalidFramePayloadData,
		Reason: `Invalid JSON payload received. Unknown name "x"`}
	_, err := listenClient(t, refused).Listen(t.Context(), listenInput("gemini-transcribe-live-1"))
	speechErr := wantCategory(t, err, speech.ErrorProvider)
	if speechErr.Code != "close_1007" || !strings.Contains(err.Error(), "Unknown name") || !refused.isClosed() {
		t.Fatalf("error %v code %q", err, speechErr.Code)
	}

	quota := newFakeListenConn(nil)
	quota.respond = func(string, map[string]any) []string { return nil }
	quota.drops <- websocket.CloseError{Code: 1011, Reason: "You exceeded your current quota"}
	_, err = listenClient(t, quota).Listen(t.Context(), listenInput("gemini-transcribe-live-1"))
	wantCategory(t, err, speech.ErrorRateLimited)

	chatty := newFakeListenConn(nil)
	chatty.respond = func(string, map[string]any) []string {
		return slices.Repeat([]string{`{"serverContent":{}}`}, maxListenSetupMessages)
	}
	_, err = listenClient(t, chatty).Listen(t.Context(), listenInput("gemini-transcribe-live-1"))
	wantCategory(t, err, speech.ErrorProtocol)

	silent := newFakeListenConn(nil)
	silent.respond = func(string, map[string]any) []string { return nil }
	listenSetupWait = 20 * time.Millisecond // No session runs now.
	_, err = listenClient(t, silent).Listen(t.Context(), listenInput("gemini-transcribe-live-1"))
	wantCategory(t, err, speech.ErrorTransport)

	_, err = listenClient(t).Listen(t.Context(), listenInput("gemini-transcribe-live-1"))
	wantCategory(t, err, speech.ErrorTransport)
}

func TestListenSpeechEventsAndPartials(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.2s"}}`,
		`{"serverContent":{"interimInputTranscription":{"text":"Herr"}}}`,
		`{"serverContent":{"interimInputTranscription":{"text":"Hello"}}}`,
		`{"serverContent":{"interimInputTranscription":{"text":"Hello "}}}`,
		`{"serverContent":{"interimInputTranscription":{"text":""}}}`,
		`{"serverContent":{"inputTranscription":{"text":" Hello Dashi.","languageCode":"en"}}}`,
		`{"serverContent":{"generationComplete":true}}`,
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"2s"}}`,
		// Noise: an activity with an empty final is no utterance.
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"3s"}}`,
		`{"serverContent":{"inputTranscription":{"text":""}}}`,
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"3.5s"}}`,
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"4s"}}`,
		`{"serverContent":{"interimInputTranscription":{"text":"Streaming"}}}`,
		`{"serverContent":{"inputTranscription":{"text":"Streaming works."}}}`,
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"5s"}}`,
	)
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	type step struct {
		kind      speech.ListenEventKind
		utterance int
		text      string
	}
	want := []step{
		{speech.ListenEventSpeechStarted, 0, ""},
		{speech.ListenEventPartial, 0, "Herr"},
		{speech.ListenEventPartial, 0, "Hello"},
		{speech.ListenEventFinal, 0, "Hello Dashi."},
		// The stop follows the final yet names the utterance it ended.
		{speech.ListenEventSpeechStopped, 0, ""},
		{speech.ListenEventSpeechStarted, 1, ""},
		{speech.ListenEventSpeechStopped, 1, ""},
		{speech.ListenEventSpeechStarted, 1, ""},
		{speech.ListenEventPartial, 1, "Streaming"},
		{speech.ListenEventFinal, 1, "Streaming works."},
		{speech.ListenEventSpeechStopped, 1, ""},
		{speech.ListenEventUsage, 0, ""},
		{speech.ListenEventDone, 0, ""},
	}
	events := receiveAll(t, session)
	var got []step
	for _, e := range events {
		got = append(got, step{e.Kind, e.Utterance, e.Text})
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events\n%+v\nwant\n%+v", got, want)
	}
	if _, err := session.Receive(t.Context()); err != io.EOF {
		t.Fatalf("receive after done: %v", err)
	}
}

func TestListenFinishWaitsForOpenUtterance(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START"}}`)
	if err := session.Send(t.Context(), make([]byte, 3200)); err != nil {
		t.Fatal(err)
	}
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	conn.waitWrite(t, "end")
	go func() {
		// Well past listenSettle: an open activity holds the session.
		time.Sleep(100 * time.Millisecond)
		conn.push(`{"serverContent":{"inputTranscription":{"text":"Late."}}}`,
			`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END"}}`)
	}()
	events := receiveAll(t, session)
	if got := finals(events); !slices.Equal(got, []string{"Late."}) {
		t.Fatalf("events %+v", events)
	}
	if !conn.isClosed() {
		t.Fatal("connection open after done")
	}
}

func TestListenFinishGivesUpWithFailedFinal(t *testing.T) {
	fastTimings(t)
	listenFinishWait = 50 * time.Millisecond
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START"}}`,
		`{"serverContent":{"interimInputTranscription":{"text":"Never"}}}`)
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	events := receiveAll(t, session)
	var final speech.ListenEvent
	for _, e := range events {
		if e.Kind == speech.ListenEventFinal {
			final = e
		}
	}
	// The failed final keeps the partial the user already saw.
	if !final.Failed || final.Utterance != 0 || final.Text != "Never" ||
		events[len(events)-1].Kind != speech.ListenEventDone {
		t.Fatalf("events %+v", events)
	}
}

func TestListenFinishStopsSpeechWithoutText(t *testing.T) {
	fastTimings(t)
	listenFinishWait = 50 * time.Millisecond
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START"}}`)
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	var kinds []speech.ListenEventKind
	for _, e := range receiveAll(t, session) {
		kinds = append(kinds, e.Kind)
	}
	want := []speech.ListenEventKind{speech.ListenEventSpeechStarted,
		speech.ListenEventSpeechStopped, speech.ListenEventUsage, speech.ListenEventDone}
	if !slices.Equal(kinds, want) {
		t.Fatalf("events %v, want %v", kinds, want)
	}
}

func TestListenDroppedConnection(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.drops <- io.ErrUnexpectedEOF
	_, err := session.Receive(t.Context())
	wantCategory(t, err, speech.ErrorTransport)
	if sendErr := session.Send(t.Context(), make([]byte, 2)); sendErr != err {
		t.Fatalf("send returned %v; want %v", sendErr, err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	conn = newFakeListenConn(nil)
	session = openListen(t, conn)
	conn.drops <- websocket.CloseError{Code: 1011, Reason: "Internal error encountered."}
	_, err = session.Receive(t.Context())
	speechErr := wantCategory(t, err, speech.ErrorProvider)
	if speechErr.Code != "close_1011" || !strings.Contains(err.Error(), "Internal error") {
		t.Fatalf("error %v", err)
	}
	if strings.Contains(err.Error(), "test-key") {
		t.Fatal("error reveals the key")
	}
}

func TestListenCancelAndClose(t *testing.T) {
	fastTimings(t)
	ctx, cancel := context.WithCancel(t.Context())
	conn := newFakeListenConn(nil)
	session, err := listenClient(t, conn).Listen(ctx, listenInput("gemini-transcribe-live-1"))
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	_, err = session.Receive(t.Context())
	wantCategory(t, err, speech.ErrorCanceled)
	select {
	case <-conn.closed:
	case <-time.After(time.Second):
		t.Fatal("connection still open after cancel")
	}

	conn = newFakeListenConn(nil)
	session = openListen(t, conn)
	session.Close()
	_, err = session.Receive(t.Context())
	wantCategory(t, err, speech.ErrorCanceled)
	wantCategory(t, session.Finish(t.Context()), speech.ErrorCanceled)
}

func TestListenSendQueue(t *testing.T) {
	conn := newFakeListenConn(nil)
	conn.gate = make(chan struct{})
	session := openListen(t, conn)
	for i := range listenQueueBytes / 3200 {
		if err := session.Send(t.Context(), make([]byte, 3200)); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	wantCategory(t, session.Send(ctx, make([]byte, 3200)), speech.ErrorCanceled)
	close(conn.gate)
	conn.waitWrite(t, "audio")
	if err := session.Send(t.Context(), make([]byte, 3200)); err != nil {
		t.Fatalf("send after the queue drained: %v", err)
	}
}

func TestListenRefusesBadFrames(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	for _, n := range []int{0, 3, speech.MaxListenFrameBytes + 2} {
		wantCategory(t, session.Send(t.Context(), make([]byte, n)), speech.ErrorInvalidRequest)
	}
	if err := session.Send(t.Context(), make([]byte, speech.MaxListenFrameBytes)); err != nil {
		t.Fatal(err)
	}
	conn.waitWrite(t, "audio")
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantCategory(t, session.Send(t.Context(), []byte{1, 2}), speech.ErrorInvalidRequest)
	events := receiveAll(t, session)
	if u := events[0].Usage; u == nil || u.AudioSeconds != float64(speech.MaxListenFrameBytes)/32000 {
		t.Fatalf("events %+v", events)
	}
}

func TestListenUnreadableUsageReportsNone(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(
		`{"serverContent":{"inputTranscription":{"text":"One."}},"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":4}}`,
		`{"serverContent":{"inputTranscription":{"text":"Two."}},"usageMetadata":{"promptTokenCount":-1,"candidatesTokenCount":4}}`,
	)
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	events := receiveAll(t, session)
	if got := finals(events); !slices.Equal(got, []string{"One.", "Two."}) {
		t.Fatalf("finals %q", got)
	}
	if u := events[len(events)-2].Usage; u == nil || u.ProviderTokens != nil {
		t.Fatalf("usage %+v", u)
	}
}

func TestListenProtocolErrors(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(`not json`)
	_, err := session.Receive(t.Context())
	wantCategory(t, err, speech.ErrorProtocol)

	conn = newFakeListenConn(nil)
	session = openListen(t, conn)
	long, _ := json.Marshal(strings.Repeat("a", maxListenTextBytes+1))
	conn.push(`{"serverContent":{"interimInputTranscription":{"text":` + string(long) + `}}}`)
	_, err = session.Receive(t.Context())
	wantCategory(t, err, speech.ErrorProtocol)
}

// The connection nears Gemini's limit, so the session opens a second one
// and moves the audio to it at the next pause. The first connection's
// last final comes before anything from the second.
func TestListenRotatesAtPause(t *testing.T) {
	first := newFakeListenConn(nil)
	second := newFakeListenConn(nil)
	fastTimings(t)
	rotateAfter, rotateBy = 0, time.Hour
	session := openListen(t, first, second)
	// The first connection is in speech, so the audio stays with it.
	first.push(`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START"}}`,
		`{"serverContent":{"interimInputTranscription":{"text":"One"}}}`)
	receiveUntil(t, session, speech.ListenEventPartial)
	second.waitWrite(t, "setup")
	if err := session.Send(t.Context(), []byte{1, 0}); err != nil {
		t.Fatal(err)
	}
	first.waitWrite(t, "audio")
	// The pause.
	first.push(`{"serverContent":{"inputTranscription":{"text":"One."}}}`,
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END"}}`)
	receiveUntil(t, session, speech.ListenEventSpeechStopped)
	first.waitWrite(t, "end")
	// The second connection answers before the first has settled; its
	// events wait.
	second.push(`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START"}}`,
		`{"serverContent":{"inputTranscription":{"text":"Two."}}}`,
		`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END"}}`)
	if err := session.Send(t.Context(), []byte{2, 0}); err != nil {
		t.Fatal(err)
	}
	second.waitWrite(t, "audio")
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	events := receiveAll(t, session)
	want := []speech.ListenEventKind{speech.ListenEventSpeechStarted, speech.ListenEventFinal,
		speech.ListenEventSpeechStopped, speech.ListenEventUsage, speech.ListenEventDone}
	var kinds []speech.ListenEventKind
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	if !slices.Equal(kinds, want) || events[1].Utterance != 1 || events[1].Text != "Two." {
		t.Fatalf("events %+v", events)
	}
	if events[3].Usage.AudioSeconds != 4.0/32000 {
		t.Fatalf("usage %+v", events[3].Usage)
	}
	if !first.isClosed() || !second.isClosed() {
		t.Fatal("connection open after done")
	}
	if got := first.kinds(); !slices.Equal(got, []string{"setup", "audio", "end"}) {
		t.Fatalf("first connection writes %q", got)
	}
	if got := second.kinds(); !slices.Equal(got, []string{"setup", "audio", "end"}) {
		t.Fatalf("second connection writes %q", got)
	}
}

// A goAway moves the audio even mid-utterance once its time is nearly up;
// the stream end makes Gemini settle the cut utterance.
func TestListenRotatesOnGoAway(t *testing.T) {
	first := newFakeListenConn(func(k string, _ map[string]any) []string {
		if k == "end" {
			return []string{`{"serverContent":{"inputTranscription":{"text":"Cut here."}}}`,
				`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_END"}}`}
		}
		return nil
	})
	second := newFakeListenConn(nil)
	session := openListen(t, first, second)
	first.push(`{"serverContent":{},"voiceActivity":{"type":"ACTIVITY_START"}}`,
		`{"goAway":{"timeLeft":"1s"}}`,
		`{"serverContent":{"interimInputTranscription":{"text":"Cut"}}}`)
	receiveUntil(t, session, speech.ListenEventPartial)
	second.waitWrite(t, "setup")
	first.waitWrite(t, "end")
	if err := session.Send(t.Context(), []byte{1, 0}); err != nil {
		t.Fatal(err)
	}
	second.waitWrite(t, "audio")
	second.push(`{"serverContent":{"inputTranscription":{"text":"After."}}}`)
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := finals(receiveAll(t, session)); !slices.Equal(got, []string{"Cut here.", "After."}) {
		t.Fatalf("finals %q", got)
	}
}

// When the next connection cannot open, the session keeps the current one
// and says why it ended once Gemini closes it.
func TestListenRotationFailure(t *testing.T) {
	fastTimings(t)
	rotateAfter = 0
	rotateRetry = time.Hour
	first := newFakeListenConn(nil)
	session := openListen(t, first)
	time.Sleep(50 * time.Millisecond)
	if err := session.Send(t.Context(), []byte{1, 0}); err != nil {
		t.Fatal(err)
	}
	first.waitWrite(t, "audio")
	first.drops <- websocket.CloseError{Code: 1000}
	_, err := session.Receive(t.Context())
	wantCategory(t, err, speech.ErrorTransport)
	if !strings.Contains(err.Error(), "10 minute") {
		t.Fatalf("error %v", err)
	}
}

func TestListenModelInfo(t *testing.T) {
	c, err := New(Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range listenModels {
		info, ok := c.ListenModelInfo(name)
		if !ok || info.Recognition.FrameFormats[0] != listenFormat || info.Evidence.Validate() != nil {
			t.Fatalf("%s: %+v", name, info)
		}
	}
	if _, ok := c.ListenModelInfo("gemini-4-live"); ok {
		t.Fatal("conversation model listed")
	}
}

func TestListenSettleConfig(t *testing.T) {
	if _, err := New(Config{APIKey: "k", ListenSettle: -time.Millisecond}); err == nil {
		t.Fatal("expected error for negative ListenSettle")
	}
	c, err := New(Config{APIKey: "k", ListenSettle: 150 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if c.listenSettle != 150*time.Millisecond {
		t.Fatalf("listenSettle = %v, want 150ms", c.listenSettle)
	}
}
