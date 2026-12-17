package realtimewire

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/realtime"
	"github.com/deepnoodle-ai/dashi/tool"
)

func connectDuplex(t *testing.T, f *fakeConn, cfg realtime.Config) (realtime.Session, string) {
	t.Helper()
	var dialedURL string
	cfg.Model = "gemini-live-duplex-1"
	client, err := New(Config{
		APIKey: "fake",
		Dial: func(_ context.Context, u string, _ http.Header, _ *http.Client) (realtime.Connection, error) {
			dialedURL = u
			return f, nil
		},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	s, err := client.Connect(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, dialedURL
}

func TestDuplexSetupHistoryToolsAndEndpoint(t *testing.T) {
	f := fake(`{"event_type":"interaction.created","interaction_id":"v1_sess_123"}`)
	s, dialedURL := connectDuplex(t, f, realtime.Config{
		Instructions: "Be concise.",
		Voice:        "Fola",
		Tools: []tool.Definition{{
			Name:        "get_weather",
			Description: "Look up weather.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		}},
		History: []realtime.HistoryItem{
			{Speaker: realtime.SpeakerUser, Text: "My color is teal."},
			{Speaker: realtime.SpeakerAssistant, Text: "Noted."},
		},
	})
	if dialedURL != DefaultLiveInteractionsEndpoint {
		t.Fatalf("dialed %q, want %q", dialedURL, DefaultLiveInteractionsEndpoint)
	}
	info := s.Info()
	if info.Model != "gemini-live-duplex-1" || info.SessionID != "v1_sess_123" || info.Provider != "google" {
		t.Fatalf("info = %+v", info)
	}
	create := wrote(t, f, 0)
	if create["event_type"] != "interaction.create" ||
		create["model"] != "gemini-live-duplex-1" ||
		create["store"] != false ||
		create["system_instruction"] != "Be concise." ||
		create["input_mode"] != "silent" {
		t.Fatalf("create = %v", create)
	}
	inputSteps, ok := create["input"].([]any)
	if !ok || len(inputSteps) != 2 {
		t.Fatalf("input steps = %v", create["input"])
	}
	step0 := inputSteps[0].(map[string]any)
	step1 := inputSteps[1].(map[string]any)
	if step0["type"] != "user_input" || step1["type"] != "model_output" {
		t.Fatalf("step types = %v, %v", step0["type"], step1["type"])
	}
}

func TestDuplexCommandsAudioVideoToolsAndUnsupported(t *testing.T) {
	f := fake(
		`{"event_type":"interaction.created","interaction_id":"v1_sess_1"}`,
		`{"event_type":"function_call","call_id":"call_1","name":"get_weather","arguments":{"city":"Boston"}}`,
	)
	s, _ := connectDuplex(t, f, realtime.Config{
		Tools: []tool.Definition{{
			Name:   "get_weather",
			Schema: json.RawMessage(`{"type":"object"}`),
		}},
	})

	// Audio -> input.audio.append.
	pcm := []byte{1, 2, 3, 4}
	if err := s.Send(context.Background(), realtime.Command{
		Kind:  realtime.CommandAudio,
		Audio: &realtime.AudioFrame{Data: pcm, Format: content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	audioMsg := wrote(t, f, 1)
	if audioMsg["event_type"] != "input.audio.append" || audioMsg["data"] != base64.StdEncoding.EncodeToString(pcm) {
		t.Fatalf("audio wire = %v", audioMsg)
	}

	// Video -> input.video.append with stream_id.
	jpeg := []byte{0xff, 0xd8, 0xff, 0xd9}
	if err := s.Send(context.Background(), realtime.Command{
		Kind:  realtime.CommandVideo,
		Video: &realtime.VideoFrame{Data: jpeg, MIMEType: "image/jpeg", StreamID: "screen"},
	}); err != nil {
		t.Fatal(err)
	}
	videoMsg := wrote(t, f, 2)
	if videoMsg["event_type"] != "input.video.append" ||
		videoMsg["mime_type"] != "image/jpeg" ||
		videoMsg["stream_id"] != "screen" ||
		videoMsg["data"] != base64.StdEncoding.EncodeToString(jpeg) {
		t.Fatalf("video wire = %v", videoMsg)
	}

	// Tool call -> function_result.
	ev, err := s.Receive(context.Background())
	if err != nil || ev.Kind != realtime.EventToolCall || ev.ToolCall.ID != "call_1" || ev.ToolCall.Name != "get_weather" {
		t.Fatalf("tool call event = %+v, %v", ev, err)
	}
	if err := s.Send(context.Background(), realtime.Command{
		Kind: realtime.CommandToolResult,
		ToolResult: &realtime.ToolResult{
			CallID: "call_1",
			Name:   "get_weather",
			Output: json.RawMessage(`{"temp":"68F"}`),
		},
	}); err != nil {
		t.Fatal(err)
	}
	resMsg := wrote(t, f, 3)
	if resMsg["event_type"] != "function_result" || resMsg["call_id"] != "call_1" || resMsg["name"] != "get_weather" || resMsg["is_error"] != false {
		t.Fatalf("tool result wire = %v", resMsg)
	}

	// Unsupported commands on duplex fail before writing.
	for name, cmd := range map[string]realtime.Command{
		"text":      {Kind: realtime.CommandText, Text: "hi"},
		"audio_end": {Kind: realtime.CommandAudioEnd},
		"respond":   {Kind: realtime.CommandRespond},
		"interrupt": {Kind: realtime.CommandInterrupt},
	} {
		err := s.Send(context.Background(), cmd)
		var re *realtime.Error
		if !errors.As(err, &re) || re.Category != realtime.ErrorUnsupported {
			t.Errorf("%s: got %v, want ErrorUnsupported", name, err)
		}
	}

	// Close sends interaction.complete before closing the socket.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	completeMsg := wrote(t, f, 4)
	if completeMsg["event_type"] != "interaction.complete" {
		t.Fatalf("close wire = %v", completeMsg)
	}
}

func TestDuplexAudioOverlappingTranscriptsAndLifecycle(t *testing.T) {
	chunk := base64.StdEncoding.EncodeToString([]byte{10, 20, 30, 40})
	f := fake(
		`{"event_type":"interaction.created","interaction_id":"v1_sess_2"}`,
		`{"event_type":"output.audio.start","stream_id":"aud_1"}`,
		`{"event_type":"output.audio.append","stream_id":"aud_1","data":"`+chunk+`"}`,
		`{"event_type":"output.transcript.start","transcript_id":"tr_m1","source":"model"}`,
		`{"event_type":"output.transcript.start","transcript_id":"tr_u1","source":"user"}`,
		`{"event_type":"output.transcript.delta","transcript_id":"tr_m1","transcription_type":"interim","text":"ignored"}`,
		`{"event_type":"output.transcript.delta","transcript_id":"tr_m1","transcription_type":"final","text":"Hello"}`,
		`{"event_type":"output.transcript.delta","transcript_id":"tr_u1","transcription_type":"final","text":"Yeah"}`,
		`{"event_type":"output.transcript.stop","transcript_id":"tr_u1"}`,
		`{"event_type":"output.transcript.stop","transcript_id":"tr_m1"}`,
		`{"event_type":"output.audio.stop","stream_id":"aud_1"}`,
		`{"event_type":"interaction.completed"}`,
	)
	s, _ := connectDuplex(t, f, realtime.Config{})

	wantKinds := []realtime.EventKind{
		realtime.EventResponseStarted,
		realtime.EventAudio,
		realtime.EventTranscript, // model "Hello"
		realtime.EventTranscript, // user "Yeah"
		realtime.EventTranscript, // user final
		realtime.EventTranscript, // model final
		realtime.EventResponseCompleted,
	}
	var got []realtime.Event
	for range wantKinds {
		ev, err := s.Receive(context.Background())
		if err != nil {
			t.Fatalf("event %d: %v", len(got), err)
		}
		got = append(got, ev)
	}
	for i, want := range wantKinds {
		if got[i].Kind != want {
			t.Fatalf("event %d kind = %s, want %s", i, got[i].Kind, want)
		}
	}
	if got[2].Transcript.Speaker != realtime.SpeakerAssistant || got[2].Transcript.Text != "Hello" || got[2].ItemID != "tr_m1" {
		t.Fatalf("model transcript = %+v", got[2])
	}
	if got[3].Transcript.Speaker != realtime.SpeakerUser || got[3].Transcript.Text != "Yeah" || got[3].ItemID != "tr_u1" {
		t.Fatalf("user transcript = %+v", got[3])
	}
	if !got[4].Transcript.Final || got[4].Transcript.Speaker != realtime.SpeakerUser {
		t.Fatalf("user final = %+v", got[4])
	}
	if !got[5].Transcript.Final || got[5].Transcript.Speaker != realtime.SpeakerAssistant {
		t.Fatalf("model final = %+v", got[5])
	}
	if _, err := s.Receive(context.Background()); err != io.EOF {
		t.Fatalf("after interaction.completed got %v, want io.EOF", err)
	}
}

func TestDuplexCompletedDeliversOpenResponseBeforeEOF(t *testing.T) {
	chunk := base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4})
	f := fake(
		`{"event_type":"interaction.created","interaction_id":"v1_sess_3"}`,
		`{"event_type":"output.audio.append","stream_id":"aud_1","mime_type":"audio/pcm;rate=24000","data":"`+chunk+`"}`,
		`{"event_type":"interaction.completed"}`,
	)
	s, _ := connectDuplex(t, f, realtime.Config{})
	for _, want := range []realtime.EventKind{
		realtime.EventResponseStarted,
		realtime.EventAudio,
		realtime.EventResponseCompleted,
	} {
		ev, err := s.Receive(context.Background())
		if err != nil || ev.Kind != want {
			t.Fatalf("got (%v, %v), want %s", ev.Kind, err, want)
		}
	}
	if _, err := s.Receive(context.Background()); err != io.EOF {
		t.Fatalf("got %v, want io.EOF", err)
	}
}

func TestDuplexReconnectionClosesSessionAndRejectsBadAudioMIME(t *testing.T) {
	f := fake(
		`{"event_type":"interaction.created","interaction_id":"v1_sess_4"}`,
		`{"event_type":"interaction.requires_reconnection"}`,
	)
	s, _ := connectDuplex(t, f, realtime.Config{})
	_, err := s.Receive(context.Background())
	var re *realtime.Error
	if !errors.As(err, &re) || re.Category != realtime.ErrorTransport || re.Code != "requires_reconnection" {
		t.Fatalf("reconnection error = %v", err)
	}
	if _, err := s.Receive(context.Background()); err != realtime.ErrClosed {
		t.Fatalf("after reconnection got %v, want ErrClosed", err)
	}

	fBad := fake(
		`{"event_type":"interaction.created","interaction_id":"v1_sess_5"}`,
		`{"event_type":"output.audio.start","stream_id":"aud_1","mime_type":"audio/pcm;rate=16000"}`,
	)
	sBad, _ := connectDuplex(t, fBad, realtime.Config{})
	_, err = sBad.Receive(context.Background())
	if !errors.As(err, &re) || re.Category != realtime.ErrorProtocol {
		t.Fatalf("bad mime error = %v", err)
	}
}
