package live

import (
	"bytes"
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

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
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
	f := &fakeConn{
		reads: make(chan []byte, max(32, len(messages)+4)),
		done:  make(chan struct{}),
	}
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

func (f *fakeConn) Close() error {
	f.once.Do(func() { close(f.done) })
	return nil
}

func (f *fakeConn) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writes)
}

func (f *fakeConn) rawWrite(t *testing.T, index int) []byte {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if index >= len(f.writes) {
		t.Fatalf("write %d out of range (%d writes)", index, len(f.writes))
	}
	return append([]byte{}, f.writes[index]...)
}

func wrote(t *testing.T, f *fakeConn, index int) map[string]any {
	t.Helper()
	raw := f.rawWrite(t, index)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal write %d: %v (%s)", index, err, raw)
	}
	return m
}

func connectFake(t *testing.T, f *fakeConn, cfg realtime.Config, opts Options) (realtime.Session, string, http.Header) {
	t.Helper()
	var dialedURL string
	var dialedHeaders http.Header
	c, err := New(Config{
		APIKey: "sk-test-secret",
		Dial: func(_ context.Context, u string, h http.Header, _ *http.Client) (realtime.Connection, error) {
			dialedURL = u
			dialedHeaders = h.Clone()
			return f, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.ConnectWithOptions(context.Background(), cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dialedURL, dialedHeaders
}

func nextEvent(t *testing.T, s realtime.Session, want realtime.EventKind) realtime.Event {
	t.Helper()
	ev, err := s.Receive(context.Background())
	if err != nil || ev.Kind != want {
		t.Fatalf("Receive() = (%v, %v), want %v", ev.Kind, err, want)
	}
	return ev
}

const startedDefault = `{"type":"session.started","session":{"id":"sess_123","model":"gpt-live-1.2","audio":{"format":{"type":"audio/pcm","rate":24000},"output":{"voice":"marin"}}}}`

func TestCredentialIsolationAndEndpointValidation(t *testing.T) {
	t.Run("default endpoint reads OPENAI_API_KEY", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "sk-env-secret")
		var gotURL, gotAuth string
		c, err := New(Config{
			Dial: func(_ context.Context, u string, h http.Header, _ *http.Client) (realtime.Connection, error) {
				gotURL = u
				gotAuth = h.Get("Authorization")
				return fake(startedDefault), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if s := fmt.Sprintf("%v %#v", c, c); strings.Contains(s, "sk-env-secret") {
			t.Fatalf("client leaked key: %s", s)
		}
		s, err := c.Connect(context.Background(), realtime.Config{})
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		if gotURL != DefaultEndpoint {
			t.Fatalf("url = %q, want %q", gotURL, DefaultEndpoint)
		}
		if gotAuth != "Bearer sk-env-secret" {
			t.Fatalf("auth = %q, want Bearer sk-env-secret", gotAuth)
		}
	})

	t.Run("custom endpoint never acquires OPENAI_API_KEY", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "sk-env-secret")
		var gotURL, gotAuth string
		c, err := New(Config{
			Endpoint: "wss://example.test/live",
			Dial: func(_ context.Context, u string, h http.Header, _ *http.Client) (realtime.Connection, error) {
				gotURL = u
				gotAuth = h.Get("Authorization")
				return fake(startedDefault), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.Connect(context.Background(), realtime.Config{})
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		if gotURL != "wss://example.test/live" {
			t.Fatalf("url = %q", gotURL)
		}
		if gotAuth != "" {
			t.Fatalf("custom endpoint leaked Authorization header: %q", gotAuth)
		}
	})

	t.Run("missing key on default endpoint fails before dialing", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "")
		dialed := false
		c, err := New(Config{
			Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
				dialed = true
				return fake(startedDefault), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Connect(context.Background(), realtime.Config{})
		var re *realtime.Error
		if !errors.As(err, &re) || re.Category != realtime.ErrorAuthentication || !errors.Is(err, llm.ErrNoAPIKey) || dialed {
			t.Fatalf("err = %v, dialed = %v", err, dialed)
		}
	})

	t.Run("invalid endpoints and whitespace key rejected", func(t *testing.T) {
		for name, cfg := range map[string]Config{
			"http scheme":    {Endpoint: "http://api.openai.com/v1/live/sessions"},
			"ws scheme":      {Endpoint: "ws://api.openai.com/v1/live/sessions"},
			"query string":   {Endpoint: "wss://api.openai.com/v1/live/sessions?model=gpt-live-1.1"},
			"userinfo":       {Endpoint: "wss://user@api.openai.com/v1/live/sessions"},
			"fragment":       {Endpoint: "wss://api.openai.com/v1/live/sessions#frag"},
			"whitespace key": {APIKey: " sk-key "},
		} {
			if _, err := New(cfg); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
	})
}

func TestModelValidation(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"default", "", DefaultModel},
		{"gpt-live-1.2", "gpt-live-1.2", "gpt-live-1.2"},
		{"gpt-live-1.1", "gpt-live-1.1", "gpt-live-1.1"},
		{"gpt-live-1", "gpt-live-1", "gpt-live-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fake(fmt.Sprintf(`{"type":"session.started","session":{"id":"sess_m","model":%q}}`, tc.want))
			s, _, _ := connectFake(t, f, realtime.Config{Model: tc.in}, Options{})
			if s.Info().Model != tc.want {
				t.Fatalf("Info().Model = %q, want %q", s.Info().Model, tc.want)
			}
			start := wrote(t, f, 0)
			sess := start["session"].(map[string]any)
			if sess["model"] != tc.want {
				t.Fatalf("sent model = %v, want %q", sess["model"], tc.want)
			}
		})
	}

	dialed := false
	c, err := New(Config{
		APIKey: "sk-test",
		Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
			dialed = true
			return fake(startedDefault), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Connect(context.Background(), realtime.Config{Model: "gpt-realtime-2.1"})
	var re *realtime.Error
	if !errors.As(err, &re) || re.Category != realtime.ErrorUnsupported || dialed {
		t.Fatalf("unknown model err = %v, dialed = %v", err, dialed)
	}
}

func TestAudioFormats(t *testing.T) {
	pcm24 := content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 1}
	pcm16 := content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1}

	t.Run("default 24kHz", func(t *testing.T) {
		f := fake(startedDefault)
		s, _, _ := connectFake(t, f, realtime.Config{}, Options{})
		if s.Info().InputFormat != pcm24 || s.Info().OutputFormat != pcm24 {
			t.Fatalf("formats = %+v / %+v", s.Info().InputFormat, s.Info().OutputFormat)
		}
		start := wrote(t, f, 0)
		fmtObj := start["session"].(map[string]any)["audio"].(map[string]any)["format"].(map[string]any)
		if fmtObj["type"] != "audio/pcm" || fmtObj["rate"] != float64(24000) {
			t.Fatalf("wire format = %v", fmtObj)
		}
	})

	for _, tc := range []struct {
		name    string
		in, out content.AudioFormat
	}{
		{"both 16kHz", pcm16, pcm16},
		{"input-only 16kHz", pcm16, content.AudioFormat{}},
		{"output-only 16kHz", content.AudioFormat{}, pcm16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fake(`{"type":"session.started","session":{"id":"sess_16","audio":{"format":{"type":"audio/pcm","rate":16000}}}}`)
			s, _, _ := connectFake(t, f, realtime.Config{InputFormat: tc.in, OutputFormat: tc.out}, Options{})
			if s.Info().InputFormat != pcm16 || s.Info().OutputFormat != pcm16 {
				t.Fatalf("formats = %+v / %+v", s.Info().InputFormat, s.Info().OutputFormat)
			}
			start := wrote(t, f, 0)
			fmtObj := start["session"].(map[string]any)["audio"].(map[string]any)["format"].(map[string]any)
			if fmtObj["type"] != "audio/pcm" || fmtObj["rate"] != float64(16000) {
				t.Fatalf("wire format = %v", fmtObj)
			}
		})
	}

	t.Run("unsupported or mismatched formats fail before dialing", func(t *testing.T) {
		for name, cfg := range map[string]realtime.Config{
			"mismatched rates": {InputFormat: pcm16, OutputFormat: pcm24},
			"48kHz":            {InputFormat: content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 48000, Channels: 1}},
			"stereo":           {InputFormat: content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 2}},
			"pcmu":             {InputFormat: content.AudioFormat{Encoding: "pcmu", SampleRateHz: 8000, Channels: 1}},
		} {
			dialed := false
			c, err := New(Config{
				APIKey: "sk-test",
				Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
					dialed = true
					return fake(startedDefault), nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Connect(context.Background(), cfg)
			var re *realtime.Error
			if !errors.As(err, &re) || re.Category != realtime.ErrorUnsupported || dialed {
				t.Errorf("%s: err = %v, dialed = %v", name, err, dialed)
			}
		}
	})

	t.Run("negotiated format mismatch fails Connect", func(t *testing.T) {
		f := fake(`{"type":"session.started","session":{"id":"sess_bad","audio":{"format":{"type":"audio/pcm","rate":16000}}}}`)
		c, err := New(Config{
			APIKey: "sk-test",
			Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
				return f, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Connect(context.Background(), realtime.Config{})
		var re *realtime.Error
		if !errors.As(err, &re) || re.Category != realtime.ErrorUnsupported {
			t.Fatalf("err = %v, want ErrorUnsupported", err)
		}
	})
}

func TestSessionStartClientHistoryAndOptions(t *testing.T) {
	delay := 800
	f := fake(startedDefault)
	s, dialedURL, headers := connectFake(t, f, realtime.Config{
		Instructions: "Be concise.",
		Voice:        "pearl",
		History: []realtime.HistoryItem{
			{Speaker: realtime.SpeakerUser, Text: "My order is A0042."},
			{Speaker: realtime.SpeakerAssistant, Text: "Got it, A0042."},
		},
	}, Options{
		Store:           true,
		SpeechEagerness: SpeechEagernessLow,
		Delegation: &DelegationOptions{
			Type:                   DelegationTypeClient,
			AcknowledgementDelayMS: &delay,
		},
		DeveloperInput: []string{"Greet the caller in English now."},
	})

	if dialedURL != DefaultEndpoint {
		t.Fatalf("dialedURL = %q", dialedURL)
	}
	if headers.Get("Authorization") != "Bearer sk-test-secret" {
		t.Fatalf("headers = %v", headers)
	}
	info := s.Info()
	if info.Provider != "openai" || info.Model != "gpt-live-1.2" || info.SessionID != "sess_123" || info.NeedsResponseAfterTools {
		t.Fatalf("info = %+v", info)
	}

	start := wrote(t, f, 0)
	if start["type"] != "session.start" || start["event_id"] != "event_start" {
		t.Fatalf("start = %v", start)
	}
	sess := start["session"].(map[string]any)
	if sess["instructions"] != "Be concise." || sess["store"] != true || sess["speech_eagerness"] != "low" {
		t.Fatalf("sess = %v", sess)
	}
	audioOut := sess["audio"].(map[string]any)["output"].(map[string]any)
	if audioOut["voice"] != "pearl" {
		t.Fatalf("voice = %v", audioOut["voice"])
	}
	del := sess["delegation"].(map[string]any)
	if del["type"] != "client" || del["acknowledgement_delay_ms"] != float64(800) {
		t.Fatalf("delegation = %v", del)
	}
	inputs := sess["input"].([]any)
	if len(inputs) != 3 {
		t.Fatalf("inputs len = %d, want 3", len(inputs))
	}
	checkInput := func(idx int, wantRole, wantType, wantText string) {
		t.Helper()
		item := inputs[idx].(map[string]any)
		parts := item["content"].([]any)
		part := parts[0].(map[string]any)
		if item["type"] != "message" || item["role"] != wantRole || part["type"] != wantType || part["text"] != wantText {
			t.Fatalf("input[%d] = %v", idx, item)
		}
	}
	checkInput(0, "user", "input_text", "My order is A0042.")
	checkInput(1, "assistant", "output_text", "Got it, A0042.")
	checkInput(2, "developer", "input_text", "Greet the caller in English now.")
}

func TestSessionStartResponsesDelegationAndValidation(t *testing.T) {
	parallel := true
	f := fake(startedDefault)
	s, _, _ := connectFake(t, f, realtime.Config{
		Instructions: "Delegate lookups.",
		Tools: []tool.Definition{{
			Name:        "get_weather",
			Description: "Look up city weather.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		}},
	}, Options{
		Delegation: &DelegationOptions{
			Type: DelegationTypeResponses,
			Responses: &ResponsesDelegation{
				Model:             "gpt-6-luna",
				Instructions:      "Use web search when needed.",
				Tools:             []map[string]any{{"type": "web_search"}},
				ToolChoice:        "auto",
				ParallelToolCalls: &parallel,
				MaxOutputTokens:   1024,
				ServiceTier:       "priority",
				ReasoningEffort:   "low",
				IncludeInputAudio: true,
			},
		},
	})
	if !s.Info().NeedsResponseAfterTools {
		t.Fatal("Responses delegation must set NeedsResponseAfterTools = true")
	}

	start := wrote(t, f, 0)
	sess := start["session"].(map[string]any)
	if sess["store"] != false {
		t.Fatalf("default store = %v, want false", sess["store"])
	}
	if _, ok := sess["speech_eagerness"]; ok {
		t.Fatalf("default speech_eagerness should be omitted, got %v", sess["speech_eagerness"])
	}
	del := sess["delegation"].(map[string]any)
	if del["type"] != "responses" {
		t.Fatalf("delegation type = %v", del["type"])
	}
	resp := del["responses"].(map[string]any)
	if resp["model"] != "gpt-6-luna" ||
		resp["instructions"] != "Use web search when needed." ||
		resp["tool_choice"] != "auto" ||
		resp["parallel_tool_calls"] != true ||
		resp["max_output_tokens"] != float64(1024) ||
		resp["service_tier"] != "priority" ||
		resp["include_input_audio"] != true {
		t.Fatalf("responses = %v", resp)
	}
	reasoning := resp["reasoning"].(map[string]any)
	if reasoning["effort"] != "low" {
		t.Fatalf("reasoning = %v", reasoning)
	}
	tools := resp["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools = %v", tools)
	}
	fnTool := tools[0].(map[string]any)
	if fnTool["type"] != "function" || fnTool["name"] != "get_weather" || fnTool["strict"] != false {
		t.Fatalf("fnTool = %v", fnTool)
	}
	webTool := tools[1].(map[string]any)
	if webTool["type"] != "web_search" {
		t.Fatalf("webTool = %v", webTool)
	}

	// Validation checks before dialing.
	neg := -1
	delay := 100
	tooManyHistory := make([]realtime.HistoryItem, 129)
	for i := range tooManyHistory {
		tooManyHistory[i] = realtime.HistoryItem{Speaker: realtime.SpeakerUser, Text: "x"}
	}
	for name, tc := range map[string]struct {
		cfg  realtime.Config
		opts Options
		want realtime.ErrorCategory
	}{
		"tools in client mode": {
			cfg:  realtime.Config{Tools: []tool.Definition{{Name: "f", Schema: json.RawMessage(`{"type":"object"}`)}}},
			want: realtime.ErrorUnsupported,
		},
		"responses config in client mode": {
			opts: Options{Delegation: &DelegationOptions{Responses: &ResponsesDelegation{Model: "gpt-6-luna"}}},
			want: realtime.ErrorInvalidRequest,
		},
		"negative ack delay": {
			opts: Options{Delegation: &DelegationOptions{AcknowledgementDelayMS: &neg}},
			want: realtime.ErrorInvalidRequest,
		},
		"ack delay in responses mode": {
			opts: Options{Delegation: &DelegationOptions{Type: DelegationTypeResponses, AcknowledgementDelayMS: &delay, Responses: &ResponsesDelegation{Model: "gpt-6-luna"}}},
			want: realtime.ErrorInvalidRequest,
		},
		"missing responses model": {
			opts: Options{Delegation: &DelegationOptions{Type: DelegationTypeResponses, Responses: &ResponsesDelegation{}}},
			want: realtime.ErrorInvalidRequest,
		},
		"max_output_tokens below 16": {
			opts: Options{Delegation: &DelegationOptions{Type: DelegationTypeResponses, Responses: &ResponsesDelegation{Model: "gpt-6-luna", MaxOutputTokens: 8}}},
			want: realtime.ErrorInvalidRequest,
		},
		"unknown delegation type": {
			opts: Options{Delegation: &DelegationOptions{Type: "other"}},
			want: realtime.ErrorInvalidRequest,
		},
		"duplicate function tool": {
			cfg: realtime.Config{Tools: []tool.Definition{{Name: "dup", Schema: json.RawMessage(`{"type":"object"}`)}}},
			opts: Options{Delegation: &DelegationOptions{
				Type: DelegationTypeResponses,
				Responses: &ResponsesDelegation{
					Model: "gpt-6-luna",
					Tools: []map[string]any{{"type": "function", "name": "dup"}},
				},
			}},
			want: realtime.ErrorInvalidRequest,
		},
		"too many history items": {
			cfg:  realtime.Config{History: tooManyHistory},
			want: realtime.ErrorInvalidRequest,
		},
		"empty developer input": {
			opts: Options{DeveloperInput: []string{""}},
			want: realtime.ErrorInvalidRequest,
		},
		"unknown speech eagerness": {
			opts: Options{SpeechEagerness: "eager"},
			want: realtime.ErrorInvalidRequest,
		},
	} {
		dialed := false
		c, err := New(Config{
			APIKey: "sk-test",
			Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
				dialed = true
				return fake(startedDefault), nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.ConnectWithOptions(context.Background(), tc.cfg, tc.opts)
		var re *realtime.Error
		if !errors.As(err, &re) || re.Category != tc.want || dialed {
			t.Errorf("%s: got err=%v dialed=%v, want category %s", name, err, dialed, tc.want)
		}
	}

	t.Run("speech eagerness values and default include_input_audio omission", func(t *testing.T) {
		for _, level := range []SpeechEagerness{SpeechEagernessLow, SpeechEagernessMedium, SpeechEagernessHigh} {
			f := fake(startedDefault)
			connectFake(t, f, realtime.Config{}, Options{
				SpeechEagerness: level,
				Delegation: &DelegationOptions{
					Type:      DelegationTypeResponses,
					Responses: &ResponsesDelegation{Model: "gpt-6-luna"},
				},
			})
			start := wrote(t, f, 0)
			sess := start["session"].(map[string]any)
			if sess["speech_eagerness"] != string(level) {
				t.Fatalf("speech_eagerness = %v, want %q", sess["speech_eagerness"], level)
			}
			resp := sess["delegation"].(map[string]any)["responses"].(map[string]any)
			if _, ok := resp["include_input_audio"]; ok {
				t.Fatalf("default include_input_audio should be omitted, got %v", resp["include_input_audio"])
			}
		}
	})
}

func TestSetupErrorsAndTimeout(t *testing.T) {
	t.Run("error before session.started", func(t *testing.T) {
		f := fake(`{"type":"error","error":{"type":"invalid_request_error","code":"invalid_model","message":"bad model"}}`)
		c, _ := New(Config{
			APIKey: "sk-test",
			Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
				return f, nil
			},
		})
		_, err := c.Connect(context.Background(), realtime.Config{})
		var re *realtime.Error
		if !errors.As(err, &re) || re.Category != realtime.ErrorProvider || re.Code != "invalid_model" {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("session.closed before session.started", func(t *testing.T) {
		f := fake(`{"type":"session.closed","reason":"content"}`)
		c, _ := New(Config{
			APIKey: "sk-test",
			Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
				return f, nil
			},
		})
		_, err := c.Connect(context.Background(), realtime.Config{})
		var re *realtime.Error
		if !errors.As(err, &re) || re.Category != realtime.ErrorProvider || re.Code != "content" {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("timeout waiting for session.started", func(t *testing.T) {
		prev := setupTimeout
		setupTimeout = 30 * time.Millisecond
		defer func() { setupTimeout = prev }()

		f := fake() // never responds
		c, _ := New(Config{
			APIKey: "sk-test",
			Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
				return f, nil
			},
		})
		_, err := c.Connect(context.Background(), realtime.Config{})
		var re *realtime.Error
		if !errors.As(err, &re) || re.Category != realtime.ErrorTransport {
			t.Fatalf("err = %v, want ErrorTransport", err)
		}
	})

	t.Run("oversized session id", func(t *testing.T) {
		bigID := strings.Repeat("a", 300)
		f := fake(fmt.Sprintf(`{"type":"session.started","session":{"id":%q}}`, bigID))
		c, _ := New(Config{
			APIKey: "sk-test",
			Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
				return f, nil
			},
		})
		_, err := c.Connect(context.Background(), realtime.Config{})
		var re *realtime.Error
		if !errors.As(err, &re) || re.Category != realtime.ErrorProtocol {
			t.Fatalf("err = %v, want ErrorProtocol", err)
		}
	})
}

func TestAudioStreamingAndChunkSplitting(t *testing.T) {
	bigPCM := make([]byte, realtime.MaxAudioBytes+4)
	for i := range bigPCM {
		bigPCM[i] = byte(i % 251)
	}
	f := fake(
		startedDefault,
		`{"type":"session.output_audio.delta","event_id":"ev_empty","delta":""}`,
		`{"type":"session.output_audio.delta","event_id":"ev_big","delta":"`+base64.StdEncoding.EncodeToString(bigPCM)+`"}`,
	)
	s, _, _ := connectFake(t, f, realtime.Config{}, Options{})

	// Outgoing audio.
	inPCM := []byte{1, 2, 3, 4, 5, 6}
	if err := s.Send(context.Background(), realtime.Command{
		Kind:  realtime.CommandAudio,
		Audio: &realtime.AudioFrame{Data: inPCM, Format: s.Info().InputFormat},
	}); err != nil {
		t.Fatal(err)
	}
	audioWire := wrote(t, f, 1)
	if audioWire["type"] != "session.input_audio.append" || audioWire["audio"] != base64.StdEncoding.EncodeToString(inPCM) {
		t.Fatalf("audio wire = %v", audioWire)
	}

	// Incoming audio split cleanly across MaxAudioBytes.
	ev1 := nextEvent(t, s, realtime.EventAudio)
	ev2 := nextEvent(t, s, realtime.EventAudio)
	if len(ev1.Audio.Data) != realtime.MaxAudioBytes || len(ev2.Audio.Data) != 4 {
		t.Fatalf("chunk lengths = %d, %d", len(ev1.Audio.Data), len(ev2.Audio.Data))
	}
	combined := append(append([]byte(nil), ev1.Audio.Data...), ev2.Audio.Data...)
	if !bytes.Equal(combined, bigPCM) {
		t.Fatal("reassembled audio mismatch")
	}

	// Odd-byte audio chunk is rejected with ErrorProtocol.
	fBad := fake(
		startedDefault,
		`{"type":"session.output_audio.delta","delta":"`+base64.StdEncoding.EncodeToString([]byte{1, 2, 3})+`"}`,
	)
	sBad, _, _ := connectFake(t, fBad, realtime.Config{}, Options{})
	_, err := sBad.Receive(context.Background())
	var re *realtime.Error
	if !errors.As(err, &re) || re.Category != realtime.ErrorProtocol {
		t.Fatalf("odd audio err = %v, want ErrorProtocol", err)
	}
}

func TestCommandTextAndOverlappingTranscripts(t *testing.T) {
	f := fake(
		startedDefault,
		`{"type":"session.input_transcript.delta","event_id":"t1","delta":"What is","start_ms":1000,"end_ms":1200}`,
		`{"type":"session.output_transcript.delta","event_id":"t2","delta":"Sure,","start_ms":1100,"end_ms":1300}`,
		`{"type":"session.input_transcript.delta","event_id":"t3","delta":" the weather?","start_ms":1200,"end_ms":1500}`,
		`{"type":"session.output_transcript.delta","event_id":"t4","delta":" checking now.","start_ms":1300,"end_ms":1600}`,
	)
	s, _, _ := connectFake(t, f, realtime.Config{}, Options{})

	if err := s.Send(context.Background(), realtime.Command{
		Kind: realtime.CommandText,
		Text: "The caller typed: order A0042",
	}); err != nil {
		t.Fatal(err)
	}
	raw := f.rawWrite(t, 1)
	if !bytes.Contains(raw, []byte(`"delegation_id":null`)) {
		t.Fatalf("CommandText wire must include explicit null delegation_id: %s", raw)
	}
	msg := wrote(t, f, 1)
	if msg["type"] != "session.thinking.append" || msg["content"] != "The caller typed: order A0042" {
		t.Fatalf("CommandText wire = %v", msg)
	}

	want := []struct {
		speaker realtime.Speaker
		text    string
	}{
		{realtime.SpeakerUser, "What is"},
		{realtime.SpeakerAssistant, "Sure,"},
		{realtime.SpeakerUser, " the weather?"},
		{realtime.SpeakerAssistant, " checking now."},
	}
	for i, w := range want {
		ev := nextEvent(t, s, realtime.EventTranscript)
		if ev.Transcript.Speaker != w.speaker || ev.Transcript.Text != w.text ||
			ev.Transcript.Mode != realtime.TranscriptModeDelta || ev.Transcript.Final {
			t.Fatalf("transcript %d = %+v, want %+v", i, ev.Transcript, w)
		}
	}
}

func TestClientDelegationLifecycle(t *testing.T) {
	f := fake(
		startedDefault,
		`{"type":"session.delegation.created","event_id":"ed1","offset_ms":1000,"delegation":{"id":"item_del_1","type":"delegation","target":"client"}}`,
		`{"type":"session.delegation.created","event_id":"ed2","offset_ms":2000,"delegation":{"id":"item_del_2","type":"delegation","target":"client"}}`,
		`{"type":"session.delegation.created","event_id":"ed3","delegation":{"id":"item_del_3","type":"delegation","target":"client"}}`,
	)
	s, _, _ := connectFake(t, f, realtime.Config{}, Options{})

	// 1. Client delegation 1 arrives as EventToolCall.
	ev1 := nextEvent(t, s, realtime.EventToolCall)
	if ev1.ToolCall.ID != "item_del_1" || ev1.ToolCall.Name != ClientDelegationToolName || ev1.ItemID != "item_del_1" {
		t.Fatalf("ev1 = %+v", ev1)
	}
	var args map[string]any
	if err := json.Unmarshal(ev1.ToolCall.Arguments, &args); err != nil {
		t.Fatal(err)
	}
	if args["target"] != "client" || args["offset_ms"] != float64(1000) {
		t.Fatalf("args = %v", args)
	}

	// CommandRespond is unsupported in client mode.
	var re *realtime.Error
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); !errors.As(err, &re) || re.Category != realtime.ErrorUnsupported {
		t.Fatalf("CommandRespond in client mode err = %v", err)
	}

	// Wrong name rejected.
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "item_del_1", Name: "other", Output: json.RawMessage(`{"content":"hi"}`)},
	}); err == nil {
		t.Fatal("wrong tool name accepted")
	}

	// Quiet acknowledgement suppression (thinking with empty content) keeps delegation pending.
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "item_del_1", Name: ClientDelegationToolName, Output: json.RawMessage(`{"mode":"thinking","content":""}`)},
	}); err != nil {
		t.Fatal(err)
	}
	w1 := wrote(t, f, 1)
	if w1["type"] != "session.thinking.append" || w1["delegation_id"] != "item_del_1" || w1["content"] != "" {
		t.Fatalf("quiet ack wire = %v", w1)
	}

	// Progress update (thinking) also keeps delegation pending.
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "item_del_1", Name: ClientDelegationToolName, Output: json.RawMessage(`{"mode":"thinking","content":"Checking order."}`)},
	}); err != nil {
		t.Fatal(err)
	}
	w2 := wrote(t, f, 2)
	if w2["type"] != "session.thinking.append" || w2["delegation_id"] != "item_del_1" || w2["content"] != "Checking order." {
		t.Fatalf("thinking progress wire = %v", w2)
	}

	// Final spoken result (commentary) completes and fences the delegation.
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "item_del_1", Name: ClientDelegationToolName, Output: json.RawMessage(`{"content":"The order shipped today."}`)},
	}); err != nil {
		t.Fatal(err)
	}
	w3 := wrote(t, f, 3)
	if w3["type"] != "session.commentary.append" || w3["delegation_id"] != "item_del_1" || w3["content"] != "The order shipped today." {
		t.Fatalf("commentary wire = %v", w3)
	}
	// Duplicate final result is fenced.
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "item_del_1", Name: ClientDelegationToolName, Output: json.RawMessage(`{"content":"duplicate"}`)},
	}); err == nil {
		t.Fatal("duplicate final result accepted")
	}

	// 2. Delegation 2 answered with arbitrary JSON object falls back to JSON text commentary.
	nextEvent(t, s, realtime.EventToolCall)
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "item_del_2", Name: ClientDelegationToolName, Output: json.RawMessage(`{"status":"confirmed"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	w4 := wrote(t, f, 4)
	if w4["type"] != "session.commentary.append" || w4["delegation_id"] != "item_del_2" || w4["content"] != `{"status":"confirmed"}` {
		t.Fatalf("raw json commentary wire = %v", w4)
	}

	// 3. Delegation 3 answered with instructions mode.
	nextEvent(t, s, realtime.EventToolCall)
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "item_del_3", Name: ClientDelegationToolName, Output: json.RawMessage(`{"mode":"instructions","content":"Politely decline."}`)},
	}); err != nil {
		t.Fatal(err)
	}
	w5 := wrote(t, f, 5)
	if w5["type"] != "session.instructions.append" || w5["delegation_id"] != "item_del_3" || w5["content"] != "Politely decline." {
		t.Fatalf("instructions wire = %v", w5)
	}
}

func TestResponsesDelegationLifecycle(t *testing.T) {
	f := fake(
		startedDefault,
		`{"type":"session.delegation.created","event_id":"ed1","delegation":{"id":"item_r1","type":"delegation","target":"responses","response_id":"resp_1"}}`,
		`{"type":"response.event","event_id":"re1","delegation_id":"item_r1","event":{"type":"response.created","response":{"id":"resp_1"}}}`,
		`{"type":"response.event","event_id":"re2","delegation_id":"item_r1","event":{"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Boston\"}"}}}`,
		`{"type":"response.event","event_id":"re3","delegation_id":"item_r1","event":{"type":"response.output_item.done","item":{"id":"fc_2","type":"function_call","call_id":"call_2","name":"raw_lookup","arguments":"{\"id\":42}"}}}`,
		`{"type":"response.event","event_id":"re4","delegation_id":"item_r1","event":{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":120,"input_tokens_details":{"cached_tokens":20,"cache_write_tokens":10},"output_tokens":30,"output_tokens_details":{"reasoning_tokens":8}}}}}`,
		`{"type":"response.event","event_id":"re5","delegation_id":"item_r2","event":{"type":"response.created","response":{"id":"resp_2"}}}`,
		`{"type":"response.event","event_id":"re6","delegation_id":"item_r2","event":{"type":"response.output_item.done","item":{"id":"fc_3","type":"function_call","call_id":"call_3","name":"get_weather","arguments":"{\"city\":\"NYC\"}"}}}`,
		`{"type":"response.event","event_id":"re7","delegation_id":"item_r2","event":{"type":"response.cancelled","response":{"id":"resp_2","status":"cancelled"}}}`,
		`{"type":"response.event","event_id":"re8","delegation_id":"item_r3","event":{"type":"response.created","response":{"id":"resp_3"}}}`,
		`{"type":"response.event","event_id":"re9","delegation_id":"item_r3","event":{"type":"response.failed","response":{"id":"resp_3","status":"failed","error":{"code":"server_error","message":"backend failed"}}}}`,
	)
	s, _, _ := connectFake(t, f, realtime.Config{
		Tools: []tool.Definition{{
			Name:   "get_weather",
			Schema: json.RawMessage(`{"type":"object"}`),
		}},
	}, Options{
		Delegation: &DelegationOptions{
			Type: DelegationTypeResponses,
			Responses: &ResponsesDelegation{
				Model: "gpt-6-luna",
				Tools: []map[string]any{
					{"type": "function", "name": "raw_lookup", "parameters": map[string]any{"type": "object"}},
				},
			},
		},
	})

	started := nextEvent(t, s, realtime.EventResponseStarted)
	if started.ResponseID != "resp_1" || started.ItemID != "item_r1" {
		t.Fatalf("started = %+v", started)
	}
	tc1 := nextEvent(t, s, realtime.EventToolCall)
	if tc1.ToolCall.ID != "call_1" || tc1.ToolCall.Name != "get_weather" || string(tc1.ToolCall.Arguments) != `{"city":"Boston"}` {
		t.Fatalf("tc1 = %+v", tc1)
	}
	tc2 := nextEvent(t, s, realtime.EventToolCall)
	if tc2.ToolCall.ID != "call_2" || tc2.ToolCall.Name != "raw_lookup" || string(tc2.ToolCall.Arguments) != `{"id":42}` {
		t.Fatalf("tc2 = %+v", tc2)
	}

	// CommandRespond blocked until all pending calls are answered.
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err == nil {
		t.Fatal("CommandRespond allowed with pending tool calls")
	}

	// Return both function results.
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "call_1", Name: "get_weather", Output: json.RawMessage(`{"temp":"68F"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	item1 := wrote(t, f, 1)
	if item1["type"] != "response.item.create" {
		t.Fatalf("item1 = %v", item1)
	}
	inner1 := item1["item"].(map[string]any)
	if inner1["type"] != "function_call_output" || inner1["call_id"] != "call_1" || inner1["output"] != `{"temp":"68F"}` {
		t.Fatalf("inner1 = %v", inner1)
	}
	// Still one pending call, so CommandRespond must fail.
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err == nil {
		t.Fatal("CommandRespond allowed while call_2 still pending")
	}

	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "call_2", Name: "raw_lookup", Output: json.RawMessage(`{"ok":true}`)},
	}); err != nil {
		t.Fatal(err)
	}
	// Duplicate call_2 rejected.
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "call_2", Name: "raw_lookup", Output: json.RawMessage(`{"ok":true}`)},
	}); err == nil {
		t.Fatal("duplicate tool result accepted")
	}

	// Continue response.
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err != nil {
		t.Fatal(err)
	}
	cont := wrote(t, f, 3)
	if cont["type"] != "response.create" {
		t.Fatalf("cont = %v", cont)
	}
	// Duplicate response.create rejected while request in flight.
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err == nil {
		t.Fatal("duplicate CommandRespond accepted")
	}

	// response.completed emits EventUsage then EventResponseCompleted.
	usageEv := nextEvent(t, s, realtime.EventUsage)
	if usageEv.Usage.InputTokens != 90 || usageEv.Usage.CacheReadInputTokens != 20 ||
		usageEv.Usage.CacheCreationInputTokens != 10 || usageEv.Usage.OutputTokens != 30 ||
		usageEv.Usage.ReasoningTokens != 8 {
		t.Fatalf("usage = %+v", usageEv.Usage)
	}
	compEv := nextEvent(t, s, realtime.EventResponseCompleted)
	if compEv.ResponseID != "resp_1" {
		t.Fatalf("comp = %+v", compEv)
	}
	// The continuation response.create queued while resp_1 was open is still
	// pending until resp_2 starts; reject a duplicate CommandRespond here.
	if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandRespond}); err == nil {
		t.Fatal("duplicate CommandRespond accepted after prior response completed before queued response started")
	}

	// Cancelled response cancels its owned tool calls.
	nextEvent(t, s, realtime.EventResponseStarted)
	nextEvent(t, s, realtime.EventToolCall)
	canceled := nextEvent(t, s, realtime.EventToolCanceled)
	if len(canceled.CanceledCallIDs) != 1 || canceled.CanceledCallIDs[0] != "call_3" {
		t.Fatalf("canceled = %+v", canceled)
	}
	nextEvent(t, s, realtime.EventResponseCompleted)
	if err := s.Send(context.Background(), realtime.Command{
		Kind:       realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{CallID: "call_3", Name: "get_weather", Output: json.RawMessage(`{}`)},
	}); err == nil {
		t.Fatal("canceled call result accepted")
	}

	// Failed response emits EventError then EventResponseCompleted.
	nextEvent(t, s, realtime.EventResponseStarted)
	errEv := nextEvent(t, s, realtime.EventError)
	if errEv.Error.Category != realtime.ErrorProvider || errEv.Error.Code != "server_error" {
		t.Fatalf("errEv = %+v", errEv)
	}
	nextEvent(t, s, realtime.EventResponseCompleted)
}

func TestResponsesRejectsUndeclaredToolAndPendingLimit(t *testing.T) {
	f := fake(
		startedDefault,
		`{"type":"response.event","delegation_id":"d1","event":{"type":"response.output_item.done","item":{"type":"function_call","call_id":"c1","name":"undeclared","arguments":"{}"}}}`,
	)
	s, _, _ := connectFake(t, f, realtime.Config{}, Options{
		Delegation: &DelegationOptions{
			Type:      DelegationTypeResponses,
			Responses: &ResponsesDelegation{Model: "gpt-6-luna"},
		},
	})
	_, err := s.Receive(context.Background())
	var re *realtime.Error
	if !errors.As(err, &re) || re.Category != realtime.ErrorProtocol {
		t.Fatalf("undeclared tool err = %v, want ErrorProtocol", err)
	}

	// MaxPendingTools overflow in client mode.
	msgs := []string{startedDefault}
	for i := 0; i <= realtime.MaxPendingTools; i++ {
		msgs = append(msgs, fmt.Sprintf(`{"type":"session.delegation.created","delegation":{"id":"del_%d","type":"delegation","target":"client"}}`, i))
	}
	fLim := fake(msgs...)
	sLim, _, _ := connectFake(t, fLim, realtime.Config{}, Options{})
	for i := 0; i < realtime.MaxPendingTools; i++ {
		nextEvent(t, sLim, realtime.EventToolCall)
	}
	_, err = sLim.Receive(context.Background())
	if !errors.As(err, &re) || re.Category != realtime.ErrorProtocol {
		t.Fatalf("overflow err = %v, want ErrorProtocol", err)
	}
}

func TestUnsupportedCommandsErrorEventsAndIgnoredEvents(t *testing.T) {
	longMsg := strings.Repeat("x", 1500)
	f := fake(
		startedDefault,
		`{"type":"session.usage.updated","usage":{"seconds":12}}`,
		`{"type":"session.thinking.appended","client_event_id":"evt_1","start_ms":100,"end_ms":200}`,
		`{"type":"session.updated","session":{"id":"sess_123"}}`,
		`{"type":"some.future.event","payload":{"ok":true}}`,
		fmt.Sprintf(`{"type":"error","event_id":"e1","error":{"type":"invalid_request_error","code":"immutable_field_update","message":%q}}`, longMsg),
	)
	s, _, _ := connectFake(t, f, realtime.Config{}, Options{})

	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9}
	for name, cmd := range map[string]realtime.Command{
		"video":     {Kind: realtime.CommandVideo, Video: &realtime.VideoFrame{Data: jpeg, MIMEType: "image/jpeg"}},
		"audio_end": {Kind: realtime.CommandAudioEnd},
		"interrupt": {Kind: realtime.CommandInterrupt},
	} {
		err := s.Send(context.Background(), cmd)
		var re *realtime.Error
		if !errors.As(err, &re) || re.Category != realtime.ErrorUnsupported {
			t.Errorf("%s: got %v, want ErrorUnsupported", name, err)
		}
	}

	// Informational events are skipped; error event arrives cleanly with truncated message.
	ev := nextEvent(t, s, realtime.EventError)
	if ev.Error.Category != realtime.ErrorProvider || ev.Error.Code != "immutable_field_update" || ev.Error.Cause == nil || len(ev.Error.Cause.Error()) != 1024 {
		t.Fatalf("error event = %+v (len=%d)", ev.Error, len(ev.Error.Cause.Error()))
	}
}

func TestSessionClosedDrainsQueuedEventsBeforeEOF(t *testing.T) {
	t.Run("multi-chunk audio then session.closed", func(t *testing.T) {
		bigPCM := make([]byte, realtime.MaxAudioBytes+8)
		f := fake(
			startedDefault,
			`{"type":"session.output_audio.delta","delta":"`+base64.StdEncoding.EncodeToString(bigPCM)+`"}`,
			`{"type":"session.closed","reason":"close_requested","usage":{"seconds":5}}`,
		)
		s, _, _ := connectFake(t, f, realtime.Config{}, Options{})
		nextEvent(t, s, realtime.EventAudio)
		nextEvent(t, s, realtime.EventAudio)
		if _, err := s.Receive(context.Background()); err != io.EOF {
			t.Fatalf("after session.closed got %v, want io.EOF", err)
		}
		if _, err := s.Receive(context.Background()); err != realtime.ErrClosed {
			t.Fatalf("after EOF got %v, want ErrClosed", err)
		}
		// Only session.start was written; no redundant session.close after server already sent session.closed.
		if f.writeCount() != 1 {
			t.Fatalf("writes = %d, want 1", f.writeCount())
		}
	})

	t.Run("open response completes before EOF on session.closed", func(t *testing.T) {
		f := fake(
			startedDefault,
			`{"type":"response.event","delegation_id":"d1","event":{"type":"response.created","response":{"id":"resp_open"}}}`,
			`{"type":"session.closed","reason":"expired","usage":{"seconds":30}}`,
		)
		s, _, _ := connectFake(t, f, realtime.Config{}, Options{
			Delegation: &DelegationOptions{
				Type:      DelegationTypeResponses,
				Responses: &ResponsesDelegation{Model: "gpt-6-luna"},
			},
		})
		nextEvent(t, s, realtime.EventResponseStarted)
		comp := nextEvent(t, s, realtime.EventResponseCompleted)
		if comp.ResponseID != "resp_open" {
			t.Fatalf("comp = %+v", comp)
		}
		// Send after session.closed (while eof is set) fails with ErrClosed.
		if err := s.Send(context.Background(), realtime.Command{Kind: realtime.CommandText, Text: "late"}); err != realtime.ErrClosed {
			t.Fatalf("Send after session.closed = %v, want ErrClosed", err)
		}
		if _, err := s.Receive(context.Background()); err != io.EOF {
			t.Fatalf("after drained completion got %v, want io.EOF", err)
		}
	})
}

type blockedWriteConn struct {
	*fakeConn
	started chan struct{}
}

func (b *blockedWriteConn) Write(ctx context.Context, data []byte) error {
	// Let session.start succeed, then block on the next write.
	if b.fakeConn.writeCount() == 0 {
		return b.fakeConn.Write(ctx, data)
	}
	close(b.started)
	select {
	case <-b.done:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

type gatedWriteConn struct {
	*fakeConn
	started chan struct{}
	release chan struct{}
}

func (g *gatedWriteConn) Write(ctx context.Context, data []byte) error {
	// Let session.start succeed, pause only on the first post-setup write.
	if g.fakeConn.writeCount() != 1 {
		return g.fakeConn.Write(ctx, data)
	}
	close(g.started)
	select {
	case <-g.release:
		return g.fakeConn.Write(ctx, data)
	case <-g.done:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestCloseSendsSessionCloseAndUnblocksWriter(t *testing.T) {
	t.Run("normal close writes session.close once", func(t *testing.T) {
		f := fake(startedDefault)
		s, _, _ := connectFake(t, f, realtime.Config{}, Options{})
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if f.writeCount() != 2 {
			t.Fatalf("writes = %d, want 2 (session.start + session.close)", f.writeCount())
		}
		closeMsg := wrote(t, f, 1)
		if closeMsg["type"] != "session.close" {
			t.Fatalf("closeMsg = %v", closeMsg)
		}
	})

	t.Run("close waits for brief in-flight write and still sends session.close", func(t *testing.T) {
		gw := &gatedWriteConn{
			fakeConn: fake(startedDefault),
			started:  make(chan struct{}),
			release:  make(chan struct{}),
		}
		c, err := New(Config{
			APIKey: "sk-test",
			Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
				return gw, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.Connect(context.Background(), realtime.Config{})
		if err != nil {
			t.Fatal(err)
		}
		sendDone := make(chan error, 1)
		go func() {
			sendDone <- s.Send(context.Background(), realtime.Command{Kind: realtime.CommandText, Text: "in-flight"})
		}()
		<-gw.started
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- s.Close()
		}()
		// Release the in-flight write well before closeWriteTimeout expires.
		time.Sleep(10 * time.Millisecond)
		close(gw.release)
		if err := <-sendDone; err != nil {
			t.Fatalf("in-flight send err = %v", err)
		}
		if err := <-closeDone; err != nil {
			t.Fatalf("close err = %v", err)
		}
		if gw.writeCount() != 3 {
			t.Fatalf("writes = %d, want 3 (session.start + thinking.append + session.close)", gw.writeCount())
		}
		closeMsg := wrote(t, gw.fakeConn, 2)
		if closeMsg["type"] != "session.close" {
			t.Fatalf("closeMsg = %v, want session.close", closeMsg)
		}
	})

	t.Run("close unblocks blocked writer without deadlock", func(t *testing.T) {
		bw := &blockedWriteConn{fakeConn: fake(startedDefault), started: make(chan struct{})}
		c, err := New(Config{
			APIKey: "sk-test",
			Dial: func(context.Context, string, http.Header, *http.Client) (realtime.Connection, error) {
				return bw, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.Connect(context.Background(), realtime.Config{})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- s.Send(context.Background(), realtime.Command{Kind: realtime.CommandText, Text: "blocked"})
		}()
		<-bw.started
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err == nil {
			t.Fatal("blocked writer succeeded after Close")
		}
	})
}
