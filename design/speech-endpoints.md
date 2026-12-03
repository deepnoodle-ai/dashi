# OpenAI-compatible speech endpoints

| Field | Value |
| --- | --- |
| Status | Draft, 2026-12-03 |
| Roadmap | [Item 8, speech transport](remaining-work.md): "other providers" |
| Consumers | Mobius Developer dictation (`mobius-developer` `docs/design/dictation.md`), Mobius Cloud (`mobius-cloud` `docs/design/desktop-dictation.md`), later a local whisper.cpp server |

## Problem

`providers/openai/speech` can call only `https://api.openai.com/v1`, with a
fixed API key, falling back to `OPENAI_API_KEY`. Two consumers need the same
wire shape somewhere else:

- **Mobius Developer → Mobius Cloud.** Mobius Cloud serves an
  OpenAI-compatible transcription endpoint. The desktop authenticates with a
  short-lived desktop access token that rotates every 15 minutes, so a fixed
  key doesn't fit.
- **Mobius Developer → a local whisper.cpp server** (later). It is an
  OpenAI-compatible transcription endpoint on loopback, with no credential.

Writing a client for each would duplicate the multipart preparation, the
WAV/MP3 sniffing, the bounded response parsing and the error mapping that
the adapter already gets right.

## Proposal

Extend the existing adapter's `Config`. Add no new package.

```go
type Config struct {
    APIKey string
    Client *http.Client

    // Endpoint, when set, replaces the public OpenAI endpoint. The adapter
    // then never reads OPENAI_API_KEY, and claims no model support of its
    // own: Models is the only evidence it uses.
    Endpoint *Endpoint
}

type Endpoint struct {
    // BaseURL is https, or http only for a loopback host.
    BaseURL string
    // TranscriptionsPath is appended to BaseURL. Default "/audio/transcriptions".
    TranscriptionsPath string
    // Token returns the bearer credential for one Send. It is called on
    // every Send, so a rotating token never goes stale. Nil means no
    // Authorization header (a local server). APIKey must be empty when
    // Endpoint is set.
    Token func(context.Context) (string, error)
    // Identity names the credential for request scoping without exposing
    // it (e.g. "mobius:org_123"). A prepared request is bound to
    // BaseURL+Identity, not to a token value, so a rotated token still
    // sends it.
    Identity string
    // Models scopes recognition evidence to this endpoint. The caller owns
    // these claims (Owner is the caller, Method usually
    // EvidenceDocumentation or EvidenceLiveProbe). Prepare refuses a model
    // not listed.
    Models []speech.ModelInfo
}
```

Rules:

- **Transcription only for now.** With `Endpoint` set,
  `PrepareSynthesis` refuses with an unsupported error until someone
  qualifies synthesis at a custom endpoint.
- **No environment fallback.** With `Endpoint` set, `APIKey` must be empty
  and the environment is never read. Without `Endpoint`, behavior is
  unchanged.
- **Token errors.** A `Token` error fails Send before any bytes are
  written. That is reported as a credential error, distinct from transport
  uncertainty, so callers know it's safe to retry.
- **Error mapping.** A 4xx response keeps `Status` and, when the body has
  one, the provider's error `Code`. Mobius Cloud's envelope gives
  `token_expired`, `desktop_scope_forbidden` and `insufficient_credits`, and
  callers branch on those. No retries are added: Send stays one attempt.
- **Summary.** `Summary().Origin` reports the endpoint's base URL and
  `Identity`, never the token.
- **Redirects** stay refused, as today.

## Acceptance

1. An `Example` test points the adapter at an `httptest` server with
   `Endpoint`, a rotating `Token` and one `ModelInfo`, then prepares and
   sends a WAV. It asserts the path, the bearer of the second token after
   rotation, and the multipart body equal to the public-endpoint fixture
   except for the host.
2. Refused before dispatch: `APIKey` set together with `Endpoint`; a
   non-loopback `http` base; a model missing from `Models`; synthesis.
3. `OPENAI_API_KEY` set in the environment has no effect with `Endpoint`
   (test with `t.Setenv`).
4. A request prepared under one token sends under a rotated one (same
   `Identity`), and is refused by a client with a different `Identity`.
5. A `Token` error makes no HTTP call. A 401 body with `code` surfaces
   `Status` 401 and the code.
6. Public-endpoint fixtures are unchanged.

## Later

Streaming recognition (`Recognizer.Listen`, per the
[media and speech proposal](media-and-speech-proposal.md)) is separate. When
it lands, the same `Endpoint` shape should serve an OpenAI-compatible
realtime transcription socket, which Mobius Cloud will relay.
