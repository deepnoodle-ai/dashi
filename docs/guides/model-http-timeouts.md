# Model HTTP timeouts and retries

Set timeouts when constructing a supported HTTP model client. A response-start
bound prevents a request from waiting indefinitely for headers; a stream-idle
bound stops a body read when no bytes arrive; a total bound caps the whole
call, including an active stream and any resends.

```go
total := 20 * time.Minute
client, err := responses.New(responses.Config{
    Timeouts: llm.HTTPTimeouts{
        ResponseStart: 30 * time.Second,
        StreamIdle:    90 * time.Second,
        Total:         &total,
    },
})
```

| Model client | Timeout and retry support |
| --- | --- |
| OpenAI Responses, Chat Completions, Anthropic Messages | Direct |
| Grok, Meta, DeepInfra, Mistral, OpenRouter, Ollama, Bedrock | Forwarded to the client they wrap |
| Gemini and Vertex AI (GenerateContent and Interactions) | Direct |
| Image/video clients and application-defined `llm.Client` | Not covered by these options |

`ResponseStart` runs from sending the request through response headers,
including connect, TLS, request upload, and provider wait; it cannot identify
which phase stalled. `StreamIdle` applies only to streaming model responses,
while blocked in a raw body read. SSE comments and heartbeat bytes reset it;
application processing time between reads does not consume it. Both apply to
each request sent. `Total` spans the whole `Send`: every request, its response
body, and the waits between resends. Zero phase durations disable those
bounds, and negative values fail construction.

With `Total == nil`, Dashi uses its existing five-minute default when
`Config.Client` is nil. A supplied `http.Client` keeps its own `Timeout`
instead, which applies to each request sent. A positive `Total` adds a Dashi
bound; an explicit zero removes the Dashi default but cannot disable a
supplied client's timeout. The earliest
caller context, Turn deadline, Dashi timer, or supplied-client timeout wins.
Only Dashi-owned expiries carry precise `llm.Error.Reason` values:
`ReasonResponseStartTimeout`, `ReasonStreamIdleTimeout`, and
`ReasonCallTimeout`. A supplied client's shorter timeout remains a transport
error without a guessed Dashi reason.

Custom `http.RoundTripper` implementations must return from sending and
unblock response-body reads when the request context is canceled. Dashi cannot
enforce a bound while a custom transport ignores cancellation in a blocked
operation.

On a failed stream, any received text, content, and usage remain provisional.
A `dashi.Runner` stores them on the finished model call and records the typed
reason in `ModelFact.ErrorReason`, beside the original error text. A failure
from an `llm.Error` also records its `ErrorCategory`, `HTTPStatus`,
`Retryable`, and `RetryAfter`, so a host can schedule a retry at the step's
`At` plus `RetryAfter` without parsing text. The Turn may stop `result_unknown` because
a timeout cannot prove that a provider never received the request or ran a
provider tool. The application's `Limits.Deadline` is a separate Turn limit; a
host context cancellation keeps its existing interruption or cancellation
behavior.

## Retries

A model client sends a failed request again within the same `Send`, so one
dropped connection does not fail a Turn. It resends only while no delta has
reached the call's `Sink`, after:

- a transport failure, such as a refused dial, a TLS error, or a connection
  reset before or after response headers, and a `ReasonResponseStartTimeout`;
- HTTP 429, 500, 502, 503, 504, 520, or 529, unless the provider's code says
  the quota or spend limit is used up (`insufficient_quota` and similar).

It never resends after any other 4xx, a protocol error, a stream-idle or total
timeout, once the caller's context ends, or after a failure before dispatch
such as a missing key. A supplied client's own `Timeout` is resent like other
network timeouts. A transport failure leaves it unknown whether the provider ran
the request, so when the request offers a provider tool not annotated
read-only or idempotent, such as an MCP connector or code execution, that
failure is returned instead; an explicit 429 or 5xx is still resent.

```go
client, err := messages.New(messages.Config{
    Retries: llm.HTTPRetries{
        Max:          5,                // resends after the first request; negative turns them off
        InitialDelay: 500 * time.Millisecond,
        MaxDelay:     20 * time.Second, // also caps a provider's Retry-After
        // DisableRateLimitRetries returns a 429 at once, to switch API keys.
    },
})
```

The zero value resends up to 3 times. Waits double from `InitialDelay` (1s),
are jittered, honor a longer `Retry-After`, and are capped at `MaxDelay`
(30s). A wait that would pass the context's deadline or `Total` returns the
last error at once. Only the last request's result and error are returned;
earlier failures are not recorded in Turn facts or spend. A transport supplied
in `Config.Client` must not retry on its own.
