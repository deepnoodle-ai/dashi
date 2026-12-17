// Package geminilive implements native Gemini Live audio conversations
// (Connect) and live speech recognition (Listen) without coupling the
// application to the optional batch Gemini SDK module.
package geminilive

import (
	"errors"
	"net/http"
	"time"

	"github.com/deepnoodle-ai/dashi/internal/realtimewire"
	"github.com/deepnoodle-ai/dashi/realtime"
	"golang.org/x/oauth2"
)

// DefaultModel is the Live model on the Gemini Developer API.
// DefaultVertexModel is the default on Vertex AI. Connect uses the
// destination's default when realtime.Config.Model is empty; the Gemini API
// accepts gemini-live-1, gemini-live-duplex-1, gemini-4-live, and
// gemini-3.8-live, and Vertex accepts gemini-live-1 and gemini-3.8-live.
//
// gemini-live-duplex-1 connects over the Live Interactions WebSocket API
// (DefaultLiveInteractionsEndpoint) instead of BidiGenerateContent. Over
// WebSockets, callers must stream continuous 16 kHz PCM audio (or zero-PCM
// silence chunks every 100-500 ms during pauses) so full-duplex inference does
// not stall or hit Google's 60-second idle timeout.
const (
	DefaultModel       = "gemini-live-1"
	DefaultVertexModel = "gemini-3.8-live"
)

const (
	DefaultEndpoint                 = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	DefaultLiveInteractionsEndpoint = realtimewire.DefaultLiveInteractionsEndpoint
)

// Config chooses the destination. Without Vertex, the client uses the Gemini
// Developer API with APIKey, or GEMINI_API_KEY or GOOGLE_API_KEY at the
// default endpoint.
type Config struct {
	APIKey, Endpoint string
	Client           *http.Client
	Dial             realtime.DialFunc
	// Vertex selects Gemini Live on Vertex AI. APIKey must then be empty.
	Vertex *VertexConfig
	// ListenSettle overrides how long Listen waits after stream end and
	// the last final before closing the take. Zero uses the default (350 ms).
	ListenSettle time.Duration
}

// VertexConfig names a Google Cloud project and location and the source of
// its OAuth access tokens, such as google.DefaultTokenSource with the
// cloud-platform scope. Connect takes one token per connection and never
// logs it; a failure reports only the OAuth error code. Token takes no
// context, so the token source must bound its own fetch time. The model must
// be available to the project in that location. Gemini Transcribe runs only
// in the us and eu multi-regions, so Listen, like gemini.NewTranscription,
// uses "us" for "global" and us-* regions and "eu" for europe-* regions, and
// refuses other locations; Connect uses Location as given.
type VertexConfig struct {
	Project, Location string
	TokenSource       oauth2.TokenSource
}

type Client struct {
	*realtimewire.Client
	listenSettle time.Duration
}

func New(config Config) (*Client, error) {
	if config.ListenSettle < 0 {
		return nil, errors.New("geminilive: ListenSettle must not be negative")
	}
	wire := realtimewire.Config{APIKey: config.APIKey, Endpoint: config.Endpoint, Client: config.Client, Dial: config.Dial}
	var c *realtimewire.Client
	var e error
	if config.Vertex != nil {
		c, e = realtimewire.NewVertex(wire, realtimewire.Vertex{Project: config.Vertex.Project, Location: config.Vertex.Location, TokenSource: config.Vertex.TokenSource})
	} else {
		c, e = realtimewire.New(wire, true)
	}
	if e != nil {
		return nil, e
	}
	return &Client{Client: c, listenSettle: config.ListenSettle}, nil
}
