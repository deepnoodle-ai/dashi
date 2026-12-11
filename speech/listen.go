package speech

import (
	"context"
	"errors"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
)

// MaxListenFrameBytes bounds one frame given to ListenSession.Send: about
// 1.4 s of 24 kHz PCM16 mono.
const MaxListenFrameBytes = 64 << 10

// Listener recognizes speech from a live stream of audio frames.
type Listener interface {
	// Listen validates in before any network work, then connects. Ending ctx
	// closes the session.
	Listen(ctx context.Context, in ListenInput) (ListenSession, error)
}

// ListenInput describes one live recognition session. Language and Prompt
// follow the batch rules in TranscribeInput.
type ListenInput struct {
	Model string `json:"model"`
	// Language is empty to detect the language, or an ISO 639-1 code.
	Language string `json:"language,omitempty"`
	// Prompt is a free-text hint, such as the topic or expected terms.
	Prompt string `json:"prompt,omitempty"`
	// Vocabulary lists words and phrases the recognizer should favor.
	Vocabulary []string `json:"vocabulary,omitempty"`
	// Format describes the raw frames Send takes. Adapters list the formats
	// they accept; the caller resamples.
	Format content.AudioFormat `json:"format"`
}

// Validate checks provider-independent input shape, not model support.
func (in ListenInput) Validate() error {
	if in.Model == "" {
		return errors.New("speech: listen requires a model")
	}
	return in.Format.Validate()
}

// ListenSession is one live recognition stream. Send and Receive may run on
// different goroutines; Send is not called concurrently with itself.
type ListenSession interface {
	// Info describes the session. It does not change.
	Info() ListenInfo
	// Send queues one frame in Info().Format: 1 to MaxListenFrameBytes
	// bytes and a whole number of samples. It refuses any other frame with
	// ErrorInvalidRequest, and the session goes on. It blocks only while
	// 1 s of audio or more is already queued.
	Send(ctx context.Context, pcm []byte) error
	// Finish says no more audio comes. The session cuts the last utterance
	// and delivers every outstanding final, then one usage event, then done.
	Finish(ctx context.Context) error
	// Receive returns the next event. After done it returns io.EOF.
	Receive(ctx context.Context) (ListenEvent, error)
	// Close ends the session. It is safe to call at any time and more than
	// once.
	Close() error
}

// ListenInfo is fixed for the session.
type ListenInfo struct {
	Provider string `json:"provider"`
	// Model is the model in ListenInput.
	Model string `json:"model"`
	// Format is the frame format Send takes.
	Format content.AudioFormat `json:"format"`
	// Origin uses the same Scope as a batch TranscriptionSummary: endpoint
	// plus key hash.
	Origin content.Origin `json:"origin"`
}

// ListenEventKind names what a ListenEvent reports.
type ListenEventKind string

const (
	// ListenEventPartial carries the utterance's whole text so far. A
	// consumer replaces the previous partial, never appends to it.
	ListenEventPartial ListenEventKind = "partial"
	// ListenEventFinal carries the utterance's text. Finals arrive in
	// utterance order, and no partial follows its utterance's final.
	ListenEventFinal ListenEventKind = "final"
	// ListenEventSpeechStarted reports that the provider heard speech begin
	// in the utterance being cut.
	ListenEventSpeechStarted ListenEventKind = "speech_started"
	// ListenEventSpeechStopped reports that the provider heard that speech
	// end.
	ListenEventSpeechStopped ListenEventKind = "speech_stopped"
	// ListenEventUsage arrives once, after Finish and the last final.
	ListenEventUsage ListenEventKind = "usage"
	// ListenEventDone is the last event. Receive returns io.EOF after it.
	ListenEventDone ListenEventKind = "done"
)

// ListenEvent is one event of a ListenSession.
type ListenEvent struct {
	Kind ListenEventKind `json:"kind"`
	// Utterance numbers the provider's cuts of the audio (at pauses) 0, 1,
	// 2 … in the order the audio was cut. It is not a TimestampSegment.
	Utterance int `json:"utterance"`
	// Text is the whole text so far for a partial, and the text for a final.
	Text string `json:"text,omitempty"`
	// Failed marks a final the provider could not transcribe. Text then
	// holds the last partial text, if any, which may be incomplete.
	Failed bool `json:"failed,omitempty"`
	// Usage is set on the usage event only.
	Usage *ListenUsage `json:"usage,omitempty"`
}

// ListenUsage measures one session.
type ListenUsage struct {
	// AudioSeconds is the audio sent, computed from bytes and Format.
	AudioSeconds float64 `json:"audio_seconds"`
	// ProviderTokens is the token usage the provider reported, or nil when it
	// reported none it could read.
	ProviderTokens *llm.Usage `json:"provider_tokens,omitempty"`
	// ProviderAudioSeconds is the audio the provider reported billing, for
	// models priced by duration; zero when it reported tokens or nothing.
	ProviderAudioSeconds float64 `json:"provider_audio_seconds,omitempty"`
}
