package llm

import "time"

// Defaults for HTTPRetries fields left zero.
const (
	// DefaultHTTPRetriesMax is how many times a failed call is sent again.
	DefaultHTTPRetriesMax = 3
	// DefaultHTTPRetriesInitialDelay is the wait before the first resend,
	// before jitter.
	DefaultHTTPRetriesInitialDelay = time.Second
	// DefaultHTTPRetriesMaxDelay caps each wait.
	DefaultHTTPRetriesMaxDelay = 30 * time.Second
)

// HTTPRetries controls how a model client resends a failed HTTP model call
// within one Send. A call is sent again only while no delta has reached the
// call's Sink, and only after a dropped connection, a response-start timeout,
// or an HTTP 429, 500, 502, 503, 504, 520, or 529 that is not a spent quota.
// Waits grow exponentially with jitter and honor a provider's Retry-After.
// The zero value uses the defaults; negative delays fail construction.
type HTTPRetries struct {
	// Max is how many times a failed call is sent again. Zero means
	// DefaultHTTPRetriesMax; negative turns retries off.
	Max int
	// InitialDelay is the wait before the first resend, before jitter. Each
	// later wait doubles it. Zero means DefaultHTTPRetriesInitialDelay.
	InitialDelay time.Duration
	// MaxDelay caps each wait, including a provider's Retry-After. Zero
	// means DefaultHTTPRetriesMaxDelay.
	MaxDelay time.Duration
	// DisableRateLimitRetries returns a 429 at once, so a caller that
	// rotates API keys can switch keys without waiting.
	DisableRateLimitRetries bool
}
