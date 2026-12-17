// Package realtime describes live model connections. It does not capture devices,
// execute tools, own durable conversations, or establish what a listener heard.
package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

type Client interface {
	Connect(context.Context, Config) (Session, error)
}
type Session interface {
	Info() SessionInfo
	Send(context.Context, Command) error
	Receive(context.Context) (Event, error)
	Close() error
}
type Config struct {
	Model, Instructions, Voice string
	Tools                      []tool.Definition
	InputFormat, OutputFormat  content.AudioFormat
	// History seeds the conversation with earlier text before the caller
	// speaks. Connect sends it after setup and before returning, and it
	// asks for no model response. Connect does not wait for Grok to accept
	// each item: a rejected item arrives later as an EventError.
	History []HistoryItem
	// MaxTools and MaxInstructionBytes bound Tools and Instructions. Zero
	// means DefaultMaxTools and DefaultMaxInstructionBytes.
	MaxTools, MaxInstructionBytes int
}

// HistoryItem is one earlier line of the conversation, said by the user or
// the assistant. It is text only.
type HistoryItem struct {
	Speaker Speaker
	Text    string
}
type SessionInfo struct {
	Provider, Model, SessionID                  string
	InputFormat, OutputFormat                   content.AudioFormat
	NeedsResponseAfterTools, PlaybackTruncation bool
}
type AudioFrame struct {
	Data   []byte
	Format content.AudioFormat
}

// VideoFrame is one still video or screen frame sent to a live session.
// MIMEType must be "image/jpeg". StreamID optionally distinguishes multiple
// video streams, such as a camera and a screen share.
type VideoFrame struct {
	Data     []byte
	MIMEType string
	StreamID string
}
type ToolCall struct {
	ID, Name  string
	Arguments json.RawMessage
}
type ToolResult struct {
	CallID, Name string
	Output       json.RawMessage
}
type PlaybackPosition struct {
	ResponseID, ItemID string
	ContentIndex       int
	PlayedSamples      int64
}
type CommandKind string

const (
	CommandAudio      CommandKind = "audio"
	CommandVideo      CommandKind = "video"
	CommandText       CommandKind = "text"
	CommandToolResult CommandKind = "tool_result"
	CommandRespond    CommandKind = "respond"
	CommandAudioEnd   CommandKind = "audio_end"
	CommandInterrupt  CommandKind = "interrupt"
)

type Command struct {
	Kind       CommandKind
	Audio      *AudioFrame
	Video      *VideoFrame
	Text       string
	ToolResult *ToolResult
	Playback   *PlaybackPosition
}
type Speaker string

const (
	SpeakerUser      Speaker = "user"
	SpeakerAssistant Speaker = "assistant"
)

type TranscriptMode string

const (
	TranscriptModeDelta   TranscriptMode = "delta"
	TranscriptModeReplace TranscriptMode = "replace"
)

type Transcript struct {
	Speaker Speaker
	Text    string
	Mode    TranscriptMode
	Final   bool
}
type EventKind string

const (
	EventAudio      EventKind = "audio"
	EventTranscript EventKind = "transcript"
	// EventSpeechStarted reports that the user began speaking. It arrives on
	// every speech start, so a client that plays audio should stop playback
	// here: audio from a finished response may still be playing.
	EventSpeechStarted EventKind = "speech_started"
	EventSpeechStopped EventKind = "speech_stopped"
	// EventInterrupted reports that the provider cut off a response still in
	// progress. It does not arrive for a response that already completed.
	EventInterrupted       EventKind = "interrupted"
	EventToolCall          EventKind = "tool_call"
	EventToolCanceled      EventKind = "tool_canceled"
	EventResponseStarted   EventKind = "response_started"
	EventResponseCompleted EventKind = "response_completed"
	EventUsage             EventKind = "usage"
	EventError             EventKind = "error"
)

type Event struct {
	Kind                   EventKind
	ID, ResponseID, ItemID string
	Audio                  *AudioFrame
	Transcript             *Transcript
	ToolCall               *ToolCall
	CanceledCallIDs        []string
	Usage                  *llm.Usage
	Error                  *Error
}
type ErrorCategory string

const (
	ErrorInvalidRequest ErrorCategory = "invalid_request"
	ErrorUnsupported    ErrorCategory = "unsupported"
	ErrorAuthentication ErrorCategory = "authentication"
	ErrorRateLimited    ErrorCategory = "rate_limited"
	ErrorProvider       ErrorCategory = "provider"
	ErrorCanceled       ErrorCategory = "canceled"
	ErrorTransport      ErrorCategory = "transport"
	ErrorProtocol       ErrorCategory = "protocol"
)

type Error struct {
	Category ErrorCategory
	Code     string
	Cause    error
}

func (e *Error) Error() string {
	msg := "realtime: " + string(e.Category)
	if e.Code != "" {
		msg += " (" + e.Code + ")"
	}
	if e.Cause != nil {
		msg += ": " + e.Cause.Error()
	}
	return msg
}
func (e *Error) Unwrap() error          { return e.Cause }
func Fail(category ErrorCategory) error { return &Error{Category: category} }

// Failf is Fail with a cause saying which check failed, so a caller's log
// can tell one protocol failure from another.
func Failf(category ErrorCategory, format string, args ...any) error {
	return &Error{Category: category, Cause: fmt.Errorf(format, args...)}
}

// Connection is the bounded JSON transport seam. Implementations must support
// one reader and serialized writes, and Close must unblock an outstanding read.
type Connection interface {
	Read(context.Context) ([]byte, error)
	Write(context.Context, []byte) error
	Close() error
}
type DialFunc func(context.Context, string, http.Header, *http.Client) (Connection, error)

// MaxAudioBytes bounds one audio frame either way: about 5.5 s of 24 kHz
// PCM16 mono. Providers' own chunks fit (Grok's run about 69 KB), and a
// larger one is split rather than refused.
const MaxAudioBytes = 256 * 1024

// MaxVideoBytes bounds one JPEG video frame so its base64 encoding fits
// comfortably within MaxMessageBytes.
const MaxVideoBytes = 1024 * 1024

// MaxMessageBytes bounds one wire message either way. A setup message with
// DefaultMaxTools ordinary tools and DefaultMaxInstructionBytes of
// instructions fits; History goes in messages of its own.
const MaxMessageBytes = 2 * 1024 * 1024
const MaxToolBytes = 64 * 1024

// MaxPendingTools bounds tool calls awaiting results at once, not the tools a
// session declares; Config.MaxTools bounds those.
const MaxPendingTools = 32

// DefaultMaxTools and DefaultMaxInstructionBytes apply when the matching
// Config field is zero. They fit an assistant with many tools and a long
// prompt.
const DefaultMaxTools = 128
const DefaultMaxInstructionBytes = 256 * 1024

// MaxHistoryBytes bounds the total text of Config.History.
const MaxHistoryBytes = 256 * 1024

func (c Config) Validate() error {
	maxTools, maxInstructions := c.MaxTools, c.MaxInstructionBytes
	if maxTools == 0 {
		maxTools = DefaultMaxTools
	}
	if maxInstructions == 0 {
		maxInstructions = DefaultMaxInstructionBytes
	}
	if maxTools < 0 || maxInstructions < 0 {
		return Failf(ErrorInvalidRequest, "negative limit")
	}
	if len(c.Tools) > maxTools {
		return Failf(ErrorInvalidRequest, "%d tools, over the limit of %d", len(c.Tools), maxTools)
	}
	if len(c.Instructions) > maxInstructions {
		return Failf(ErrorInvalidRequest, "instructions are %d bytes, over the limit of %d", len(c.Instructions), maxInstructions)
	}
	if len(c.Voice) > 256 {
		return Fail(ErrorInvalidRequest)
	}
	total := 0
	for i, h := range c.History {
		if h.Speaker != SpeakerUser && h.Speaker != SpeakerAssistant {
			return Failf(ErrorInvalidRequest, "history item %d has speaker %q", i, h.Speaker)
		}
		if h.Text == "" {
			return Failf(ErrorInvalidRequest, "history item %d has no text", i)
		}
		total += len(h.Text)
	}
	if total > MaxHistoryBytes {
		return Failf(ErrorInvalidRequest, "history is %d bytes, over the limit of %d", total, MaxHistoryBytes)
	}
	names := map[string]bool{}
	for _, t := range c.Tools {
		if t.ProviderTool != nil {
			return Fail(ErrorUnsupported)
		}
		var schema map[string]any
		if t.Name == "" || len(t.Name) > 256 || len(t.Description) > MaxToolBytes || names[t.Name] || len(t.Schema) > MaxToolBytes || json.Unmarshal(t.Schema, &schema) != nil || schema["type"] != "object" {
			return Fail(ErrorInvalidRequest)
		}
		names[t.Name] = true
	}
	return nil
}
func (c Command) Validate(format content.AudioFormat) error {
	if c.Playback != nil {
		return Fail(ErrorUnsupported)
	}
	count := 0
	if c.Audio != nil {
		count++
	}
	if c.Video != nil {
		count++
	}
	if c.Text != "" {
		count++
	}
	if c.ToolResult != nil {
		count++
	}
	switch c.Kind {
	case CommandAudio:
		if count != 1 || c.Audio == nil || len(c.Audio.Data) == 0 || len(c.Audio.Data) > MaxAudioBytes || len(c.Audio.Data)%2 != 0 || c.Audio.Format != format {
			return Fail(ErrorInvalidRequest)
		}
	case CommandVideo:
		if count != 1 || c.Video == nil || len(c.Video.Data) == 0 || len(c.Video.Data) > MaxVideoBytes || c.Video.MIMEType != "image/jpeg" || len(c.Video.StreamID) > 256 {
			return Fail(ErrorInvalidRequest)
		}
	case CommandText:
		if count != 1 || c.Text == "" || len(c.Text) > MaxToolBytes {
			return Fail(ErrorInvalidRequest)
		}
	case CommandToolResult:
		if count != 1 || c.ToolResult == nil || c.ToolResult.CallID == "" || len(c.ToolResult.Output) > MaxToolBytes {
			return Fail(ErrorInvalidRequest)
		}
		var obj map[string]any
		if json.Unmarshal(c.ToolResult.Output, &obj) != nil || obj == nil {
			return Fail(ErrorInvalidRequest)
		}
	case CommandRespond, CommandAudioEnd, CommandInterrupt:
		if count != 0 {
			return Fail(ErrorInvalidRequest)
		}
	default:
		return Fail(ErrorUnsupported)
	}
	return nil
}

var ErrClosed = errors.New("realtime: closed")
