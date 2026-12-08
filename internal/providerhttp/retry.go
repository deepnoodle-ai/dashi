package providerhttp

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/deepnoodle-ai/dashi/internal/tooldef"
	"github.com/deepnoodle-ai/dashi/llm"
)

// CallPolicy is the part of a model client's HTTP policy that spans one whole
// Send: the total bound and resends. Per-request bounds stay with Post and
// TimeoutTransport.
type CallPolicy struct {
	// Timeouts supplies Total; see callTotal for its defaults.
	Timeouts llm.HTTPTimeouts
	// Retries is the resend policy; zero fields mean the defaults.
	Retries llm.HTTPRetries
	// Supplied reports that the application supplied the http.Client. With a
	// nil Total, that client keeps its own total behavior.
	Supplied bool
}

// CallPolicy returns the Send-level policy this client was built with.
func (c Client) CallPolicy() CallPolicy {
	return CallPolicy{
		Timeouts: c.timeouts,
		Retries:  c.retries,
		Supplied: c.HTTP != nil,
	}
}

// Retry runs send for call under the client's CallPolicy. See
// CallPolicy.Retry.
func (c Client) Retry(
	ctx context.Context,
	call llm.Call,
	send func(context.Context, llm.Call) (llm.Result, error),
) (llm.Result, error) {
	return c.CallPolicy().Retry(ctx, call, send)
}

// Retry runs send, which performs one dispatch of call, and sends the call
// again after a transient failure. A model client wraps its whole Send in it
// exactly once; adapters that delegate to such a client must not wrap again.
//
// One Total timer bounds every try and the waits between them, and carries
// the same cause as before, so an expiry still reports ReasonCallTimeout.
// Complete and Expired stop it, so a late expiry cannot fail a call that
// completed in time.
//
// A call is sent again only while no delta has reached call.Sink, and only
// after a transport failure without a Dashi timeout reason, a response-start
// timeout, or an HTTP status that shouldRetry accepts (a 429 only without
// DisableRateLimitRetries). It is never sent again after a protocol error, a
// stream-idle or total timeout, after the caller's context ends, or after a
// failure known not to have been sent, such as a missing key. A supplied
// http.Client's own Timeout applies to each try, so it is resent like any
// other network timeout; Total bounds them all.
//
// A transport failure leaves it unknown whether the provider ran the request.
// When the request offers a provider tool not annotated read-only or
// idempotent, such as an MCP connector or code execution, the provider may
// already have run it, so such a failure is returned rather than resent, as
// resume does (design decision 10). An explicit HTTP rejection is still
// resent.
//
// Waits grow from InitialDelay by doubling, are jittered into [d/2, d], and
// honor a longer Retry-After; each is capped at MaxDelay. A wait that would
// pass the context's deadline or the Total returns the last error at once.
// Failed tries are not recorded: their results are discarded, and the last
// try's result and error are returned.
func (p CallPolicy) Retry(
	ctx context.Context,
	call llm.Call,
	send func(context.Context, llm.Call) (llm.Result, error),
) (llm.Result, error) {
	retries := resolveRetries(p.Retries)
	ctx, total := startSendTotal(ctx, callTotal(p.Timeouts, p.Supplied))
	defer total.end()
	sink, delivered := call.Sink, false
	call.Sink = func(d llm.Delta) {
		delivered = true
		if sink != nil {
			sink(d)
		}
	}
	for n := 0; ; n++ {
		result, err := send(ctx, call)
		if err == nil || delivered || n >= retries.Max || ctx.Err() != nil ||
			!retryable(err, retries, call.Request) {
			return result, err
		}
		if !pause(ctx, total.deadline, retryWait(retries, n, err)) {
			return result, err
		}
	}
}

// ValidRetries reports whether every delay in retries is nonnegative.
func ValidRetries(retries llm.HTTPRetries) bool {
	return retries.InitialDelay >= 0 && retries.MaxDelay >= 0
}

// resolveRetries fills zero fields with defaults and turns a negative Max
// into no resends.
func resolveRetries(r llm.HTTPRetries) llm.HTTPRetries {
	switch {
	case r.Max == 0:
		r.Max = llm.DefaultHTTPRetriesMax
	case r.Max < 0:
		r.Max = 0
	}
	if r.InitialDelay == 0 {
		r.InitialDelay = llm.DefaultHTTPRetriesInitialDelay
	}
	if r.MaxDelay == 0 {
		r.MaxDelay = llm.DefaultHTTPRetriesMaxDelay
	}
	return r
}

// retryable reports whether err is a transient failure worth sending again.
func retryable(err error, r llm.HTTPRetries, request llm.Request) bool {
	failure, ok := errors.AsType[*llm.Error](err)
	if !ok || failure.SendStatus == llm.SendStatusNotSent {
		return false
	}
	if failure.Status != 0 {
		if failure.Status == http.StatusTooManyRequests &&
			r.DisableRateLimitRetries {
			return false
		}
		return shouldRetry(failure.Status, failure.Code)
	}
	if failure.Category != llm.ErrorTransport {
		return false
	}
	// Retry checks the caller's context itself. Network timeouts such as a
	// dial or TLS handshake timeout also match context.DeadlineExceeded, so
	// the error alone cannot tell them from the caller's deadline.
	if failure.Reason != "" && failure.Reason != llm.ReasonResponseStartTimeout {
		return false
	}
	return !tooldef.UnsafeProviderTool(request.Input().Tools)
}

// retryWait is the jittered exponential wait before resend n+1, raised to
// the provider's Retry-After and capped at MaxDelay.
func retryWait(r llm.HTTPRetries, n int, err error) time.Duration {
	wait := r.MaxDelay
	if n < 32 {
		if d := r.InitialDelay << n; d > 0 && d < wait {
			wait = d
		}
	}
	wait = wait/2 + rand.N(wait/2+1)
	if failure, ok := errors.AsType[*llm.Error](err); ok &&
		failure.RetryAfter > wait {
		wait = failure.RetryAfter
	}
	return min(wait, r.MaxDelay)
}

// pause waits for d, reporting false at once when the wait would pass ctx's
// deadline or the Total deadline, and early when ctx ends.
func pause(ctx context.Context, deadline time.Time, d time.Duration) bool {
	end := time.Now().Add(d)
	if limit, ok := ctx.Deadline(); ok && end.After(limit) {
		return false
	}
	if !deadline.IsZero() && end.After(deadline) {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// sendTotalKey marks a context whose Total timer belongs to Retry, so bound
// does not start one per request.
type sendTotalKey struct{}

// sendTotal is one Send's Total timer. A nil timer means no Dashi total.
type sendTotal struct {
	timer    *timeoutTimer
	cancel   context.CancelCauseFunc
	deadline time.Time
}

func startSendTotal(
	ctx context.Context,
	total time.Duration,
) (context.Context, *sendTotal) {
	ctx, cancel := context.WithCancelCause(ctx)
	t := &sendTotal{cancel: cancel}
	if total > 0 {
		t.timer = startTimeout(total, cancel, callTotalCause)
		t.deadline = time.Now().Add(total)
	}
	return context.WithValue(ctx, sendTotalKey{}, t), t
}

// stop ends the timer without canceling the context, as Complete needs.
func (t *sendTotal) stop() {
	if t.timer != nil {
		t.timer.stop()
	}
}

// end stops the timer and releases the context once Send returns.
func (t *sendTotal) end() {
	t.stop()
	t.cancel(nil)
}
