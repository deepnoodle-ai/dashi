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
    // BaseURL is https, or http only for a loopback host (see Rules).
    BaseURL string
    // TranscriptionsPath is appended to BaseURL. Default "/audio/transcriptions".
    TranscriptionsPath string
    // Token returns the bearer credential for one Send. It is called on
    // every Send, so a rotating token never goes stale. It must be safe
    // for concurrent calls, because Client is. Nil means no Authorization
    // header (a local server). APIKey must be empty when Endpoint is set.
    Token func(context.Context) (string, error)
    // Identity names the credential for request scoping without exposing
    // it (e.g. "mobius:org_123"). Required when Token is set. Scope is a
    // hash of BaseURL, TranscriptionsPath and Identity, never the token,
    // so a rotated token keeps the same scope.
    Identity string
    // Models is the only recognition evidence for this endpoint. The
    // caller owns these claims (Owner is the caller, Method usually
    // EvidenceDocumentation or EvidenceLiveProbe). Each entry must have
    // Recognition set and Evidence.Endpoint equal to BaseURL, or New
    // refuses the Config.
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
- **BaseURL.** `New` parses it once and refuses it unless:
  - the scheme is `https`, or `http` with a host that is the literal
    `localhost` or an IP literal where `netip.Addr.IsLoopback()` is true.
    No DNS lookup is made, so `http://localhost.example.com` and
    `http://10.0.0.5` are refused;
  - it has no userinfo, query or fragment.
- **Scope and binding.** `Summary().Origin.Scope` is
  `sha256(json([BaseURL, TranscriptionsPath, Identity]))`. With the public
  endpoint it stays the hash of the endpoint and key. With `Endpoint` set,
  the scope check replaces today's `r.client != c` pointer check in
  `SendTranscription`. Send accepts a prepared request from any `Client`
  with the same scope, such as one rebuilt from the same config. It refuses
  any other request with `ErrorInvalidRequest` before `Token` is called.
  Without `Endpoint`, the pointer check stays as it is. So two orgs on one BaseURL never share a scope,
  and `sameFileScope` never accepts one org's file reference for another.
- **Models.** With `Endpoint` set, `ModelInfo` answers only from `Models`,
  never from the built-in public-endpoint evidence. `PrepareTranscription`
  gates on `Models` instead of the hard-coded model name, and a model not
  listed is refused with `ErrorUnsupported`.
- **Credential gate.** With `Endpoint` set, Send checks for `Token`, not
  `apiKey`. A nil `Token` sends with no `Authorization` header. A set
  `Token` sends `Authorization: Bearer <token>`. Without `Endpoint`, the
  `apiKey` gate and header are unchanged.
- **Token errors.** A `Token` error, or an empty token string, fails Send
  before any HTTP request. It returns `Category: ErrorAuthentication`,
  `RemoteOutcomeUnknown: false`, and the `Token` error as `Cause`. Callers
  know nothing was sent, so a retry is safe.
- **Error mapping.** A 4xx response keeps `Status` and, when the body has
  one, the provider's error `Code`. Mobius Cloud's envelope gives
  `token_expired`, `desktop_scope_forbidden` and `insufficient_credits`, and
  callers branch on those. No retries are added: Send stays one attempt.
- **Summary.** `Summary().Origin` and `ModelInfo.Evidence.Endpoint` report
  the endpoint's BaseURL. Neither carries the token.
- **Redirects** stay refused, as today.

## Acceptance

1. An `Example` test points the adapter at an `httptest` server with
   `Endpoint`, a rotating `Token` and one `ModelInfo`, then prepares and
   sends a WAV. It asserts the path, the bearer of the second token after
   rotation, the multipart body byte-equal to the public-endpoint fixture,
   and `ModelInfo.Evidence.Endpoint` equal to the custom BaseURL.
2. Refused by `New` or before dispatch: `APIKey` set together with
   `Endpoint`; `Token` set with an empty `Identity`; `http://10.0.0.5`,
   `http://localhost.example.com`, and a BaseURL with userinfo, query or
   fragment; a `Models` entry whose `Evidence.Endpoint` is not BaseURL; a
   model missing from `Models`; synthesis.
3. `OPENAI_API_KEY` set in the environment has no effect with `Endpoint`
   (test with `t.Setenv`).
4. Two clients with the same BaseURL and different `Identity` have
   different `Origin.Scope`. A request prepared by one is refused by the
   other with no HTTP call. A request prepared by one `Client` sends from a
   second `Client` built from the same config, whose `Token` returns a
   rotated token, and the server sees the rotated token.
5. A `Token` error, and a `Token` that returns `""`, make no HTTP call and
   return `ErrorAuthentication` with `RemoteOutcomeUnknown` false. A 401
   body with `code` surfaces `Status` 401 and the code.
6. An `Endpoint` with `http://127.0.0.1` and a nil `Token` sends to an
   `httptest` server with no `Authorization` header.
7. Public-endpoint fixtures are unchanged.

## Later

Streaming recognition (`Recognizer.Listen`, per the
[media and speech proposal](media-and-speech-proposal.md)) is separate. When
it lands, the same `Endpoint` shape should serve an OpenAI-compatible
realtime transcription socket, which Mobius Cloud will relay.
