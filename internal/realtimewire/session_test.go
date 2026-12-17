package realtimewire

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/deepnoodle-ai/dashi/realtime"
	"github.com/deepnoodle-ai/dashi/tool"
)

type fakeConn struct {
	mu     sync.Mutex
	reads  chan []byte
	writes [][]byte
	done   chan struct{}
	once   sync.Once
}

func fake(messages ...string) *fakeConn {
	f := &fakeConn{reads: make(chan []byte, 32), done: make(chan struct{})}
	for _, m := range messages {
		f.reads <- []byte(m)
	}
	return f
}
func (f *fakeConn) Read(ctx context.Context) ([]byte, error) {
	select {
	case b := <-f.reads:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.done:
		return nil, io.EOF
	}
}
func (f *fakeConn) Write(ctx context.Context, b []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, append([]byte{}, b...))
	return ctx.Err()
}
func (f *fakeConn) Close() error { f.once.Do(func() { close(f.done) }); return nil }
func connect(t *testing.T, google bool, f *fakeConn) (realtime.Session, context.CancelFunc) {
	t.Helper()
	c, e := New(Config{APIKey: "fake", Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) { return f, nil }}, google)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s, e := c.Connect(ctx, realtime.Config{Tools: []tool.Definition{{Name: "ask_agent", Schema: json.RawMessage(`{"type":"object"}`)}}})
	if e != nil {
		t.Fatal(e)
	}
	return s, cancel
}
func next(t *testing.T, s realtime.Session, kind realtime.EventKind) realtime.Event {
	t.Helper()
	e, err := s.Receive(context.Background())
	if err != nil || e.Kind != kind {
		t.Fatalf("event %v error %v wanted %v", e.Kind, err, kind)
	}
	return e
}
func TestGrokToolLifecycleAndTranscripts(t *testing.T) {
	f := fake(`{"type":"session.updated","session":{"id":"s"}}`, `{"type":"response.function_call_arguments.done","call_id":"c","name":"ask_agent","arguments":"{}"}`, `{"type":"conversation.item.input_audio_transcription.updated","item_id":"i","transcript":"hello"}`, `{"type":"conversation.item.input_audio_transcription.completed","item_id":"i","transcript":"hello there"}`)
	s, _ := connect(t, false, f)
	if !s.Info().NeedsResponseAfterTools {
		t.Fatal("missing explicit response")
	}
	next(t, s, realtime.EventToolCall)
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err == nil {
		t.Fatal("respond allowed with pending call")
	}
	result := realtime.Command{Kind: realtime.CommandToolResult, ToolResult: &realtime.ToolResult{CallID: "c", Name: "ask_agent", Output: json.RawMessage(`{"accepted":true}`)}}
	if err := s.Send(context.Background(), result); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(context.Background(), result); err == nil {
		t.Fatal("duplicate accepted")
	}
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err != nil {
		t.Fatal(err)
	}
	e := next(t, s, realtime.EventTranscript)
	if e.Transcript.Mode != realtime.TranscriptModeReplace {
		t.Fatal("cumulative transcript appended")
	}
	e = next(t, s, realtime.EventTranscript)
	if !e.Transcript.Final {
		t.Fatal("missing final")
	}
}
func TestGeminiInterruptionFencesUntilCompletion(t *testing.T) {
	f := fake(`{"setupComplete":{}}`, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AAA=","mimeType":"audio/pcm;rate=24000","mimeType":"audio/pcm;rate=24000"}}]}}}`, `{"serverContent":{"interrupted":true}}`, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AAA=","mimeType":"audio/pcm;rate=24000"}}]}}}`, `{"serverContent":{"turnComplete":true}}`, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AAA=","mimeType":"audio/pcm;rate=24000"}}]}}}`)
	s, _ := connect(t, true, f)
	a := next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventAudio)
	next(t, s, realtime.EventInterrupted)
	next(t, s, realtime.EventResponseCompleted)
	b := next(t, s, realtime.EventResponseStarted)
	if a.ResponseID == b.ResponseID {
		t.Fatal("response identity reused")
	}
	next(t, s, realtime.EventAudio)
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandInterrupt}); err == nil {
		t.Fatal("unsupported cancellation succeeded")
	}
}
func TestCancellationUnblocksReceive(t *testing.T) {
	s, cancel := connect(t, false, fake(`{"type":"session.updated"}`))
	cancel()
	_, err := s.Receive(context.Background())
	if err == nil {
		t.Fatal("receive survived close")
	}
}
func TestMalformedPayloadSanitized(t *testing.T) {
	s, _ := connect(t, false, fake(`{"type":"session.updated"}`, `secret broken payload`))
	_, err := s.Receive(context.Background())
	var e *realtime.Error
	if !errors.As(err, &e) || e.Category != realtime.ErrorProtocol || strings.Contains(err.Error(), "secret") || e.Cause == nil {
		t.Fatalf("unsafe error %v", err)
	}
}
func TestCanceledToolCannotBeAnswered(t *testing.T) {
	s, _ := connect(t, true, fake(`{"setupComplete":{}}`, `{"toolCall":{"functionCalls":[{"id":"c","name":"ask_agent","args":{}}]}}`, `{"toolCallCancellation":{"ids":["c"]}}`))
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventToolCall)
	next(t, s, realtime.EventToolCanceled)
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandToolResult, ToolResult: &realtime.ToolResult{CallID: "c", Name: "ask_agent", Output: json.RawMessage(`{}`)}}); err == nil {
		t.Fatal("canceled call answered")
	}
}

type blockedWrite struct {
	*fakeConn
	started chan struct{}
}

func (f *blockedWrite) Write(ctx context.Context, b []byte) error {
	close(f.started)
	select {
	case <-f.done:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}
func TestCloseUnblocksWriter(t *testing.T) {
	f := &blockedWrite{fakeConn: fake(), started: make(chan struct{})}
	s := NewSession(context.Background(), f, realtime.SessionInfo{Provider: "grok"})
	done := make(chan error, 1)
	go func() { done <- s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}) }()
	<-f.started
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("blocked writer succeeded")
	}
}
func TestCustomDestinationDoesNotAcquireEnvironmentKey(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "secret")
	t.Setenv("GOOGLE_API_KEY", "another")
	t.Setenv("XAI_API_KEY", "secret")
	for _, google := range []bool{true, false} {
		f := fake(`{"setupComplete":{},"type":"session.updated"}`)
		var auth string
		c, err := New(Config{Endpoint: "wss://example.test/voice", Dial: func(_ context.Context, _ string, h http.Header, _ *http.Client) (realtime.Connection, error) {
			auth = h.Get("Authorization") + h.Get("x-goog-api-key")
			return f, nil
		}}, google)
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.Connect(context.Background(), realtime.Config{})
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		if auth != "" && auth != "Bearer " {
			t.Fatal("environment credential acquired")
		}
	}
}
func TestSetupAcknowledgmentAndAudioWire(t *testing.T) {
	f := fake(`{"type":"conversation.created"}`, `{"type":"session.updated"}`)
	s, _ := connect(t, false, f)
	frame := &realtime.AudioFrame{Data: []byte{1, 2}, Format: s.Info().InputFormat}
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandAudio, Audio: frame}); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(f.writes[1], &m); err != nil {
		t.Fatal(err)
	}
	if str(m, "type") != "input_audio_buffer.append" || str(m, "audio") != "AQI=" {
		t.Fatal("wrong audio wire")
	}
	frame.Data = make([]byte, realtime.MaxAudioBytes+2)
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandAudio, Audio: frame}); err == nil {
		t.Fatal("unbounded input")
	}
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandInterrupt, Playback: &realtime.PlaybackPosition{ItemID: "x"}}); err == nil {
		t.Fatal("unqualified truncation accepted")
	}
}
func TestGeminiActivityTranscriptAndWrongMedia(t *testing.T) {
	f := fake(`{"setupComplete":{}}`, `{"voiceActivity":{"type":"ACTIVITY_START"}}`, `{"serverContent":{"interimInputTranscription":{"text":"hell"}}}`, `{"serverContent":{"inputTranscription":{"text":"hello","finished":true}}}`, `{"voiceActivity":{"type":"ACTIVITY_START"}}`, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AAA=","mimeType":"image/png"}}]}}}`)
	s, _ := connect(t, true, f)
	a := next(t, s, realtime.EventSpeechStarted)
	next(t, s, realtime.EventTranscript)
	e := next(t, s, realtime.EventTranscript)
	if !e.Transcript.Final || e.Transcript.Text != "hello" || e.ItemID != a.ItemID {
		t.Fatal("transcription correlation")
	}
	b := next(t, s, realtime.EventSpeechStarted)
	if a.ItemID == b.ItemID {
		t.Fatal("utterance ID reused")
	}
	_, err := s.Receive(context.Background())
	if err == nil {
		t.Fatal("image treated as audio")
	}
}
func TestNegotiatedFormatMismatchFailsConnect(t *testing.T) {
	f := fake(`{"type":"session.updated","session":{"audio":{"output":{"format":{"type":"audio/pcm","rate":48000}}}}}`)
	c, _ := New(Config{APIKey: "fake", Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) { return f, nil }}, false)
	if _, err := c.Connect(context.Background(), realtime.Config{}); err == nil {
		t.Fatal("mismatched negotiated output accepted")
	}
}
func TestOtherProviderDefaultDoesNotAcquireCredential(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "secret")
	t.Setenv("XAI_API_KEY", "secret")
	for _, google := range []bool{true, false} {
		c, err := New(Config{Endpoint: defaultEndpoint(!google)}, google)
		if err != nil {
			t.Fatal(err)
		}
		if c.config.APIKey != "" {
			t.Fatal("credential crossed provider destination")
		}
	}
}
func TestSetupCanceledClosesConnection(t *testing.T) {
	f := fake()
	c, _ := New(Config{APIKey: "fake", Dial: func(ctx context.Context, _ string, _ http.Header, _ *http.Client) (realtime.Connection, error) {
		return f, nil
	}}, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Connect(ctx, realtime.Config{}); err == nil {
		t.Fatal("canceled connect succeeded")
	}
}
func TestConcurrentAudioWritesAndUsage(t *testing.T) {
	f := fake(`{"type":"session.updated"}`, `{"type":"response.created","response":{"id":"r"}}`, `{"type":"response.output_audio.delta","response_id":"r","item_id":"i","delta":"AQI="}`, `{"type":"response.done","response":{"id":"r","usage":{"input_tokens":12,"output_tokens":8}}}`)
	s, _ := connect(t, false, f)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandAudio, Audio: &realtime.AudioFrame{Data: []byte{1, 2}, Format: s.Info().InputFormat}})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(f.writes) != 9 {
		t.Fatal("lost write")
	}
	next(t, s, realtime.EventResponseStarted)
	e := next(t, s, realtime.EventAudio)
	if e.ResponseID != "r" || e.ItemID != "i" || len(e.Audio.Data) != 2 {
		t.Fatal("audio identity lost")
	}
	u := next(t, s, realtime.EventUsage)
	if u.Usage.InputTokens != 12 || !u.Usage.InputModalityTokenDetailsIncomplete {
		t.Fatal("usage facts fabricated")
	}
	next(t, s, realtime.EventResponseCompleted)
}
func TestGeminiTranscriptBeforeAudioHasStableIdentityAndFinality(t *testing.T) {
	s, _ := connect(t, true, fake(`{"setupComplete":{}}`, `{"serverContent":{"outputTranscription":{"text":"one"}}}`, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AAA=","mimeType":"audio/pcm;rate=24000"}}]}}}`, `{"serverContent":{"generationComplete":true}}`, `{"serverContent":{"turnComplete":true}}`, `{"serverContent":{"outputTranscription":{"text":"two"}}}`, `{"serverContent":{"turnComplete":true}}`))
	a := next(t, s, realtime.EventResponseStarted)
	first := next(t, s, realtime.EventTranscript)
	audio := next(t, s, realtime.EventAudio)
	final := next(t, s, realtime.EventTranscript)
	if a.ResponseID == "" || first.ResponseID != a.ResponseID || audio.ResponseID != a.ResponseID || final.ResponseID != a.ResponseID || !final.Transcript.Final || final.Transcript.Mode != realtime.TranscriptModeReplace || final.Transcript.Text != "one" {
		t.Fatal("first response ownership/finality")
	}
	next(t, s, realtime.EventResponseCompleted)
	b := next(t, s, realtime.EventResponseStarted)
	second := next(t, s, realtime.EventTranscript)
	final = next(t, s, realtime.EventTranscript)
	if a.ResponseID == b.ResponseID || second.ResponseID != b.ResponseID || final.Transcript.Text != "two" || !final.Transcript.Final {
		t.Fatal("second transcript-only response ownership/finality")
	}
	next(t, s, realtime.EventResponseCompleted)
}
func TestGrokCancellationOwnsOnlyCanceledResponseTools(t *testing.T) {
	s, _ := connect(t, false, fake(`{"type":"session.updated"}`, `{"type":"response.created","response":{"id":"old"}}`, `{"type":"response.function_call_arguments.done","response_id":"old","call_id":"keep","name":"ask_agent","arguments":"{}"}`, `{"type":"response.done","response":{"id":"old","status":"completed"}}`, `{"type":"input_audio_buffer.speech_started"}`, `{"type":"response.created","response":{"id":"new"}}`, `{"type":"response.function_call_arguments.done","response_id":"new","call_id":"cancel1","name":"ask_agent","arguments":"{}"}`, `{"type":"response.function_call_arguments.done","response_id":"new","call_id":"cancel2","name":"ask_agent","arguments":"{}"}`, `{"type":"response.done","response":{"id":"new","status":"cancelled"}}`))
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventToolCall)
	next(t, s, realtime.EventResponseCompleted)
	next(t, s, realtime.EventSpeechStarted)
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventToolCall)
	next(t, s, realtime.EventToolCall)
	e := next(t, s, realtime.EventToolCanceled)
	if len(e.CanceledCallIDs) != 2 || e.ResponseID != "new" {
		t.Fatal("wrong tools canceled")
	}
	next(t, s, realtime.EventResponseCompleted)
	for _, id := range []string{"cancel1", "cancel2"} {
		if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandToolResult, ToolResult: &realtime.ToolResult{CallID: id, Name: "ask_agent", Output: json.RawMessage(`{}`)}}); err == nil {
			t.Fatal("canceled tool accepted")
		}
	}
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandToolResult, ToolResult: &realtime.ToolResult{CallID: "keep", Name: "ask_agent", Output: json.RawMessage(`{}`)}}); err != nil {
		t.Fatal("completed response tool canceled", err)
	}
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err != nil {
		t.Fatal("response blocked after cancellation", err)
	}
}

func TestGeminiOutputTranscriptBoundsAccumulatedText(t *testing.T) {
	text := strings.Repeat("a", realtime.MaxToolBytes/2+1)
	message, err := json.Marshal(map[string]any{"serverContent": map[string]any{"outputTranscription": map[string]any{"text": text}}})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := connect(t, true, fake(`{"setupComplete":{}}`, string(message), string(message)))
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventTranscript)
	if _, err := s.Receive(context.Background()); err == nil {
		t.Fatal("accepted accumulated transcript above limit")
	}
}

func TestGrokSpeechInterruptsOnlyActiveResponse(t *testing.T) {
	s, _ := connect(t, false, fake(`{"type":"session.updated"}`, `{"type":"response.created","response":{"id":"r1"}}`, `{"type":"response.done","response":{"id":"r1","status":"completed"}}`, `{"type":"input_audio_buffer.speech_started"}`, `{"type":"response.created","response":{"id":"r2"}}`, `{"type":"input_audio_buffer.speech_started"}`))
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventResponseCompleted)
	next(t, s, realtime.EventSpeechStarted) // r1 finished: no interruption.
	next(t, s, realtime.EventResponseStarted)
	if e := next(t, s, realtime.EventInterrupted); e.ResponseID != "r2" {
		t.Fatalf("interrupted %q, want r2", e.ResponseID)
	}
	next(t, s, realtime.EventSpeechStarted)
}

func TestExpiredCallContextKeepsSession(t *testing.T) {
	s, _ := connect(t, false, fake(`{"type":"session.updated"}`, `{"type":"response.created","response":{"id":"r1"}}`))
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	var re *realtime.Error
	if err := s.Send(expired, realtime.Command{Kind: realtime.CommandText, Text: "hi"}); !errors.As(err, &re) || re.Category != realtime.ErrorCanceled {
		t.Fatalf("send error %v, want canceled", err)
	}
	if _, err := s.Receive(expired); !errors.As(err, &re) || re.Category != realtime.ErrorCanceled {
		t.Fatalf("receive error %v, want canceled", err)
	}
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandText, Text: "hi"}); err != nil {
		t.Fatalf("session closed by expired call context: %v", err)
	}
	next(t, s, realtime.EventResponseStarted)
}
func TestGrokErrorsSayWhatFailed(t *testing.T) {
	s, _ := connect(t, false, fake(`{"type":"session.updated"}`, `{"type":"error","error":{"type":"invalid_request_error","code":"bad_audio","message":"Audio format not supported"}}`))
	event, err := s.Receive(context.Background())
	if err != nil || event.Kind != realtime.EventError || event.Error.Code != "bad_audio" || event.Error.Cause == nil || event.Error.Cause.Error() != "Audio format not supported" {
		t.Fatalf("%+v %v", event.Error, err)
	}
	s, _ = connect(t, false, fake(`{"type":"session.updated"}`, `{"type":"response.output_audio.delta","delta":""}`))
	if _, err := s.Receive(context.Background()); err == nil || !strings.Contains(err.Error(), "audio chunk of 0 bytes") {
		t.Fatal(err)
	}
}
func TestGeminiErrorsSayWhatFailed(t *testing.T) {
	s, _ := connect(t, true, fake(`{"setupComplete":{}}`, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Request contains an invalid argument."}}`))
	event, err := s.Receive(context.Background())
	if err != nil || event.Kind != realtime.EventError || event.Error.Code != "INVALID_ARGUMENT" || event.Error.Cause == nil || event.Error.Cause.Error() != "Request contains an invalid argument." {
		t.Fatalf("%+v %v", event.Error, err)
	}
}
func TestTruncateKeepsCharactersWhole(t *testing.T) {
	if got := truncate("ab€", 4); got != "ab" {
		t.Fatalf("%q", got)
	}
}
func TestLargeAudioChunkSplitsIntoFrames(t *testing.T) {
	chunk := base64.StdEncoding.EncodeToString(make([]byte, realtime.MaxAudioBytes+4000))
	s, _ := connect(t, false, fake(`{"type":"session.updated"}`, `{"type":"response.output_audio.delta","response_id":"r","item_id":"i","delta":"`+chunk+`"}`))
	a := next(t, s, realtime.EventAudio)
	b := next(t, s, realtime.EventAudio)
	if len(a.Audio.Data) != realtime.MaxAudioBytes || len(b.Audio.Data) != 4000 || b.ResponseID != "r" {
		t.Fatal(len(a.Audio.Data), len(b.Audio.Data), b.ResponseID)
	}
}
func TestGeminiInterruptAndCompletionNeedAnOpenResponse(t *testing.T) {
	audio := `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AAA=","mimeType":"audio/pcm;rate=24000"}}]}}}`
	s, _ := connect(t, true, fake(`{"setupComplete":{}}`, audio, `{"serverContent":{"turnComplete":true}}`, `{"serverContent":{"interrupted":true,"turnComplete":true}}`, `{"serverContent":{"inputTranscription":{"text":"hi","finished":true},"turnComplete":true}}`, audio))
	a := next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventAudio)
	next(t, s, realtime.EventResponseCompleted)
	// Neither the bare interruption nor the transcript-only turn belongs to a
	// response, so the next events are the transcript and a new response.
	next(t, s, realtime.EventTranscript)
	if b := next(t, s, realtime.EventResponseStarted); b.ResponseID == a.ResponseID {
		t.Fatal("response identity reused")
	}
}
func TestGeminiStandaloneInterruptKeepsNextResponse(t *testing.T) {
	audio := `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AAA=","mimeType":"audio/pcm;rate=24000"}}]}}}`
	s, _ := connect(t, true, fake(`{"setupComplete":{}}`, audio, `{"serverContent":{"turnComplete":true}}`, `{"serverContent":{"interrupted":true}}`, audio))
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventAudio)
	next(t, s, realtime.EventResponseCompleted)
	// The interruption arrived with no response in progress, so the next
	// response's audio is delivered.
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventAudio)
}
func TestGeminiToolCallAfterInterruptIsDiscarded(t *testing.T) {
	audio := `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AAA=","mimeType":"audio/pcm;rate=24000"}}]}}}`
	s, _ := connect(t, true, fake(`{"setupComplete":{}}`, audio, `{"serverContent":{"interrupted":true}}`, `{"toolCall":{"functionCalls":[{"id":"c1","name":"ask_agent","args":{}}]}}`, `{"serverContent":{"turnComplete":true}}`))
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventAudio)
	next(t, s, realtime.EventInterrupted)
	next(t, s, realtime.EventResponseCompleted)
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandToolResult, ToolResult: &realtime.ToolResult{CallID: "c1", Name: "ask_agent", Output: json.RawMessage(`{}`)}}); err == nil {
		t.Fatal("discarded tool call answered")
	}
}
func TestGrokRespondSurvivesErrorAndEarlySpeech(t *testing.T) {
	f := fake(`{"type":"session.updated"}`, `{"type":"response.created","response":{"id":"r1"}}`, `{"type":"response.done","response":{"id":"r1","status":"completed"}}`)
	s, _ := connect(t, false, f)
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventResponseCompleted)
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err != nil {
		t.Fatal(err)
	}
	f.reads <- []byte(`{"type":"input_audio_buffer.speech_started"}`)
	f.reads <- []byte(`{"type":"error","error":{"message":"bad"}}`)
	next(t, s, realtime.EventSpeechStarted) // r1 finished: no interruption.
	next(t, s, realtime.EventError)
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err != nil {
		t.Fatalf("respond refused after a rejected request: %v", err)
	}
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err == nil {
		t.Fatal("second respond accepted while one is requested")
	}
}

// heldWrite blocks the first write until release closes.
type heldWrite struct {
	*fakeConn
	started, release chan struct{}
	hold             sync.Once
}

func (f *heldWrite) Write(ctx context.Context, b []byte) error {
	f.hold.Do(func() { close(f.started); <-f.release })
	return f.fakeConn.Write(ctx, b)
}
func TestSendContextExpiredWaitingForWriterKeepsSession(t *testing.T) {
	f := &heldWrite{fakeConn: fake(), started: make(chan struct{}), release: make(chan struct{})}
	s := NewSession(context.Background(), f, realtime.SessionInfo{Provider: "grok"})
	text := realtime.Command{Kind: realtime.CommandText, Text: "hi"}
	first := make(chan error, 1)
	go func() { first <- s.Send(context.Background(), text) }()
	<-f.started
	ctx, cancel := context.WithCancel(context.Background())
	second := make(chan error, 1)
	go func() { second <- s.Send(ctx, text) }()
	time.Sleep(10 * time.Millisecond) // Let the second Send wait for the writer.
	cancel()
	close(f.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	var re *realtime.Error
	if err := <-second; !errors.As(err, &re) || re.Category != realtime.ErrorCanceled {
		t.Fatalf("send error %v, want canceled", err)
	}
	if err := s.Send(context.Background(), text); err != nil {
		t.Fatalf("session closed by a waiting writer's context: %v", err)
	}
}

// cancelOnRead cancels a context once a read returns.
type cancelOnRead struct {
	*fakeConn
	cancel context.CancelFunc
}

func (f *cancelOnRead) Read(ctx context.Context) ([]byte, error) {
	b, err := f.fakeConn.Read(ctx)
	f.cancel()
	return b, err
}
func TestReceiveContextExpiredAfterIgnoredFrameKeepsSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &cancelOnRead{fakeConn: fake(`{"type":"ping"}`, `{"type":"response.created","response":{"id":"r1"}}`), cancel: cancel}
	s := NewSession(context.Background(), f, realtime.SessionInfo{Provider: "grok"})
	var re *realtime.Error
	if _, err := s.Receive(ctx); !errors.As(err, &re) || re.Category != realtime.ErrorCanceled {
		t.Fatalf("receive error %v, want canceled", err)
	}
	next(t, s, realtime.EventResponseStarted)
}
func TestReceiveAfterFailureReportsClosed(t *testing.T) {
	s, _ := connect(t, true, fake(`{"setupComplete":{}}`, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"data":"AAA=","mimeType":"image/png"}}]}}}`))
	if _, err := s.Receive(context.Background()); err == nil {
		t.Fatal("image treated as audio")
	}
	if e, err := s.Receive(context.Background()); !errors.Is(err, realtime.ErrClosed) {
		t.Fatalf("event %v error %v after failure, want ErrClosed", e.Kind, err)
	}
}
func TestSetupTimeoutIsTransportFailure(t *testing.T) {
	old := setupTimeout
	setupTimeout = 10 * time.Millisecond
	t.Cleanup(func() { setupTimeout = old })
	c, _ := New(Config{APIKey: "fake", Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
		return fake(), nil
	}}, true)
	_, err := c.Connect(context.Background(), realtime.Config{})
	var re *realtime.Error
	if !errors.As(err, &re) || re.Category != realtime.ErrorTransport {
		t.Fatalf("setup timeout error %v, want transport", err)
	}
}

// connectConfig is connect with the caller's session Config.
func connectConfig(t *testing.T, google bool, f *fakeConn, in realtime.Config) realtime.Session {
	t.Helper()
	c, e := New(Config{APIKey: "fake", Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) { return f, nil }}, google)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s, e := c.Connect(ctx, in)
	if e != nil {
		t.Fatal(e)
	}
	return s
}
func wrote(t *testing.T, f *fakeConn, i int) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.writes) {
		t.Fatalf("write %d of %d", i, len(f.writes))
	}
	var m map[string]any
	if err := json.Unmarshal(f.writes[i], &m); err != nil {
		t.Fatal(err)
	}
	return m
}

var history = []realtime.HistoryItem{{Speaker: realtime.SpeakerUser, Text: "My color is teal."}, {Speaker: realtime.SpeakerAssistant, Text: "Got it <teal>."}}

func TestGeminiHistorySeedsOneClientContent(t *testing.T) {
	// gemini-live-1 (default) rejects setup.history_config and seeds history
	// with turnComplete: false.
	f := fake(`{"setupComplete":{}}`)
	connectConfig(t, true, f, realtime.Config{History: history})
	setup := object(wrote(t, f, 0), "setup")
	if _, ok := setup["historyConfig"]; ok {
		t.Fatalf("gemini-live-1 must omit historyConfig, got %v", setup["historyConfig"])
	}
	want := `{"clientContent":{"turnComplete":false,"turns":[{"parts":[{"text":"My color is teal."}],"role":"user"},{"parts":[{"text":"Got it <teal>."}],"role":"model"}]}}`
	if got := string(f.writes[1]); got != want || len(f.writes) != 2 {
		t.Fatalf("seed %s (%d writes)", got, len(f.writes))
	}

	// gemini-4-live and gemini-3.8-live keep historyConfig and turnComplete: true.
	f4 := fake(`{"setupComplete":{}}`)
	connectConfig(t, true, f4, realtime.Config{Model: "gemini-4-live", History: history})
	setup4 := object(wrote(t, f4, 0), "setup")
	if got, _ := json.Marshal(setup4["historyConfig"]); string(got) != `{"initialHistoryInClientContent":true}` {
		t.Fatalf("historyConfig %s", got)
	}
	want4 := `{"clientContent":{"turnComplete":true,"turns":[{"parts":[{"text":"My color is teal."}],"role":"user"},{"parts":[{"text":"Got it <teal>."}],"role":"model"}]}}`
	if got := string(f4.writes[1]); got != want4 || len(f4.writes) != 2 {
		t.Fatalf("seed %s (%d writes)", got, len(f4.writes))
	}
}
func TestGeminiSetupWithoutHistoryOmitsHistoryConfig(t *testing.T) {
	f := fake(`{"setupComplete":{}}`)
	connectConfig(t, true, f, realtime.Config{})
	if _, ok := object(wrote(t, f, 0), "setup")["historyConfig"]; ok || len(f.writes) != 1 {
		t.Fatalf("history sent without history (%d writes)", len(f.writes))
	}
}
func TestGrokHistorySeedsOneItemPerLineWithoutResponse(t *testing.T) {
	f := fake(`{"type":"session.updated"}`)
	connectConfig(t, false, f, realtime.Config{History: history})
	want := []string{
		`{"item":{"content":[{"text":"My color is teal.","type":"input_text"}],"role":"user","type":"message"},"type":"conversation.item.create"}`,
		`{"item":{"content":[{"text":"Got it <teal>.","type":"text"}],"role":"assistant","type":"message"},"type":"conversation.item.create"}`,
	}
	if len(f.writes) != 3 {
		t.Fatalf("%d writes", len(f.writes))
	}
	for i, w := range want {
		if got := string(f.writes[i+1]); got != w {
			t.Fatalf("item %d %s", i, got)
		}
	}
}
func TestGeminiTextIsRealtimeInput(t *testing.T) {
	f := fake(`{"setupComplete":{}}`)
	s, _ := connect(t, true, f)
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandText, Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	if got := string(f.writes[1]); got != `{"realtimeInput":{"text":"hello"}}` {
		t.Fatalf("text %s", got)
	}
}

// A setup at the default limits, with ordinary tools, fits one message.
func TestSetupAtDefaultLimitsFits(t *testing.T) {
	tools := make([]tool.Definition, realtime.DefaultMaxTools)
	for i := range tools {
		tools[i] = tool.Definition{Name: fmt.Sprintf("tool_%d", i), Description: strings.Repeat("d", 4096), Schema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string","description":"` + strings.Repeat("s", 2048) + `"}}}`)}
	}
	in := realtime.Config{Tools: tools, Instructions: strings.Repeat("<", realtime.DefaultMaxInstructionBytes), History: []realtime.HistoryItem{{Speaker: realtime.SpeakerUser, Text: strings.Repeat("&", realtime.MaxHistoryBytes)}}}
	for _, google := range []bool{true, false} {
		ack := `{"type":"session.updated"}`
		if google {
			ack = `{"setupComplete":{}}`
		}
		connectConfig(t, google, fake(ack), in)
	}
}

// Gemini ends the turn right after a tool call and answers the result in a
// new turn; the pending call survives the first turn's completion.
func TestGeminiToolCallSpansTurns(t *testing.T) {
	f := fake(`{"setupComplete":{}}`, `{"toolCall":{"functionCalls":[{"id":"c","name":"ask_agent","args":{}}]}}`, `{"serverContent":{"turnComplete":true}}`)
	s, _ := connect(t, true, f)
	first := next(t, s, realtime.EventResponseStarted).ResponseID
	next(t, s, realtime.EventToolCall)
	if got := next(t, s, realtime.EventResponseCompleted).ResponseID; got != first {
		t.Fatalf("completed %q, started %q", got, first)
	}
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandToolResult, ToolResult: &realtime.ToolResult{CallID: "c", Name: "ask_agent", Output: json.RawMessage(`{"ok":true}`)}}); err != nil {
		t.Fatal(err)
	}
	f.reads <- []byte(`{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"AQI="}}]}}}`)
	f.reads <- []byte(`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4}}`)
	second := next(t, s, realtime.EventResponseStarted).ResponseID
	if second == first {
		t.Fatal("tool answer reused the first response")
	}
	next(t, s, realtime.EventAudio)
	if u := next(t, s, realtime.EventUsage).Usage; u.InputTokens != 10 || u.OutputTokens != 4 {
		t.Fatalf("usage %+v", u)
	}
	next(t, s, realtime.EventResponseCompleted)
}

type closingConn struct{ *fakeConn }

func (closingConn) Read(context.Context) ([]byte, error) {
	return nil, websocket.CloseError{Code: websocket.StatusPolicyViolation, Reason: "Publisher model was not found"}
}

func TestSetupRefusalKeepsCloseReason(t *testing.T) {
	c, _ := New(Config{APIKey: "fake", Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
		return closingConn{fake()}, nil
	}}, true)
	_, err := c.Connect(context.Background(), realtime.Config{})
	var e *realtime.Error
	if !errors.As(err, &e) || e.Category != realtime.ErrorProvider || e.Code != "close_1008" || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error %v", err)
	}
}

// xAI remaps an id it does not know and names the model it serves instead.
func TestGrokInfoReportsServingModel(t *testing.T) {
	s, _ := connect(t, false, fake(`{"type":"session.updated","session":{"id":"sess","model":"grok-voice-2.0"}}`))
	if got := s.Info().Model; got != "grok-voice-2.0" {
		t.Fatalf("model %q", got)
	}
	s, _ = connect(t, false, fake(`{"type":"session.updated","session":{"id":"sess"}}`))
	if got := s.Info().Model; got != "grok-voice-3.0" {
		t.Fatalf("model %q", got)
	}
}

// Usage in a frame that starts a response follows EventResponseStarted and
// carries that response's ID.
func TestGeminiUsageFollowsResponseStart(t *testing.T) {
	s, _ := connect(t, true, fake(`{"setupComplete":{}}`, `{"serverContent":{"modelTurn":{"parts":[{"inlineData":{"mimeType":"audio/pcm","data":"AQI="}}]}},"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":4}}`))
	id := next(t, s, realtime.EventResponseStarted).ResponseID
	next(t, s, realtime.EventAudio)
	if got := next(t, s, realtime.EventUsage).ResponseID; got != id {
		t.Fatalf("usage response %q, started %q", got, id)
	}
}

// blockingSeedConn acknowledges setup, then blocks the history write until
// its context ends.
type blockingSeedConn struct{ *fakeConn }

func (c blockingSeedConn) Write(ctx context.Context, b []byte) error {
	c.mu.Lock()
	n := len(c.writes)
	c.mu.Unlock()
	if n > 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	return c.fakeConn.Write(ctx, b)
}

// The setup deadline passing during the history seed is a transport failure,
// not a cancellation.
func TestSeedHistoryTimeoutIsTransportFailure(t *testing.T) {
	old := setupTimeout
	setupTimeout = 50 * time.Millisecond
	t.Cleanup(func() { setupTimeout = old })
	c, _ := New(Config{APIKey: "fake", Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
		return blockingSeedConn{fake(`{"setupComplete":{}}`)}, nil
	}}, true)
	_, err := c.Connect(context.Background(), realtime.Config{History: history})
	var re *realtime.Error
	if !errors.As(err, &re) || re.Category != realtime.ErrorTransport {
		t.Fatalf("seed timeout error %v, want transport", err)
	}
}

// A call event without a response ID belongs to the current response, so
// cancelling that response cancels the call.
func TestGrokCallWithoutResponseIDIsCanceledWithResponse(t *testing.T) {
	s, _ := connect(t, false, fake(`{"type":"session.updated"}`, `{"type":"response.created","response":{"id":"r"}}`, `{"type":"response.function_call_arguments.done","call_id":"c","name":"ask_agent","arguments":"{}"}`, `{"type":"response.done","response":{"id":"r","status":"cancelled"}}`))
	next(t, s, realtime.EventResponseStarted)
	next(t, s, realtime.EventToolCall)
	if e := next(t, s, realtime.EventToolCanceled); len(e.CanceledCallIDs) != 1 || e.CanceledCallIDs[0] != "c" {
		t.Fatalf("canceled %v", e.CanceledCallIDs)
	}
}
