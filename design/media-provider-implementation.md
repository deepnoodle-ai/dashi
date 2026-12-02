# Image and video provider routes

Status: adapter, model review, and selected live Gemini routes, 2026-09-27.
This implements dedicated and provider tool routes from
[media and speech](media-and-speech-proposal.md).

## Scope and shape

`media.ImageClient` separates offline `PrepareImage` from one `SendImage` call.
`media.VideoCallClient` does the same for synchronous video output.
`media.VideoJobClient` separates offline `PrepareVideo`, one `SubmitVideo`
attempt, `PollVideo`, and `FetchVideo`. Each provider has a separately
constructed media client; existing `llm.Client` implementations stay scoped to
model calls. Current documented routes include:

| Provider | Image | Video |
| --- | --- | --- |
| OpenAI | [Images API](https://developers.openai.com/api/docs/guides/image-generation) with GPT Image 2.6 Sunburst/Flare (GIF and SVG output, `Complexity`), markup-guided edits on 2.5 and 2.6, and earlier GPT Image models; Responses image generation provider tool | [Videos API shut down](https://developers.openai.com/api/docs/deprecations) September 24, 2026 |
| Grok | [Imagine 2.0](https://docs.x.ai/developers/model-capabilities/images/generation) and 1.0 generate/edit; Responses [image generation provider tool](https://docs.x.ai/developers/tools/image-generation) | [Imagine Video 1.5, 1.5 Lite, and classic](https://docs.x.ai/developers/model-capabilities/video/generation) generation, edit, and extension jobs |
| Meta | [Muse Image 1.0](https://dev.meta.ai/docs/image-generation) generate and edit (up to 10 images, no mask); size sets only the aspect ratio | None served |
| Gemini | [Nano Banana](https://aistudio.google.com/docs/image-generation), including Nano Banana 2.1, via Interactions, plus GenerateContent; Imagen shut down 2026-08-17 | [Omni 1.2 Flash](https://aistudio.google.com/docs/omni) inline calls and URI-delivered jobs, 3 to 15 s, with first and last frames, reference images and videos, edit, and extension; [Veo 3.1 on Vertex AI](https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/veo/3-1-generate) jobs (`NewVertexVideoJobs`); the Gemini API serves no Veo model since 2026-10-22 |

`VideoInput` names each input's role: `SourceVideo` (edit or extend),
`FirstFrame`, `LastFrame`, `ReferenceImages`, and `ReferenceVideos`. Omni
takes each of them, but not frames together with references, which it could
not tell apart. Omni edits by resending the source video, not by chaining
interactions ([design note](../docs/design/omni-interaction-chaining.md)).
Vertex Veo sends a first frame with an optional last frame, up to three
reference images, or a source video to extend by 7 s, as inline bytes or
`gs://` URLs ([design](../docs/design/vertex-veo.md)). Grok supports scoped
Files IDs as inputs and optional
[provider-side output storage](https://docs.x.ai/developers/model-capabilities/imagine/files/outputs).
Retired models (DALL-E, GPT Image 1.x, Imagen, Veo on the Gemini API, Vertex
Veo 2 and 3.0) are rejected before any request. xAI serves the retired
`grok-imagine-image-quality` and `-pro` with Imagine 2.0, and Google serves
`gemini-omni-1.1-flash` with `gemini-omni-1.2-flash` from 2026-12-03, so Dashi
sends them and records a model adjustment.

Preparation snapshots the caller's input, effective settings, exact JSON or
multipart body, content type, destination scope, model evidence, typed provider
options, and any unknown capability claims explicitly allowed. It may hold
substantial bytes. Adapters validate supported input forms and bound large
local payloads. They never fetch an input URL or provider file implicitly.
The host records the snapshot before dispatch and decides durable storage for
generated output.
Provider-stored files and public URLs are recorded per generated block, with
their own lifetimes and partial failures; they do not become host artifacts.
Provider usage is retained as raw JSON. `Result.VideoUsage` is the first
shared billing unit: per video, the video track's length, frame size,
resolution tier, and audio track, measured from the file because Vertex
Veo states none of them ([Vertex Veo](../docs/prds/vertex-veo.md)).

Video submission returns accepted, rejected, or unknown. A transport failure
or ambiguous server response is unknown unless the provider proves rejection.
Neither a retry hint nor a local timeout authorizes resubmission. Polling is a
read-only observation of a known handle; fetching output is a separate step
that can fail and be retried independently. One exception: when the done
operation already holds the output, as on Vertex Veo, the succeeded poll
carries it and fetch only checks and measures. Hosts persist the job
handle, not succeeded poll bodies. Provider-specific checks of an
unknown submission against provider state, or idempotency, can be added only
when documented and qualified.

## Boundaries and tradeoffs

Common `media` values express settings, video operations, and lifecycle facts;
adapters own endpoint paths, wire formats, and model-specific restrictions. A
setting is rejected when the adapter cannot encode it. Model capability
evidence is scoped to one configured API and base endpoint. A missing claim
requires an explicit unknown-support policy, matching `llm` preparation.

The common request currently retains exact wire bytes as well as the original
input. This makes one request reviewable at the cost of memory and record size;
streaming upload plans can replace that representation when a qualified API
requires larger inputs. No client internally polls to completion or retries a
submission. Local-server tests verify wire shape, destination binding,
unknown results, poll/fetch separation, and content conversion. Live
provider interoperability remains a separate qualification step.

## Live Gemini qualification

On 2026-09-27, API-key calls passed for `gemini-3.1-flash-lite-image`
generation and editing through both GenerateContent and Interactions. Each
returned a decodable 1024×1024 JPEG, and the edits visibly applied the prompt.
`veo-3.1-lite-generate-preview` completed a four-second 720p job through
submit, poll, and Files download. `gemini-omni-1.1-flash` returned valid 360p
MP4 video through both inline and URI-delivered paths. URI delivery requires
`store=true` and creates provider-owned state; the host still owns downloaded
artifacts. The opt-in tests are in `providers/google/gemini/*_live_test.go`.
Other Gemini API models, higher resolutions, and conversational editing
remain unqualified. On 2026-11-17, `gemini-nano-banana-2.1` returned a
1024×1024 JPEG through both GenerateContent and Interactions, and
`gemini-omni-1.2-flash` returned 3 s 360p MP4s inline, through a URI job, and
from a first frame, for about $0.23 in total
([live tests](../docs/dev/live-tests.md#media)). Omni edit, extension, last
frames, and references are covered by contract tests only.

On 2026-11-02, `veo-3.1-fast-generate-001` on Vertex (us-central1) completed
an 8 s 1080p job with audio through submit, `fetchPredictOperation`, and the
inline bytes. `VideoUsage` measured 8 s, 1920×1080, and an audio track; the
operation name used the project ID. The run used a gcloud access token in a
supplied Client because the local ADC needed reauthentication, so Dashi's
own ADC token path is covered by contract tests only. Veo 3.1 (non-Fast),
Lite, 4k, 9:16, first frames, and `global` remain unqualified on Vertex.
