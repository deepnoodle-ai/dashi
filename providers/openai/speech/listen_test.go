package speech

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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/realtime"
	"github.com/deepnoodle-ai/dashi/speech"
)

// fakeListenConn plays OpenAI's side of a realtime transcription session.
// respond answers each message the client writes with server messages.
type fakeListenConn struct {
	reads   chan []byte
	drops   chan error
	written chan map[string]any
	closed  chan struct{}
	once    sync.Once
	// gate, when set, holds every audio append until it is closed.
	gate    chan struct{}
	respond func(map[string]any) []string

	mu     sync.Mutex
	writes []map[string]any
}

const sessionUpdated = `{"type":"session.updated","event_id":"event_1","session":{"type":"transcription","object":"realtime.transcription_session","audio":{"input":{"format":{"type":"audio/pcm","rate":24000},"turn_detection":{"type":"server_vad"}}}}}`

func newFakeListenConn(respond func(map[string]any) []string) *fakeListenConn {
	return &fakeListenConn{
		reads:   make(chan []byte, 1024),
		drops:   make(chan error, 1),
		written: make(chan map[string]any, 1024),
		closed:  make(chan struct{}),
		respond: func(m map[string]any) []string {
			if m["type"] == "session.update" {
				return []string{sessionUpdated}
			}
			if respond == nil {
				return nil
			}
			return respond(m)
		},
	}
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
	if m["type"] == "input_audio_buffer.append" && c.gate != nil {
		select {
		case <-c.gate:
		case <-c.closed:
			return net.ErrClosed
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.mu.Lock()
	c.writes = append(c.writes, m)
	c.mu.Unlock()
	c.written <- m
	c.push(c.respond(m)...)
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

func (c *fakeListenConn) types() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var types []string
	for _, w := range c.writes {
		types = append(types, w["type"].(string))
	}
	return types
}

// waitWrite returns the next written message of type kind.
func (c *fakeListenConn) waitWrite(t *testing.T, kind string) map[string]any {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m := <-c.written:
			if m["type"] == kind {
				return m
			}
		case <-timeout:
			t.Fatalf("no %s written", kind)
		}
	}
}

func listenClient(t *testing.T, conn realtime.Connection) *Client {
	t.Helper()
	c, err := New(Config{APIKey: "test-key", Dial: func(_ context.Context,
		url string, header http.Header, _ *http.Client) (realtime.Connection, error) {
		if url != listenURL || header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("dialed %s with %q", url, header.Get("Authorization"))
		}
		return conn, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func listenInput(model string) speech.ListenInput {
	return speech.ListenInput{Model: model, Format: listenFormat}
}

func openListen(t *testing.T, conn *fakeListenConn) speech.ListenSession {
	t.Helper()
	session, err := listenClient(t, conn).Listen(t.Context(),
		listenInput("gpt-4o-mini-transcribe"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func receive(t *testing.T, s speech.ListenSession) speech.ListenEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	event, err := s.Receive(ctx)
	if err != nil {
		t.Fatalf("receive: %v", err)
	}
	return event
}

// receiveAll collects events until io.EOF.
func receiveAll(t *testing.T, s speech.ListenSession) []speech.ListenEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var events []speech.ListenEvent
	for {
		event, err := s.Receive(ctx)
		if err == io.EOF {
			return events
		}
		if err != nil {
			t.Fatalf("receive after %d events: %v", len(events), err)
		}
		events = append(events, event)
	}
}

func wantCategory(t *testing.T, err error, category speech.ErrorCategory) *speech.Error {
	t.Helper()
	var speechErr *speech.Error
	if !errors.As(err, &speechErr) || speechErr.Category != category {
		t.Fatalf("error %v; want category %s", err, category)
	}
	return speechErr
}

func committed(item, previous string) string {
	p := "null"
	if previous != "" {
		p = `"` + previous + `"`
	}
	return `{"type":"input_audio_buffer.committed","event_id":"e","previous_item_id":` +
		p + `,"item_id":"` + item + `"}`
}

func delta(item, text string) string {
	return `{"type":"conversation.item.input_audio_transcription.delta","event_id":"e","item_id":"` +
		item + `","content_index":0,"delta":"` + text + `"}`
}

func completed(item, text string) string {
	return `{"type":"conversation.item.input_audio_transcription.completed","event_id":"e","item_id":"` +
		item + `","content_index":0,"transcript":"` + text +
		`","usage":{"type":"tokens","total_tokens":10,"input_tokens":8,"input_token_details":{"text_tokens":2,"audio_tokens":6},"output_tokens":2}}`
}

const cleared = `{"type":"input_audio_buffer.cleared","event_id":"e"}`
const commitEmpty = `{"type":"error","event_id":"e","error":{"type":"invalid_request_error","code":"input_audio_buffer_commit_empty","message":"buffer too small","param":null,"event_id":"dashi_finish_commit"}}`

// Acceptance 1 with the messages the live probe recorded: the fake replays
// each model's session once Finish's clear is written.
func TestListenReplaysRecordedSessions(t *testing.T) {
	for _, name := range listenModels {
		t.Run(name, func(t *testing.T) {
			lines := readFixture(t, "listen-"+name+".jsonl")
			conn := newFakeListenConn(nil)
			// The recording starts with session.created and session.updated.
			conn.respond = func(m map[string]any) []string {
				switch m["type"] {
				case "session.update":
					return lines[:2]
				case "input_audio_buffer.clear":
					return lines[2:]
				}
				return nil
			}
			session, err := listenClient(t, conn).Listen(t.Context(), listenInput(name))
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			sent := 0
			for _, n := range []int{4800, 4800, 4800, 1000} {
				if err := session.Send(t.Context(), make([]byte, n)); err != nil {
					t.Fatal(err)
				}
				sent += n
			}
			if err := session.Finish(t.Context()); err != nil {
				t.Fatal(err)
			}
			events := receiveAll(t, session)
			var finals []string
			partial := map[int]string{}
			for _, e := range events {
				switch e.Kind {
				case speech.ListenEventPartial:
					if !strings.HasPrefix(e.Text, partial[e.Utterance]) || len(finals) > e.Utterance {
						t.Fatalf("partial %+v after %q and %d finals", e, partial[e.Utterance], len(finals))
					}
					partial[e.Utterance] = e.Text
				case speech.ListenEventFinal:
					if e.Utterance != len(finals) {
						t.Fatalf("final for utterance %d after %d finals", e.Utterance, len(finals))
					}
					finals = append(finals, e.Text)
				}
			}
			// Voice detection cuts the two phrases; without it the take is
			// one utterance.
			want := 2
			if !voiceDetection(name) {
				want = 1
			}
			if len(finals) != want || !strings.HasPrefix(finals[0], "Hello") ||
				!strings.HasSuffix(finals[want-1], "Streaming works.") {
				t.Fatalf("finals %q", finals)
			}
			usage := events[len(events)-2]
			done := events[len(events)-1]
			if usage.Kind != speech.ListenEventUsage || done.Kind != speech.ListenEventDone {
				t.Fatalf("last events %+v, %+v", usage, done)
			}
			// Acceptance 7.
			if usage.Usage.AudioSeconds != float64(sent)/48000 {
				t.Fatalf("audio seconds %v; want %v", usage.Usage.AudioSeconds, float64(sent)/48000)
			}
			// gpt-live-transcribe and gpt-transcribe report billed seconds.
			if !voiceDetection(name) {
				if usage.Usage.ProviderTokens != nil || usage.Usage.ProviderAudioSeconds == 0 {
					t.Fatalf("provider usage %+v", usage.Usage)
				}
			} else if p := usage.Usage.ProviderTokens; p == nil || p.InputTokens == 0 ||
				p.ModalityTokens["audio"].InputTokens == 0 {
				t.Fatalf("provider usage %+v", p)
			}
			if got := conn.types(); got[len(got)-2] != "input_audio_buffer.commit" ||
				got[len(got)-1] != "input_audio_buffer.clear" {
				t.Fatalf("writes end %q", got)
			}
		})
	}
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

func TestListenSessionUpdateWire(t *testing.T) {
	conn := newFakeListenConn(nil)
	session, err := listenClient(t, conn).Listen(t.Context(), speech.ListenInput{
		Model: "gpt-4o-transcribe", Language: "en", Prompt: "Dashi",
		Format: listenFormat,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	got, _ := json.Marshal(conn.waitWrite(t, "session.update"))
	want := `{"session":{"audio":{"input":{"format":{"rate":24000,"type":"audio/pcm"},"transcription":{"language":"en","model":"gpt-4o-transcribe","prompt":"Dashi"},"turn_detection":{"type":"server_vad"}}},"type":"transcription"},"type":"session.update"}`
	if string(got) != want {
		t.Fatalf("session.update\n got %s\nwant %s", got, want)
	}
	info := session.Info()
	if info.Provider != "openai" || info.Model != "gpt-4o-transcribe" ||
		info.Format != listenFormat || info.Origin.API != ListenAPI ||
		info.Origin.Scope != listenClient(t, conn).scope {
		t.Fatalf("info %+v", info)
	}
}

// Acceptance 2.
func TestListenOrdersFinals(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(committed("a", ""), committed("b", "a"), delta("b", "two"),
		completed("b", "two."), delta("b", "late"), delta("a", "one"),
		completed("a", "one."))
	var got []speech.ListenEvent
	for range 4 {
		got = append(got, receive(t, session))
	}
	want := []speech.ListenEvent{
		{Kind: speech.ListenEventPartial, Utterance: 1, Text: "two"},
		{Kind: speech.ListenEventPartial, Utterance: 0, Text: "one"},
		{Kind: speech.ListenEventFinal, Utterance: 0, Text: "one."},
		{Kind: speech.ListenEventFinal, Utterance: 1, Text: "two."},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d: %+v; want %+v", i, got[i], want[i])
		}
	}
}

func TestListenUnknownItemEndsSession(t *testing.T) {
	for name, messages := range map[string][]string{
		"completed":            {committed("a", ""), completed("x", "lost")},
		"4o delta":             {delta("x", "lost")},
		"live second open":     {delta("x", "one"), delta("y", "two")},
		"live open completed":  {delta("x", "one"), completed("x", "one")},
		"live other committed": {delta("x", "one"), committed("y", "")},
		"live completed":       {committed("a", ""), completed("x", "lost")},
		"previous":             {committed("b", "x")},
		"gap":                  {committed("a", ""), committed("b", "")},
	} {
		t.Run(name, func(t *testing.T) {
			conn := newFakeListenConn(nil)
			model := "gpt-4o-mini-transcribe"
			if strings.HasPrefix(name, "live ") {
				model = liveModel
			}
			session, err := listenClient(t, conn).Listen(t.Context(), listenInput(model))
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			conn.push(messages...)
			for err == nil {
				_, err = session.Receive(t.Context())
			}
			wantCategory(t, err, speech.ErrorProvider)
			sendErr := session.Send(t.Context(), make([]byte, 2))
			if sendErr != err {
				t.Fatalf("send returned %v; want %v", sendErr, err)
			}
		})
	}
}

func TestListenFailedFinal(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(committed("a", ""), `{"type":"conversation.item.input_audio_transcription.failed","item_id":"a","content_index":0,"error":{"type":"x","code":"y","message":"z"}}`)
	got := receive(t, session)
	if got != (speech.ListenEvent{Kind: speech.ListenEventFinal, Failed: true}) {
		t.Fatalf("event %+v", got)
	}
}

func TestListenSpeechEvents(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(`{"type":"input_audio_buffer.speech_started","audio_start_ms":0,"item_id":"a"}`,
		`{"type":"input_audio_buffer.speech_stopped","audio_end_ms":900,"item_id":"a"}`,
		committed("a", ""),
		`{"type":"input_audio_buffer.speech_started","audio_start_ms":1200,"item_id":"b"}`)
	for _, want := range []speech.ListenEvent{
		{Kind: speech.ListenEventSpeechStarted},
		{Kind: speech.ListenEventSpeechStopped},
		{Kind: speech.ListenEventSpeechStarted, Utterance: 1},
	} {
		if got := receive(t, session); got != want {
			t.Fatalf("event %+v; want %+v", got, want)
		}
	}
}

// Acceptance 3.
func TestListenRefusesBeforeDialing(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	dial := func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
		t.Error("dialed")
		return nil, errors.New("dialed")
	}
	keyed, err := New(Config{APIKey: "test-key", Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	keyless, err := New(Config{Dial: dial})
	if err != nil {
		t.Fatal(err)
	}
	valid := listenInput("gpt-4o-mini-transcribe")
	for _, tc := range []struct {
		name     string
		client   *Client
		edit     func(*speech.ListenInput)
		category speech.ErrorCategory
	}{
		{"unknown model", keyed, func(in *speech.ListenInput) { in.Model = "whisper-1" }, speech.ErrorUnsupported},
		{"no model", keyed, func(in *speech.ListenInput) { in.Model = "" }, speech.ErrorInvalidRequest},
		{"16 kHz", keyed, func(in *speech.ListenInput) { in.Format.SampleRateHz = 16000 }, speech.ErrorUnsupported},
		{"no format", keyed, func(in *speech.ListenInput) { in.Format = content.AudioFormat{} }, speech.ErrorInvalidRequest},
		{"long prompt", keyed, func(in *speech.ListenInput) { in.Prompt = strings.Repeat("x", 8193) }, speech.ErrorInvalidRequest},
		{"bad language", keyed, func(in *speech.ListenInput) { in.Language = "EN" }, speech.ErrorInvalidRequest},
		{"missing key", keyless, func(*speech.ListenInput) {}, speech.ErrorAuthentication},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := valid
			tc.edit(&in)
			_, err := tc.client.Listen(t.Context(), in)
			wantCategory(t, err, tc.category)
		})
	}
}

// Acceptance 4, as amended in review: audio written after a server cut, but
// before that cut's committed event is read, is still committed by Finish.
func TestListenFinishCommitsAudioAfterACut(t *testing.T) {
	conn := newFakeListenConn(func(m map[string]any) []string {
		switch m["type"] {
		case "input_audio_buffer.commit":
			return []string{committed("b", "a")}
		case "input_audio_buffer.clear":
			return []string{completed("b", "B."), cleared}
		}
		return nil
	})
	session := openListen(t, conn)
	if err := session.Send(t.Context(), make([]byte, 4800)); err != nil {
		t.Fatal(err)
	}
	conn.waitWrite(t, "input_audio_buffer.append")
	if err := session.Send(t.Context(), make([]byte, 4800)); err != nil {
		t.Fatal(err)
	}
	conn.waitWrite(t, "input_audio_buffer.append")
	// The server cut frame A; its committed event is read after B is written.
	conn.push(committed("a", ""), completed("a", "A."))
	if got := receive(t, session); got.Kind != speech.ListenEventFinal || got.Text != "A." {
		t.Fatalf("event %+v", got)
	}
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	events := receiveAll(t, session)
	if len(events) != 3 ||
		events[0] != (speech.ListenEvent{Kind: speech.ListenEventFinal, Utterance: 1, Text: "B."}) ||
		events[1].Kind != speech.ListenEventUsage || events[2].Kind != speech.ListenEventDone {
		t.Fatalf("events %+v", events)
	}
	if got := conn.types(); len(got) != 5 || got[3] != "input_audio_buffer.commit" ||
		got[4] != "input_audio_buffer.clear" {
		t.Fatalf("writes %q", got)
	}
}

func TestListenIgnoresCommitEmptyAfterFinish(t *testing.T) {
	// OpenAI answers the commit, then the clear, as in the recordings.
	conn := newFakeListenConn(func(m map[string]any) []string {
		switch m["type"] {
		case "input_audio_buffer.commit":
			return []string{commitEmpty}
		case "input_audio_buffer.clear":
			return []string{cleared}
		}
		return nil
	})
	session := openListen(t, conn)
	if err := session.Send(t.Context(), make([]byte, 480)); err != nil {
		t.Fatal(err)
	}
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	events := receiveAll(t, session)
	if len(events) != 2 || events[0].Kind != speech.ListenEventUsage ||
		events[0].Usage.ProviderTokens != nil {
		t.Fatalf("events %+v", events)
	}
	if got := conn.types(); got[len(got)-2] != "input_audio_buffer.commit" {
		t.Fatalf("writes %q", got)
	}
}

func TestListenCommitEmptyBeforeFinishEndsSession(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(commitEmpty)
	_, err := session.Receive(t.Context())
	if wantCategory(t, err, speech.ErrorProvider).Code != commitEmptyCode {
		t.Fatalf("error %v", err)
	}
}

func TestListenFinishWaitIsCapped(t *testing.T) {
	defer func(wait time.Duration) { listenFinishWait = wait }(listenFinishWait)
	listenFinishWait = 50 * time.Millisecond
	conn := newFakeListenConn(func(m map[string]any) []string {
		if m["type"] == "input_audio_buffer.clear" {
			return []string{committed("a", ""), cleared}
		}
		return nil
	})
	session := openListen(t, conn)
	if err := session.Send(t.Context(), make([]byte, 4800)); err != nil {
		t.Fatal(err)
	}
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err := session.Receive(t.Context())
	wantCategory(t, err, speech.ErrorProvider)
}

// gpt-transcribe's final waits for the whole take, so its finish wait grows
// with the audio sent. A final that comes after the wait still ends the
// session with the timeout error.
func TestListenTranscribeFinishWait(t *testing.T) {
	short := &listenSession{info: speech.ListenInfo{Model: transcribeModel}}
	long := &listenSession{info: speech.ListenInfo{Model: transcribeModel},
		sentBytes: 600 * listenBytesPerSecond}
	other := &listenSession{info: speech.ListenInfo{Model: liveModel},
		sentBytes: 600 * listenBytesPerSecond}
	if short.finishWait() != listenFinishWait || long.finishWait() != 150*time.Second ||
		other.finishWait() != listenFinishWait {
		t.Fatalf("waits %v, %v, %v", short.finishWait(), long.finishWait(), other.finishWait())
	}

	defer func(wait time.Duration) { listenFinishWait = wait }(listenFinishWait)
	listenFinishWait = 50 * time.Millisecond
	var conn *fakeListenConn
	conn = newFakeListenConn(func(m map[string]any) []string {
		if m["type"] == "input_audio_buffer.clear" {
			time.AfterFunc(200*time.Millisecond, func() {
				conn.reads <- []byte(completed("a", "late"))
			})
			return []string{committed("a", ""), cleared}
		}
		return nil
	})
	session, err := listenClient(t, conn).Listen(t.Context(), listenInput(transcribeModel))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.Send(t.Context(), make([]byte, 4800)); err != nil {
		t.Fatal(err)
	}
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err = session.Receive(t.Context())
	wantCategory(t, err, speech.ErrorProvider)
	if !strings.Contains(err.Error(), "not final") {
		t.Fatalf("error %v", err)
	}
}

// Acceptance 5.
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
}

func TestListenProviderErrorEvent(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	conn.push(`{"type":"error","error":{"type":"invalid_request_error","code":"rate_limit_exceeded","message":"secret detail"}}`)
	_, err := session.Receive(t.Context())
	speechErr := wantCategory(t, err, speech.ErrorRateLimited)
	if speechErr.Code != "rate_limit_exceeded" || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error %v", err)
	}
}

func TestListenCancelAndClose(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	conn := newFakeListenConn(nil)
	session, err := listenClient(t, conn).Listen(ctx, listenInput("gpt-4o-mini-transcribe"))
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
}

// Acceptance 6.
func TestListenSendQueue(t *testing.T) {
	conn := newFakeListenConn(nil)
	conn.gate = make(chan struct{})
	session := openListen(t, conn)
	for i := range listenQueueBytes / 4800 {
		if err := session.Send(t.Context(), make([]byte, 4800)); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	wantCategory(t, session.Send(ctx, make([]byte, 4800)), speech.ErrorCanceled)
	close(conn.gate)
	conn.waitWrite(t, "input_audio_buffer.append")
	if err := session.Send(t.Context(), make([]byte, 4800)); err != nil {
		t.Fatalf("send after the queue drained: %v", err)
	}

	conn = newFakeListenConn(nil)
	conn.gate = make(chan struct{})
	session = openListen(t, conn)
	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := session.Send(ctx, make([]byte, 50000)); err != nil {
		t.Fatalf("large frame into an empty queue: %v", err)
	}
	close(conn.gate)
	conn.waitWrite(t, "input_audio_buffer.append")
}

func TestListenRefusesBadFrames(t *testing.T) {
	conn := newFakeListenConn(nil)
	session := openListen(t, conn)
	for _, n := range []int{0, 3, speech.MaxListenFrameBytes + 2} {
		wantCategory(t, session.Send(t.Context(), make([]byte, n)), speech.ErrorInvalidRequest)
	}
	if err := session.Send(t.Context(), []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	audio, _ := base64.StdEncoding.DecodeString(
		conn.waitWrite(t, "input_audio_buffer.append")["audio"].(string))
	if string(audio) != "\x01\x02" {
		t.Fatalf("appended %v", audio)
	}
	if got := conn.types(); len(got) != 2 {
		t.Fatalf("writes %q", got)
	}
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantCategory(t, session.Send(t.Context(), []byte{1, 2}), speech.ErrorInvalidRequest)
}

func TestListenModelInfo(t *testing.T) {
	c := listenClient(t, newFakeListenConn(nil))
	for _, name := range listenModels {
		info, ok := c.ListenModelInfo(name)
		if !ok || info.Validate() != nil || info.Recognition.Streaming != "supported" ||
			info.Evidence.API != ListenAPI || info.Recognition.FrameFormats[0] != listenFormat ||
			info.Evidence.Endpoint != "https://api.openai.com/v1/realtime?intent=transcription" {
			t.Fatalf("%s: %+v", name, info)
		}
	}
	if _, ok := c.ListenModelInfo("whisper-1"); ok {
		t.Fatal("whisper-1 claims streaming")
	}
}

func TestListenSetupErrors(t *testing.T) {
	conn := newFakeListenConn(nil)
	conn.respond = func(map[string]any) []string {
		return []string{`{"type":"session.created"}`, `{"type":"error","error":{"code":"invalid_value"}}`}
	}
	_, err := listenClient(t, conn).Listen(t.Context(), listenInput("gpt-4o-mini-transcribe"))
	wantCategory(t, err, speech.ErrorProvider)

	_, err = (&Client{apiKey: "k", dial: func(context.Context, string, http.Header,
		*http.Client) (realtime.Connection, error) {
		return nil, realtime.Fail(realtime.ErrorAuthentication)
	}}).Listen(t.Context(), listenInput("gpt-4o-mini-transcribe"))
	wantCategory(t, err, speech.ErrorAuthentication)

	defer func(wait time.Duration) { listenSetupWait = wait }(listenSetupWait)
	listenSetupWait = 50 * time.Millisecond
	conn = newFakeListenConn(nil)
	conn.respond = func(map[string]any) []string { return nil }
	_, err = listenClient(t, conn).Listen(t.Context(), listenInput("gpt-4o-mini-transcribe"))
	wantCategory(t, err, speech.ErrorTransport)
}

func TestListenLiveSessionUpdateWire(t *testing.T) {
	conn := newFakeListenConn(nil)
	session, err := listenClient(t, conn).Listen(t.Context(), speech.ListenInput{
		Model: liveModel, Language: "fr", Prompt: "Dashi", Format: listenFormat,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	got, _ := json.Marshal(conn.waitWrite(t, "session.update"))
	want := `{"session":{"audio":{"input":{"format":{"rate":24000,"type":"audio/pcm"},"transcription":{"delay":"low","languages":["fr"],"model":"gpt-live-transcribe","prompt":"Dashi"},"turn_detection":null}},"type":"transcription"},"type":"session.update"}`
	if string(got) != want {
		t.Fatalf("session.update\n got %s\nwant %s", got, want)
	}
}

func TestListenTranscribeSessionUpdateWire(t *testing.T) {
	conn := newFakeListenConn(nil)
	session, err := listenClient(t, conn).Listen(t.Context(), speech.ListenInput{
		Model: transcribeModel, Language: "fr", Prompt: "Dashi", Format: listenFormat,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	got, _ := json.Marshal(conn.waitWrite(t, "session.update"))
	want := `{"session":{"audio":{"input":{"format":{"rate":24000,"type":"audio/pcm"},"transcription":{"languages":["fr"],"model":"gpt-transcribe","prompt":"Dashi"},"turn_detection":null}},"type":"transcription"},"type":"session.update"}`
	if string(got) != want {
		t.Fatalf("session.update\n got %s\nwant %s", got, want)
	}
}

func TestListenDelayConfig(t *testing.T) {
	conn := newFakeListenConn(nil)
	c, err := New(Config{APIKey: "test-key", ListenDelay: "minimal", Dial: func(context.Context,
		string, http.Header, *http.Client) (realtime.Connection, error) {
		return conn, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	session, err := c.Listen(t.Context(), listenInput(liveModel))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	m := conn.waitWrite(t, "session.update")
	input := m["session"].(map[string]any)["audio"].(map[string]any)["input"].(map[string]any)
	if d := input["transcription"].(map[string]any)["delay"]; d != "minimal" {
		t.Fatalf("delay %v", d)
	}
	if _, err := New(Config{ListenDelay: "fast"}); err == nil {
		t.Fatal("accepted an unknown delay")
	}
	// Other models keep the singular language field and no delay.
	conn = newFakeListenConn(nil)
	session, err = listenClient(t, conn).Listen(t.Context(), speech.ListenInput{
		Model: "gpt-4o-transcribe", Language: "fr", Format: listenFormat,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	got, _ := json.Marshal(conn.waitWrite(t, "session.update")["session"])
	if !strings.Contains(string(got), `"language":"fr"`) || strings.Contains(string(got), "delay") ||
		strings.Contains(string(got), "languages") {
		t.Fatalf("session %s", got)
	}
}

// The live model streams the whole take as one open item; Finish commits it.
func TestListenPartialsBeforeCommit(t *testing.T) {
	conn := newFakeListenConn(func(m map[string]any) []string {
		switch m["type"] {
		case "input_audio_buffer.commit":
			return []string{committed("live", "")}
		case "input_audio_buffer.clear":
			return []string{cleared, completed("live", "Hello Dashi.")}
		}
		return nil
	})
	session, err := listenClient(t, conn).Listen(t.Context(), listenInput(liveModel))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.Send(t.Context(), make([]byte, 4800)); err != nil {
		t.Fatal(err)
	}
	conn.push(delta("live", "Hello"), delta("live", " Dashi."))
	for _, want := range []string{"Hello", "Hello Dashi."} {
		if got := receive(t, session); got != (speech.ListenEvent{Kind: speech.ListenEventPartial, Text: want}) {
			t.Fatalf("event %+v; want partial %q", got, want)
		}
	}
	if err := session.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}
	events := receiveAll(t, session)
	if len(events) != 3 || events[0] != (speech.ListenEvent{Kind: speech.ListenEventFinal, Text: "Hello Dashi."}) ||
		events[2].Kind != speech.ListenEventDone {
		t.Fatalf("events %+v", events)
	}
}

// An open item after committed ones takes the next number.
func TestListenOpenItemAfterCommits(t *testing.T) {
	conn := newFakeListenConn(nil)
	session, err := listenClient(t, conn).Listen(t.Context(), listenInput(liveModel))
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	conn.push(committed("a", ""), completed("a", "One."), delta("b", "Two"), committed("b", "a"), completed("b", "Two."))
	for _, want := range []speech.ListenEvent{
		{Kind: speech.ListenEventFinal, Text: "One."},
		{Kind: speech.ListenEventPartial, Utterance: 1, Text: "Two"},
		{Kind: speech.ListenEventFinal, Utterance: 1, Text: "Two."},
	} {
		if got := receive(t, session); got != want {
			t.Fatalf("event %+v; want %+v", got, want)
		}
	}
}
