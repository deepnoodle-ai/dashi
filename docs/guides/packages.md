# Packages

This guide lists Dashi's foundation packages and how they depend on each
other.

## Foundation packages

- `dashi`: Agents, runners, identified turn records, an acknowledged
  recorder, and the execution loop.
- `content`: Shared text, media, resources, citations, and replay origins.
- `money`: Exact monetary amounts in nano-units, shared by prices, charges,
  and budgets.
- `model`: Shared model identity, capability support, and evidence.
- `tool`: Definitions, calls, outputs, execution outcomes, and typed functions.
- `workspace`: Coding tools for one directory (read, search, edit, shell) and an
  approval policy for them.
- `llm`: Model references, requests, preparation, results, streaming, and
  usage.
- `media`: Image, video, and non-speech audio values, preparation, results, and
  video jobs.
- `speech`: Recognition and synthesis values and capability descriptions.
- `filerecorder`: A durable recorder that keeps each turn in an append-only
  file, shared safely by processes on one machine (Unix only).
- `dashitest`: A conformance suite for host recorders and a fault-injecting
  recorder for recovery tests.
- `feed`: Serves a turn to live readers: committed steps from the record with
  the runner's live previews merged in place.
- `session`: A conversation of many turns on a `dashi.Runner`: turn numbers,
  history, the carried agent, queued and steered input, and compaction.
- `compaction`: Shortens a long history with a summary: a `Compactor` that
  starts a session's compaction turns, and that a host with its own turns uses
  with `Compactor.StartIfNeeded` and `dashi.BuildHistory`.
- `catalog`: Documented capabilities, limits, and prices for known models at
  public provider endpoints, as embedded JSON.

## Provider packages

- `providers/anthropic/messages`: Anthropic Messages API format.
- `providers/openai/responses`: OpenAI Responses API format.
- `providers/openai/completions`: Chat Completions format.
- `providers/openai/images`: OpenAI image generation and editing.
- `providers/google/gemini`: Gemini API and Vertex GenerateContent via Google's
  Go SDK (`gemini.New`), and Gemini chat on the Interactions API with raw
  HTTP (`gemini.NewInteractions`). This is a separate module; add it with
  `go get github.com/deepnoodle-ai/dashi/providers/google/gemini`.
- `providers/bedrock`: Amazon Bedrock's OpenAI-compatible Responses endpoint,
  authenticated with a Bedrock API key or AWS SigV4 through the AWS SDK. This
  is a separate module; add it with
  `go get github.com/deepnoodle-ai/dashi/providers/bedrock`.
- `mcp`: Tools from local and remote MCP servers as a `tool.Toolset`, with
  approval for project servers. This is a separate module; add it with
  `go get github.com/deepnoodle-ai/dashi/mcp`. See [MCP](mcp.md).
- `decide`: Decision models, through the Decide library, in hooks and tools:
  `decide/contextrank`, `decide/listtool`,
  `decide/toolcheck` ([checks on tool calls](hooks.md#decision-model-checks)),
  and `decide/turnwatch`. They are part of the root module.
- `providers/grok/imagine`: xAI image generation and editing, and video jobs.
- `providers/deepinfra`, `mistral`, `openrouter`: configured Chat Completions
  destinations.
- `providers/grok`, `meta`: configured Responses destinations.
- `providers/ollama`: configured Anthropic-compatible Messages destination.

## Dependency direction

Providers → `catalog` → `llm` → `tool` → `content`; `llm`, `media`, and
`speech` share `model` identity and evidence. Shared content, model, and money
depend only on the standard library; `money` is a leaf so that `tool` can
report exact charges without importing `llm`. The root agent loop depends on
`llm` and `tool`. `session`, `feed`, `filerecorder`, and `dashitest` build on
the root package, and the root package imports none of them; `filerecorder`
and `dashitest` also import `session`, whose recorder capabilities they
implement and check. Session storage remains an optional future adapter.

The Google adapter depends on `google.golang.org/genai` and gRPC, so it is its
own module and the root module does not require them. The Bedrock adapter is
its own module for the same reason: it depends on the AWS SDK for credentials
and signing. The other providers use only the standard library and stay in the
root module.

## Media and speech status

Media has provider clients for Gemini image generation/editing, Veo video
jobs on Vertex AI (`gemini.NewVertexVideoJobs`), xAI image generation/editing
and video jobs, and OpenAI image generation/editing. The clients prepare exact
JSON or multipart request bodies before sending. A video submission records an
accepted, rejected, or unknown result; an unknown result must be checked with
the provider before any retry.

Vertex Veo returns the video inside the finished job, so a succeeded
`PollVideo` carries the bytes: persist the `media.Job`, not the poll, and store
the bytes once from `FetchVideo`'s result. Each fetched video has a
`media.Result.VideoUsage` entry measured from the MP4: the video track's
length (not rounded; the host chooses how to bill partial seconds), frame
size, resolution tier, and whether it has an audio track. A video Dashi
cannot measure has no entry; bill it from the recorded request. The entry
describes the file as produced, not what was requested or what Google
charged; when billing policy needs it, compare it with the request, for
example to bill the lower of the two or to flag a mismatch. Veo is
documented only in `us-central1`; set `Location` if your environment names
another region. Dashi sends its own ADC token only to Vertex AI hosts; a
custom endpoint elsewhere needs a `Client`. Audio is on by default; `media.VideoSettings.DisableAudio` asks for a silent
video. The `veo-3.1-fast-generate-001` model info allows 4k, but Google's
model page omits it and nobody has tested it.

`speech` defines values and capabilities, batch recognition and synthesis, and
streaming recognition (`speech.Listener`). OpenAI implements all three; see
[batch speech](batch-speech.md) and [streaming speech](streaming-speech.md).

See [media implementation](../../design/media-provider-implementation.md) for
supported routes and current limits.
