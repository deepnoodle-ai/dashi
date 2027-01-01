# Live tests

This is how to verify Dashi locally and the record of paid live qualification
runs against provider routes.

## Ordinary verification

```sh
go test -race ./...
go vet ./...
go build ./...
```

Run the same commands in `providers/google/gemini`, which is a separate module.
Its `go.mod` replaces `github.com/deepnoodle-ai/dashi` with the local checkout.
Ordinary tests use local servers and fixtures, without credentials.

The shared checks live in `internal/providertest`. Each module keeps its own
cases, so Gemini's live tests run from `providers/google/gemini` with the same
variables; commands below that name Gemini show both locations.

## Live final-result routes

For selected live final-result routes, set `DASHI_LIVE_TEST=1` plus
`ANTHROPIC_API_KEY`/`ANTHROPIC_MODEL`, `OPENAI_API_KEY`/`OPENAI_MODEL`, and
`GEMINI_API_KEY`/`GEMINI_MODEL`, then run
`go test -tags live ./providers -run TestLiveAgentFinalFacts -v` and, in
`providers/google/gemini`, `go test -tags live . -run TestLiveAgentFinalFacts -v`.
Each provider makes two paid requests. To test one provider, filter a subtest
such as `-run '^TestLiveAgentFinalFacts/openai$'` and set only its key and
model.

On 2026-09-27, blocking and streaming final-result calls passed for Anthropic
Messages (`claude-haiku-4-5-20251001`), OpenAI Responses (`gpt-4.1-mini`), and
Gemini API (`gemini-2.5-flash`). This qualifies those routes only.

## Live agent turns

On 2026-09-27, Anthropic Messages (`claude-haiku-4-5-20251001`), OpenAI
Responses (`gpt-4.1-mini`), and Gemini API (`gemini-2.5-flash`) agent turns
passed live: a streamed final reply and a local tool call
followed by a second model call. With the corresponding API keys set:

```sh
DASHI_LIVE_AGENT_TEST=1 ANTHROPIC_MODEL=claude-haiku-4-5-20251001 \
  OPENAI_MODEL=gpt-4.1-mini GEMINI_MODEL=gemini-2.5-flash \
  go test -tags live . -run '^TestLive(Anthropic|OpenAI)AgentTurn$' -v
(cd providers/google/gemini && DASHI_LIVE_AGENT_TEST=1 \
  GEMINI_MODEL=gemini-2.5-flash go test -tags live . -run '^TestLiveAgentTurn$' -v)
```

This makes three paid calls per provider and checks the recorded steps, replay,
and duplicate start. Filter `-run` to one provider when needed.

On 2026-10-13, Gemini API agent turns, the final-result check, and structured
output passed for `gemini-4-argon`. One plain call each to `gemini-4-argon`
and Meta's `muse-wonder-1.0` returned usage whose list-price estimate matched
the catalog by hand: $0.00017 for 40 input and 9 output tokens on Argon, and
$0.00772 for 15 input and 383 output tokens, 368 of them reasoning, on Muse
Wonder. Meta reported service tier `auto`, as it does for Muse Spark, so the
catalog prices `auto` for Meta.

On 2026-11-12, Gemini API agent turns and structured output passed for
`gemini-4-carbon` and `gemini-4-hydrogen`. The final-result check did not:
its 32-token output cap was spent on 29 thinking tokens and 3 text tokens,
so both calls stopped at `max_tokens` with no text. `gemini-4-argon` still
passed it that day. Google counts thinking against `max_output_tokens` on
these models. One plain call each returned usage whose list-price estimate
matched the catalog by hand: $0.00081 for 38 input and 73 output tokens, 68
of them thinking, on Carbon, and $0.00030 for 38 input and 33 output tokens,
28 of them thinking, on Hydrogen. On 2026-11-17 the check's cap was raised
to 512 tokens, and it passed on both models, blocking and streaming.

On 2026-11-12, Mistral's `zai-glm-5-3`, `zai-glm-5-3-flash`, and
`deepseek-v4-1-flash-1017` each passed three checks through `mistral.New`: a
plain reply, an agent turn that called a local multiplication tool and then
answered, and a structured-output turn. The first GLM 5.3 tool turn failed
before any model call was recorded; two reruns passed. Plain-reply usage
matched the catalog by hand: $0.0001778 for 17 input and 35 output tokens (32
reasoning) on GLM 5.3, $0.00002105 for 17 and 37 on GLM 5.3 Flash, and
$0.0000051 for 9 and 2 on DeepSeek. The GLM models reason by default. All
calls together cost under $0.005.

Also on 2026-11-12, after Mistral Large 4 reached GA, one plain call each to
`mistral-large-latest` and `mistral-large-4` returned a reply with stop reason
`stop`. Both reported 18 input and 80 output tokens (67 reasoning), $0.0001806
each at the catalog's $0.70 / $2.10 per MTok. Two earlier calls capped at 16
output tokens stopped mid-reasoning; all four cost under $0.0005.

On 2026-11-12, agent turns and agent turn structured output passed for
`claude-fable-5-2` (Anthropic Messages), `gpt-6.1-terra` (OpenAI Responses),
and Meta's `muse-ember-1.0` (Responses, through `meta.New` with the same
shared checks). One plain call each returned usage whose list-price estimate
matched the catalog by hand: $0.000984 for 18 input and 21 output tokens on
Fable 5.2, $0.000038 for 13 input and 5 output tokens on Terra, and $0.000066
for 15 input and 129 output tokens, 119 of them reasoning, on Ember. Fable 5.2
rejected forced `tool_choice` and an assistant prefill with unbilled 400s, as
documented. Meta now reports service tier `default`, for Muse Spark too, so
the catalog also prices `default` for Meta. The checks made 18 small paid
calls, an estimated $0.05 in all.

On 2026-11-17, agent turns and agent turn structured output passed for
`gpt-6.2-astra` and `gpt-6.2-sol` (OpenAI Responses). One plain call each at
effort `low` returned 13 input and 5 output tokens at service tier `default`,
matching the catalog's estimate by hand: $0.000304 on Astra and $0.000076 on
Sol. Neither model page states an effort ladder, so effort was probed
directly: both accepted `max`, and `minimal` (both models) and `none` (Sol)
got unbilled 400s listing `low`, `medium`, `high`, `xhigh`, and `max`, the
ladder the catalog records. The checks made 12 small paid calls, an estimated
$0.02 in all.

On 2026-11-19, Gemini API final facts (blocking and streaming), agent turns,
and structured output passed for `gemini-4-neon`. Two plain calls at efforts
`low` and `xhigh` both answered and matched the catalog's list-price estimate
by hand: $0.002571 for 47 input and 162 output tokens (155 thinking) at `low`,
and $0.002856 for 47 input and 181 output tokens (174 thinking) at `xhigh`.

On 2026-12-18, Gemini API final facts (blocking and streaming), agent turns
(streamed and tool-calling), and structured output passed for `gemini-helium`
(`TestLiveAgentFinalFacts`, `TestLiveAgentTurn`, `TestLiveStructuredOutput`).
Direct probes also confirmed `thinkingLevel: "minimal"` (HTTP 200, 0 thought
tokens) and `thinkingBudget: 1024` (HTTP 200, 12 thought tokens) on
`generateContent`, and `thinking_level: "xhigh"` (HTTP 200, 66 thought tokens)
on `interactions`. Live multimodal checks on both `generateContent` and
`interactions` passed with a PNG image, `.docx` document, and `.mp4` video in
user messages and in multimodal tool results (`FunctionResponse` /
`function_result`).

On 2027-01-01, `TestLiveErrorReasons` passed for OpenAI Responses and Chat
Completions with `gpt-5.4-mini`, and for Grok, Mistral, and OpenRouter. OpenAI
Responses now reports an unreadable image with a null code and the message
`could not parse image`, a corrupt PDF as `invalid_file`, and a file URL it
cannot download as `Error while downloading file`; all three classify as
`media_rejected`. The DeepInfra key was refused (401), so its new probe model
is unverified. Anthropic's unsupported-type probe no longer reaches the API,
because Dashi rejects `image/tiff` first. Plain calls to `gemini-3.8-flash`,
`gemini-3.7-flash` (served by `gemini-3.8-flash`), and `gemini-3.6-flash`
estimated at the 2027 rates, and `mistral-5-nano` at `api.eu.mistral.ai`
estimated at 1.1 times the list price.

On 2026-12-02, `TestLiveInteractionsCitedHandoff` (`providers/google/gemini`,
`DASHI_LIVE_AGENT_TEST=1`, `GEMINI_MODEL=gemini-3.8-flash`, and
`ANTHROPIC_API_KEY`) passed: an Interactions answer with Google Search carried
citations, and the next call on `claude-haiku-5-5` recorded one
`omit_citations` change and answered "Buenos Aires". Two small paid calls.

On 2026-12-02, `TestLiveInteractionsVertex` (`DASHI_LIVE_TEST=1
DASHI_LIVE_VERTEX_TEST=1`, ADC, project set) passed on Vertex AI with
`GOOGLE_CLOUD_LOCATION` `global`, `us-central1`, and `europe-west4`; the two
regions went to the `us` and `eu` multi-regions with a `location`
adjustment. One small streamed call each. The same day,
`TestLiveInteractionsStreamedReplay` (`DASHI_LIVE_AGENT_TEST=1`,
`gemini-3.8-flash`) passed: two streamed calls produced a signed thought and
`function_call` rebuilt from deltas and an answer, and a third, complete call
replayed that history with no signature error. Three small paid calls.

On 2026-12-08, Meta's `muse-ember-1.1` (through `meta.New`) and Mistral's
`zai-glm-5-4` (through `mistral.New`) each passed a plain reply and
`providertest.AgentTurn`: a streamed final reply, then a local multiplication
tool call answered by a second model call. Plain-reply usage matched the
catalog by hand: $0.00007133 for 14 input and 201 output tokens (190
reasoning) on Ember 1.1, at service tier `default`, and $0.0001748 for 18
input and 34 output tokens (22 reasoning) on GLM 5.4. Ember 1.1 is free until
2026-12-15, so these are list-price estimates. Eight small calls in all.

## Prompt caching

`TestLivePromptCache` in `./providers` sends two calls with a long shared
prefix for Claude (default and one-hour lifetimes) and an OpenAI model, and
logs usage and the net saving against uncached input. Set `DASHI_LIVE_TEST=1`
with the keys and models above; `OPENAI_KEY_CHECK_MODEL` (a GPT-5.6 or later
model) adds the key check, and `DASHI_LIVE_CACHE_PAUSE=6m` measures a call
after a pause. It has **not been run** as of 2026-09-29.

`TestLivePromptCacheStableTTL` (`DASHI_LIVE_TEST=1`, `ANTHROPIC_API_KEY`)
sends two calls to `claude-haiku-5-5` with a long system prompt under
`StableTTL: time.Hour` and the default `TTL`. On 2026-12-03 it passed: the
first call wrote 13,898 tokens, 13,224 of them for one hour (the system
prompt) and 674 for five minutes (the messages); the second call, one turn
longer, read 13,898 and wrote 14, none for one hour. Two small paid calls.

On 2026-12-08, raw Responses API probes sent a 4,200-token system prompt
twice with different user messages, once as top-level `instructions` and
once as the first `developer` input message (cached tokens on call 2):

| Model | `instructions` | `developer` message |
|---|---|---|
| `gpt-6.2-sol` | 0 (nothing written) | 4,192 of 4,205 |
| `gpt-6-luna` | 4,195 of 4,208 | 4,197 of 4,210 |

GPT-6.2 places `instructions` after `input`, as OpenAI documents, so Dashi
now sends the system prompt as a developer message to OpenAI. A one-off
Dashi pair on `gpt-6.2-sol` then read 1,560 of 1,563 input tokens from the
cache on call 2. Ten small paid calls.

On 2026-12-03, raw Messages API probes (not a Dashi test; scripts and logs
in [#448](https://github.com/deepnoodle-ai/dashi/issues/448#issuecomment-7386238765))
measured 1-hour history anchors: 11 calls to `claude-haiku-5-5`, about 20,000
input tokens each, with one 340 s pause. `U`, `W`, `X` are user blocks of
about 10,400 tokens each; `a` is a short reply.

| Call | Request | Read | 5m write | 1h write |
|---|---|---|---|---|
| E1c2 | `[U1,a,U2,a,U3]`, 1h on U1, 5m on U3 | 20,756 | 13 | 0 |
| E1c3, after 340 s | plus `[a,U4]`, 1h on U1 | 0 | 10,407 | 10,376 |
| E0c2, control after 340 s | 5m only | 0 | 20,769 | 0 |
| E2c2 | `[W1,a,W2]`, 1h on W2 (was 5m) | 20,756 | 0 | 0 |
| E2c3, after 340 s | plus `[a,W3]` | 0 | 20,769 | 0 |

A 1-hour point inside a prefix that a 5-minute entry covers writes nothing
and misses after the pause (E1c3 cost 30% more than E0c2); moving a point to
1 hour does not extend its entry (E2). Rejected anchors; see
`design/prompt-cache.md`.

## Task budgets

`TestLiveTaskBudget` in `./providers` sends one call to `claude-haiku-5-5`
with a 20,000-token task budget under the strict policy. Set
`DASHI_LIVE_TEST=1` and `ANTHROPIC_API_KEY`. It passed on 2026-10-23.

## Thinking block binding

`TestLiveThinkingBlockBinding` in `./providers` (`DASHI_LIVE_TEST=1`,
`ANTHROPIC_API_KEY`) makes three calls to `claude-haiku-5-5`: one that thinks,
then its history again under a new system prompt. On 2026-12-03 it passed:
with `PrefixMismatchBehaviorError` the API returned the 400 "The block is
bound to a different conversation ... The `system` prompt differs", which
shows the setting and beta header arrived; with the default (`drop_block`) it
answered. Raw probes the same day: `block_binding` with the beta was accepted
under adaptive thinking on Fable 5.1, Opus 5.5, Sonnet 5.5, Haiku 5.5, Opus 5,
Sonnet 5, Opus 4.8, Opus 4.7, and Sonnet 4.6, and under budget thinking on
Opus 4.6, Opus 4.5, Sonnet 4.6, and Haiku 4.5. Sonnet 4.5, still in the
catalog, was retired on 2026-11-30. Haiku 5.5 thought with no `thinking`
parameter, so such calls send no binding. The fixture
`providers/anthropic/messages/testdata/thinking-signed.json` is a recorded
Haiku 5.5 reply with signed thinking.

The default-behavior call now also requires a `thinking_dropped` warning.
`TestLiveThinkingBlockBindingWithoutReasoning` makes the same three calls
with no `Reasoning` on `claude-fable-5-2` (`DASHI_LIVE_MODEL` overrides).
On 2026-12-03 both passed. Fable 5.2 thought with no `thinking` parameter; its
history under a new system prompt returned the "bound to a different
conversation" 400 with no setting sent (`PrefixMismatchBehaviorModelDefault`);
by default the client sent `{"type":"adaptive"}` with the binding, the API
answered, and the result had the warning for `messages.1.content.0`. A raw
probe the same day: Haiku 5.5 with no `thinking` and no beta read the stale
block without an error (414 input tokens against 54 when dropped). Fixtures
`thinking-dropped.json` and `thinking-dropped-stream.sse` are Haiku 5.5
replies carrying `input_transformations`, top level and in `message_start`.

## Structured output

### Native direct-call output

The direct OpenAI Responses route has offline blocking and streaming fixtures.
Its paid probe is opt-in and has **not been run or qualified** as of
2026-09-28. Set `OPENAI_API_KEY` and an exact `OPENAI_MODEL`, then run:

```sh
DASHI_LIVE_STRUCTURED_OUTPUT_TEST=1 go test -tags live \
  ./providers/openai/responses -run '^TestLiveNativeStructuredOutput$' -v
```

This makes two paid calls, one blocking and one streaming. Record the date,
model, endpoint, schema, output, and usage from the log before claiming that
model's route is qualified. A local fixture or a skipped probe is not live
qualification.

Gemini: `TestLiveNativeStructuredOutput` in `providers/google/gemini`
(`DASHI_LIVE_TEST=1`; add `DASHI_LIVE_VERTEX_TEST=1` and
`GOOGLE_CLOUD_PROJECT` for Vertex) passed on 2026-12-03 with
`gemini-4-hydrogen`: on `gemini.New` and `NewInteractions`, a blocking and
a streamed call each returned `{"city":"Paris","temp_c":18.5}`, and a tool
leg called `get_weather`, got its result, then answered in the schema. A
Google Search call answered in the schema (`{"winner":"Spain","year":2026}`;
on Interactions after search steps). One blocking call on each Vertex
client (`global`) passed too. Twelve small calls. Raw probes the same day:
unsupported keywords (`pattern`, `not`) are dropped without a 400, and
both `/v1` routes accept the schema. With a schema, `gemini-3.8-flash` and
`gemini-3.1-flash-lite` on Interactions called the tool again after its
result instead of answering (three of three tries); `gemini-3.8-flash` on
generateContent did so when the result text was JSON. `gemini-4-hydrogen`
answered every time.

### Agent turn output

On 2026-09-27, one-call structured-output turns also passed live on these
three routes with a per-turn schema and a recorded `dashi_submit_output` call.
To repeat them, set `DASHI_LIVE_AGENT_TEST=1` and the corresponding provider
keys and model names, then run:

```sh
go test -tags live . -run '^TestLive(Anthropic|OpenAI)StructuredOutput$' -v
```

In `providers/google/gemini`, the Gemini probes drop the provider from the
name: `TestLiveStructuredOutput`, `TestLiveReservedFinalReply`,
`TestLiveIteratorAgentTurn`, and `TestLiveRecordedReminder`.

## Reserved final reply

On 2026-09-27, the reserved final-reply call passed live on the same three
routes: each turn used a local multiplication tool once, sent a second request
without application tools, and returned a reply with `StopLimited` and
`model_calls`. With the same keys and model names, repeat the two-call check
per provider:

```sh
DASHI_LIVE_AGENT_TEST=1 go test -tags live . -run '^TestLiveReservedFinalReply$' -v
```

## Compaction

On 2026-09-28, `TestLiveCompactionContinuity` passed on OpenAI Responses
(`gpt-6-luna`). Three turns, one with a tool call, were compacted into a
summary alone. The agent then replied to a follow-up from the summary. The test
makes about six paid calls:

```sh
DASHI_LIVE_AGENT_TEST=1 OPENAI_MODEL=gpt-6-luna \
  go test -tags live ./compaction -run '^TestLiveCompactionContinuity$' -v
```

## Iterator streaming

On 2026-09-27, the turn iterator (now `Runner.Stream`) also passed one live
streamed turn per provider on those models. Run
`go test -tags live . -run '^TestLiveIteratorAgentTurns$' -v`
with `DASHI_LIVE_AGENT_TEST=1`, keys, and model names to repeat the probe.

## Error reasons

`TestLiveErrorReasons` provokes context window and media rejections and logs
each provider's error body. Each provider is skipped without its usual API key
variable; filter `-run` to one provider when needed:

```sh
DASHI_LIVE_TEST=1 go test -tags live ./providers -run '^TestLiveErrorReasons$' -v
```

The Gemini probe is `TestLiveErrorReasons` in `providers/google/gemini`.

On 2026-09-28 every probe was classified as expected: a corrupt PNG and a TIFF
were rejected as media by Anthropic Messages (`claude-haiku-4-5-20251001`),
OpenAI Responses and Chat Completions (`gpt-4o-mini`), and xAI
(`grok-4.20-0309-non-reasoning`). Input of about 1.5 context windows was
rejected as context overflow by Anthropic, both OpenAI routes, Mistral
(`ministral-3b-2512`), OpenRouter (`mistralai/mistral-small-24b-instruct-2501`),
and DeepInfra (`meta-llama/Meta-Llama-3.1-8B-Instruct`). The recorded bodies
are unit-test fixtures. Rejections are not billed. Gemini was not run because
no key was available. xAI's context overflow was not probed because its
current windows are too large to exceed cheaply. Anthropic accepted 168k input
with `max_tokens` 64000 on a 200k window, so input plus output is no longer a
rejection trigger there.

## Gemini API version

Gemini's conversational client defaults to `v1beta` because the tested `v1`
route rejected function calling. Pin `v1` explicitly only for turns that must
retain its earlier private replay scope; `Prepare` rejects client function
calls there before sending.

## Gemini image input

Gemini LLM image inputs passed live on 2026-09-27 with `gemini-2.5-flash`: two
inline PNGs in blocking and streaming calls, a public image URL, and a Gemini
Files URI. Each response identified image content. Run the opt-in checks with
`GEMINI_API_KEY` and:

```sh
DASHI_LIVE_IMAGE_INPUT_TEST=1 GEMINI_MODEL=gemini-2.5-flash \
  go test -tags live ./providers/google/gemini -run '^TestLiveImageInput$' -v
```

The full test makes four paid LLM calls and temporarily uploads one PNG; filter
a subtest to run one route.

## Gemini thinking levels

Reasoning effort on the Gemini API is sent as `thinkingConfig.thinkingLevel`.
The check sends each documented level to `gemini-4-hydrogen` (`low` to
`xhigh`) and `gemini-4-argon` (`low` to `high`), a `thinkingBudget` alone to
`gemini-4-hydrogen`, and a raw `minimal` level to `gemini-4-hydrogen`, which
Google documents as an error. It makes nine small paid calls:

```sh
DASHI_LIVE_THINKING_TEST=1 \
  go test -tags live ./providers/google/gemini -run '^TestLiveThinkingLevels$' -v
```

On 2026-11-17 all nine passed, so the API accepts the lowercase level names
Dashi sends (`low`, `xhigh`). Every Hydrogen level answered, with reasoning
tokens rising from 70 at `low` to 164 at `xhigh`. Argon spent no reasoning
tokens at `low` or `medium` and 146 at `high`. A `thinkingBudget` alone on
Hydrogen succeeded with 36 reasoning tokens. The raw `minimal` request got a
400: "Thinking level MINIMAL is not supported for this model."

## Media

Selected Gemini image and video routes were also tested live; see
[media qualification](../../design/media-provider-implementation.md). Opt-in
media tests use `-tags live` with `DASHI_LIVE_MEDIA_TEST=1` and
`GEMINI_IMAGE_MODEL`, or `DASHI_LIVE_VIDEO_TEST=1` and the selected
`GEMINI_VIDEO_MODEL`/`GEMINI_OMNI_MODEL`. Filter one test to control paid
calls. `TestLiveImageGeneration` in `providers/openai/images` and
`providers/grok/imagine` makes one call with `OPENAI_IMAGE_MODEL` or
`XAI_IMAGE_MODEL`; in `providers/meta/images` it generates and then edits
with `muse-image-1.0`.

On 2026-11-17 (about $0.26 in total), each call returned one image:

| Model | Settings | Result |
| --- | --- | --- |
| `gpt-image-2.6-flare`, `-sunburst` | low, 1024x1024, complexity low | PNG, 824 output tokens |
| `gpt-image-2.6-flare` | low, 816x816, GIF | GIF, 2151 output tokens |
| `grok-imagine-image-2.0` | low, 1k, 21:9 | JPEG, $0.04 |
| `grok-imagine-image-quality` | none | JPEG, $0.04, model adjustment logged |
| `gemini-nano-banana-2.1` | 1K, 1:1, both routes | JPEG 1024x1024 |

GIF frames share one sheet: 1024x1024 GIF output fails with "No supported
sheet fits 9 GIF frames". No video calls were made.

Later on 2026-11-17, `muse-image-1.0` with low reasoning strength generated a
16:9 PNG (2048x1152, 7 s) and edited it into a JPEG (2096x1184, 12 s), at
$0.01 per image. Meta reports token usage (about 4,000 input and 450 output
tokens per call) but bills per image.

Later on 2026-11-17, three `gemini-omni-1.2-flash` calls at 360p, 16:9, and
3 s (the cheapest settings) each returned an MP4 and reported 5,793 video
output tokens, about $0.075 each and $0.23 in total:

| Test | Input | Result |
| --- | --- | --- |
| `TestLiveOmniVideoCall` | text | 1.18 MB MP4, inline, 12 s |
| `TestLiveOmniVideoJob` | text | 1.19 MB MP4, URI delivery and Files download, 23 s |
| `TestLiveOmniFirstFrameCall` | text and a 640x360 PNG first frame | 1.09 MB MP4, 1,100 image input tokens, 11 s |

Usage also reports 389 to 715 thinking tokens per call, which Google bills
as text output.

Also on 2026-11-17, `gpt-image-2.6-flare` with `OPENAI_IMAGE_FORMAT=svg`,
low quality, 1024x1024, and `gpt-5.4-mini` at low effort as the SVG author
returned 4,570 bytes of SVG: 824 image output tokens plus `svg_usage` of
3,508 author tokens. Without `svg.model` the API answers
`missing_required_parameter`. A direct JSON edit request with SVG output on
the same model also returned SVG, so Dashi allows SVG edits.

On 2026-12-01, free metadata calls only: OpenAI `GET /v1/models/{id}`
returned `"shutdown_date":"2026-12-01"` for `gpt-image-1-mini`,
`gpt-image-1.5`, and `chatgpt-image-latest`, and "does not exist" for
`gpt-image-1.5-2025-12-16`. xAI `/v1/video-generation-models` lists `video`
input only for `grok-imagine-video`.

On 2026-12-01, `TestLiveVideoToImage` (`providers/google/gemini`, two paid
calls) passed on GenerateContent and Interactions with
`gemini-3.1-flash-lite-image` and a public YouTube video as the prompt. Both
1024x1024 JPEGs depicted the video's subject, so the model read the video.
A free Interactions request with an invalid `temperature` returned
`invalid_request` for `gemini-omni-flash-preview`, as for
`gemini-omni-1.2-flash`, but `not_found` for an unknown model. Google still
recognizes the shut-down preview ID; Dashi keeps rejecting it.

On 2026-12-08, `TestLiveImageGeneration` with
`GEMINI_IMAGE_MODEL=gemini-nano-banana-3` (1K, 1:1) passed on both routes:
GenerateContent returned a 1024x1024 JPEG in 6 s and Interactions one in
7 s, each the requested blue cup. At $0.0336 per 1K image, about $0.07.

## Realtime voice

`TestLiveConversation` in `providers/google/geminilive` opens one short
Gemini API session: two History lines, a 4 s wait, then one text question
that needs them. It expects exactly one spoken response.

```sh
DASHI_LIVE_TEST=1 go test -tags live ./providers/google/geminilive -run '^TestLiveConversation$' -v
```

On 2026-12-08 it passed on the new default `gemini-4-live` in 6 s: the
setup Dashi sends for 3.8 Live (prebuilt voice `Kore`, both transcriptions,
`historyConfig`, `NON_BLOCKING` tools) was accepted, the model did not answer
History, and it said "Your favorite color is teal." Usage: 95 input, 76
output (45 audio, 31 thinking) tokens, under $0.001.

## Speech

`providers/openai/speech` has two opt-in probes (`DASHI_LIVE_SPEECH=1` and
`OPENAI_API_KEY`): `TestLiveBatchSpeechEndpoints` synthesizes a clip with
`gpt-4o-mini-tts` and transcribes it; `TestLiveListen` streams about 3 s of
synthesized speech to each Listen model. `DASHI_LIVE_RECORD=1` rewrites the
replay fixtures in `testdata/`.

On 2026-12-08, both passed with `gpt-transcribe` (Listen run filtered to
`TestLiveListen/gpt-transcribe`; two runs, about ten small calls). The batch
call sent `languages[]=en` and returned "Hello from the Dashie Live speech
probe." Listen sent `languages: ["en"]` with no voice detection; OpenAI
answered the commit with eight partials and one final ("Hello, Dashie.
Streaming works."), reported `languages` on it, and billed 4 s as `duration`
usage. That session is `testdata/listen-gpt-transcribe.jsonl`.

Later on 2026-12-08, a throwaway probe (not committed) timed a long
`gpt-transcribe` take: a 14 s TTS paragraph looped to 126 s and sent at
real-time pace. The first partial came 1.1 s after `Finish` and the final
(1,719 characters) 3.3 s after; OpenAI billed 127 s, about $0.01. That rate,
about 0.026 s per second of audio, set Listen's finish wait for this model:
a quarter of the audio sent, at least 15 s. An earlier try that never called
`Receive` while sending had its socket closed by OpenAI before `Finish`
(broken pipe on write), so read events while sending.

`providers/google/gemini` has `TestLiveTranscription` (`-tags live`,
`DASHI_LIVE_SPEECH=1`, `GEMINI_API_KEY`; `DASHI_LIVE_VERTEX_TEST=1` and
`GOOGLE_CLOUD_PROJECT` add Vertex). It sends an 8 s, two-voice WAV
(`testdata/transcribe/dialog.wav`, made with macOS `say`) with an `en-US`
hint, vocabulary, segment timing, and diarization to each model.

On 2026-12-10 it passed for `gemini-transcribe-1` and `gemini-3.5-transcribe`
on the Gemini API and on Vertex (`us`): four calls, two speaker segments
each. Gemini API usage was 208 input and 23 output tokens, a list-price
estimate of $0.0004325 on Transcribe 1 and $0.000692 on 3.5 Transcribe; Vertex
counted 241 and 250 input tokens. Vertex Transcribe 1 heard "Dashi" as
"Tashi" on this 8 kHz clip despite the vocabulary. Probes the same day found
that v1 refuses `audioTranscriptionConfig` (v1beta and Vertex v1 accept it),
that Google returns one part per speaker turn with `speakerLabel` (`spk:0`)
and words with `"0.080s"` offsets, that Transcribe 1 returns `languageCode`
only when no hint was sent (3.5 Transcribe returned none), and that SMART with word timestamps is a 400. The fixtures
in `testdata/transcribe/` are those responses.

`TestLiveListen` in `providers/google/geminilive` (`-tags live`,
`DASHI_LIVE_SPEECH=1`, `GEMINI_API_KEY`; add `DASHI_LIVE_VERTEX_TEST=1`,
ADC and `GOOGLE_CLOUD_PROJECT` for Vertex in `us`) streams
`testdata/listen-speech.pcm` (3.4 s, "Hello, Dashi.", a pause, "Streaming
works.") at real-time pace to both Listen models. `DASHI_LIVE_RECORD=1`
rewrites the replay recordings.

On 2026-12-10 it passed on all four routes (two runs, eight sessions, under
$0.01). `gemini-transcribe-live-1` cut two utterances, each final within
0.3 s of its pause; `gemini-3.5-transcribe-live` kept one. Vertex reported
86 audio input and 8 text output tokens; the Gemini API reported no usage.
Earlier raw probes found: no message confirms `audioStreamEnd` (nor a text
or `clientContent` fence), so Listen waits for 1 s of quiet; Gemini API
setup refuses `sessionResumption.transparent`, and plain `sessionResumption`
sent no handles in a transcription session, so Listen moves to a fresh
connection instead; finals may start with a space; and a given language
code is not echoed back.

On 2026-12-10 a one-off 10.5-minute run on the Gemini API streamed that clip
on a loop to `gemini-transcribe-live-1` to try the connection handover. At
9:00 Listen moved to a new connection; finals kept arriving every 3.5 s with
no gap and none failed, past the 10-minute limit, and Finish ended with usage
and done (118 finals, 607 s of audio). Gemini merged some looped repeats into
one final, sometimes without spaces between them, before the handover too.

## Coding tools

`workspace/live_test.go` runs an OpenAI agent that fixes a failing test in a
temporary Go module, using only the `workspace` tools and policy. Set
`OPENAI_API_KEY`; `OPENAI_MODEL` defaults to `gpt-6-luna`:

```sh
go test -tags live ./workspace -run Live -v
```

On 2026-09-28 the test passed with `gpt-6-luna`: two approvals, about 8 seconds.

## Anthropic tool search

`providers/live_tool_search_test.go` runs agent turns on `claude-haiku-5-5`
with one tool in full and six deferred. `DASHI_LIVE_RECORD=dir` saves each
request and response body, for fixtures:

```sh
DASHI_LIVE_TEST=1 go test -tags live ./providers -run TestLiveAnthropicToolSearch -v
```

On 2026-12-02 it passed in five calls. BM25: the model searched, the result
loaded five tools, it called `get_weather`, and the second call read 6,928
cached tokens. A call with tool choice `any` and the search in history sent
the loaded tools in full, dropped the search, and got a tool call (no 400).
Regex: a pattern search loaded `get_rate`, which the model called. The
recorded responses are `providers/anthropic/messages/testdata/tool-search-*.json`.

On 2026-12-03 the `direct` subtest passed: with an earlier `get_weather` call
in history, the model called the still-deferred tool directly, with no search,
and the next call read 6,425 cached tokens. With the fix reverted, that call
sent the tool in full and read none (6,580 written). Haiku will not call a
deferred tool it has never seen; it says the tool is not available. The same
day `TestLiveInteractionsToolSearch` and `TestLiveOpenAINamespaces/handoff`
passed with called tools still deferred after handoff (no 400).

## OpenAI tool search

The same file runs `TestLiveOpenAIToolSearch` on `gpt-6-luna`, the cheapest
model with tool search:

```sh
DASHI_LIVE_TEST=1 go test -tags live ./providers -run TestLiveOpenAIToolSearch -v
```

On 2026-12-02 it passed in six calls. Turn: the model sent a
`tool_search_call`, the `tool_search_output` loaded `get_weather`, it called
the tool, and the second call read 4,269 cached tokens (input 3). A rerun of
the turn subtest added a call with tool choice `any` and the search items in
history: it offered no search, sent the loaded `get_weather` in full,
dropped the search pair, kept the `function_call` that names the dropped
output's namespace, and got a tool call (no 400). Saving, 30 tools with the
same names and descriptions, input tokens with all deferred versus all in
full:

| Tools | In full | Deferred | Saved |
|---|---|---|---|
| Short (two parameters) | 1,323 | 1,325 | -2 |
| Large (twelve described parameters) | 9,723 | 1,325 | 8,398 |

Flat deferral saves nothing for short tools: OpenAI still shows each name
and description and holds back only the parameters. Namespaces hide
descriptions too (next section). The recorded
response is `providers/openai/responses/testdata/tool-search.json`.

## OpenAI tool namespaces

`providers/live_tool_search_namespace_test.go` runs
`TestLiveOpenAINamespaces` on `gpt-6-luna` and `claude-haiku-5-5`:

```sh
DASHI_LIVE_TEST=1 go test -tags live ./providers -run TestLiveOpenAINamespaces -v
```

On 2026-12-02 it passed in ten calls. Turn: two namespaces (`weather`
described, `orders` with an automatic description); the model searched
`weather`, the output loaded `get_weather` and `get_forecast`, it called
`get_weather` with `namespace: "weather"`, and the second call read 4,208
cached tokens (input 3). A call with tool choice `any` after it sent no
namespace and no search, dropped the search pair, and got a tool call (no
400). Handoff: Haiku searched, loaded four tools, and called
`refund_order`; the next Turn on OpenAI sent the loaded tools in full
inside their namespaces, the `function_call` Dashi built for
`refund_order` named `namespace: "orders"`, and the model answered (no
400). Tokens, the discovery probe's 30 short tools (three groups of ten),
prepared by Dashi:

| Request | Input tokens |
|---|---|
| In full | 977 |
| Flat deferred | 1,250 |
| Three namespaces | 444 |

Names: the raw API rejects `billing tools` and `my.server` (400). With
the cleaning rule, a Runner turn on 2026-12-02 named namespaces
`Billing tools` and `crm.v2`; Dashi sent `Billing_tools` and `crm_v2`, and
both calls returned 200 (the model loaded and called `get_invoice`).

Discovery probes (raw API, summarized in `docs/prds/tool-search.md`) also found:
automatic descriptions led the model to the right tool on two unclearly
named servers, and a search without a query loaded all 40 tools of a
40-tool namespace. The fixture
`providers/openai/responses/testdata/tool-search-namespace.json` is a raw
probe response from that run.

`providers/live_tool_search_namespace_checks_test.go` turns those probes
into `TestLiveOpenAINamespaceChecks` (`gpt-6-luna`, `claude-haiku-5-5`):

```sh
DASHI_LIVE_TEST=1 go test -tags live ./providers -run TestLiveOpenAINamespaceChecks -v
```

On 2026-12-02 it passed in 14 calls. Forty: one described 40-tool
namespace; the search loaded 8 tools (`warehouse_01` to `_08`), the
Turn recorded all 8 in `LoadedTools`, and the model called
`warehouse_07_stock`. Automatic: two namespaces with automatic
descriptions; for "I want my money back" the model loaded `svc_a` and
called `issue_refund`. Round trip: Haiku called `refund_order`, OpenAI
then `get_weather`, Haiku then `track_order`, each with no 400. Flat
handoff: after Haiku called the flat deferred `refund_order`, the
`function_call` Dashi built for OpenAI named `namespace: "refund_order"`,
and the model called `get_weather` without repeating the refund.

Flat namespace probe: OpenAI's own call to a flat deferred tool carries
`namespace` equal to the tool's name. Raw calls on 2026-12-02 replayed a
built call with and without that field, with the tool deferred and sent
in full (four calls), then a handoff-shaped history with a new question,
flat and namespaced, with and without the field (eight calls). All
returned 200 and none repeated the call. With no observed difference,
Dashi copies OpenAI's own shape.

## Meta tool search

`providers/live_tool_search_test.go` runs `TestLiveMetaToolSearch` on `muse-ember-1.0`:

```sh
DASHI_LIVE_TEST=1 go test -tags live ./providers -run TestLiveMetaToolSearch -v
```

On 2026-12-02 it passed in four calls. The model sent a `tool_search_call`
(`paths: [""]`), the `tool_search_output` loaded all six deferred tools,
it called `get_weather`, and the second call read 4,596 cached tokens. A
second Turn on the same history replayed the search items (no omission,
no 400) and called the tool again. Raw probes the same day: tool search
with a `json_schema` `text.format` returned 400, as Meta documents. Effort
`none` also returned 400, but because no Muse model accepts `none` at all
(see the next paragraph). Meta accepts only tool choice `auto`, so
there is no `any` check. The recorded response is
`providers/meta/testdata/tool-search.json`.

A later raw probe the same day checked replay without the search tool, the
request Dashi sends under `ProviderToolReject` when a call with effort
`none` sends the deferred tools in full. No Muse model accepts effort `none`
(`muse-ember-1.0`, `muse-spark-1.3`, and `muse-wonder-1.0` each returned
400 naming `minimal` through `max`), so the probe used the default effort:
the recorded turn with its `tool_search_call` and `tool_search_output`
replayed, every tool in full, and no `tool_search` tool. Ember and Spark
each answered with a call to `get_rate`, no 400, the same as without the
pair. Dashi therefore keeps the pair on that path; under `ProviderToolOmit`
it drops the pair as it does elsewhere. Four small paid calls.

Namespaces: one raw call on 2026-12-02 sent `muse-ember-1.0` four deferred
tools in two namespaces (`weather`, `orders`) plus `tool_search`. Meta
returned 200; the model searched `paths: ["weather"]`, the output loaded only
`get_weather` and `get_forecast`, and it called the tool as
`name: "weather.get_weather"` with no `namespace` field. OpenAI returns
`name: "get_weather"` with `namespace: "weather"`, which is what Dashi
decodes and builds on handoff. Meta stays flat until Dashi maps Meta's
dotted names both ways and a live handoff passes.

xAI documents `tool_search` and `defer_loading` in its API reference only,
with no model list. A raw call on `grok-4.3` returned 403: "The
tool_search tool and defer_loading are only available for alpha users".
Grok stays on Dashi's search, as does Bedrock, even when configured model
knowledge claims tool search.

## CLI tool search

`cmd/dashi/tool_search_live_test.go` runs one request on `claude-haiku-5-5`
with 30 MCP-style GitHub tools, with the CLI's tool search on and then off:

```sh
cd cmd/dashi && DASHI_LIVE_TEST=1 go test -tags live . -run TestLiveCLIToolSearch -v
```

On 2026-12-03 both passed in two calls each and called
`mcp__github__create_issue`. With `on`: one provider search loaded five
tools; input per call (uncached + cache read + cache write) was 2,318, then
1,715; spend 0.00039 USD. With `off`: 4,560, then 4,710; spend 0.00074 USD.

## Gemini tool search

`providers/google/gemini/interactions_tool_search_live_test.go` runs
`TestLiveInteractionsToolSearch` on `gemini-3.8-flash` and
`claude-haiku-5-5`:

```sh
(cd providers/google/gemini && DASHI_LIVE_TEST=1 go test -tags live . \
  -run TestLiveInteractionsToolSearch -v)
```

On 2026-12-02 it passed. Turn: the model sent a `tool_search_call`
(`function_names: ["get_weather"]`), the `tool_search_result` loaded
`get_weather` (named `default_api:get_weather` on the wire), and it called
the tool; the second call replayed both steps with their signatures and
read 2,128 cached tokens. A second Turn on the same history replayed the
search (no omission, no 400) and called the tool again. A call with tool
choice `any` sent no search tool, dropped the pair, sent `get_weather` in
full, and got a tool call. Handoff: a Turn on Haiku dropped Gemini's pair,
searched with Anthropic's tool, and called `refund_order`; a Haiku Turn
that searched and called `get_weather`, continued on Gemini, dropped
Anthropic's pair, sent `get_weather` in full with Anthropic's call under
Google's skip signature, then searched and called `track_order` (no 400).
A streamed raw call assembled the same steps
(`testdata/interactions/tool-search-stream.txt`).

Each search is an extra model call over the whole context: on a
2,000-token prompt, `total_tool_use_tokens` was 4,086 to 4,258, which
Dashi counts as input. Tokens, 30 tools with twelve described parameters
each, one call each: in full 13,472 input tokens, deferred 812. The
recorded response is `testdata/interactions/tool-search.json` (raw probe,
same day). Vertex Interactions documents no tool search, so it was not
probed and runs Dashi's search. On 2026-12-02,
`TestLiveInteractionsVertexToolSearch` (`DASHI_LIVE_VERTEX_TEST=1`, `global`)
passed: every call recorded mode `dashi`, the model called
`dashi_search_tools`, which loaded `get_weather`, then called it and
answered. Three small paid calls.

## Gemini remote MCP

`TestLiveInteractionsMCP` in `providers/google/gemini` (`DASHI_LIVE_TEST=1`)
passed on 2026-12-03 with `gemini-4-hydrogen` and DeepWiki's public server
(`https://mcp.deepwiki.com/mcp`, `AllowedTools` set). A streamed Turn called
`ask_wiki_question` (`ServerName` `deepwiki`) and answered; a blocking Turn on
the same history replayed Google's MCP steps (no 400) and called it again.
About four small calls; one earlier try hit a 504 from Google
(`deadline_exceeded`) on the second Turn and passed on retry. Raw probes the
same day: `gemini-2.5-flash`, `gemini-3.8-flash`, and `gemini-4-hydrogen` all
ran Google's demo server; a server name with `-` returns 400 ("must be
lowercase and snake case"); `allowed_tools [{mode:"auto", tools}]` restricts
the tools; replaying `structured_content` without a `$ref` returns 200. Vertex
Interactions (`global`) answered `mcp_server` with 400 "Request contains an
invalid argument", with and without `allowed_tools`, so the client refuses
the tool there.

`TestLiveInteractionsMCPToolSearch` (`DASHI_LIVE_TEST=1`) passed on
2026-12-03 with `gemini-3.8-flash`: DeepWiki's server, deferred beside a
deferred function tool, went as `mcp_server` with `defer_loading` beside
`tool_search`. The model searched (`function_names:
["deepwiki:ask_wiki_question"]`), the result loaded that server-prefixed
name, and the model called `ask_wiki_question` on `deepwiki` and answered.
A second Turn on the same history replayed the search and MCP steps (no
omission, no 400) and called the tool again without a new search. Two
small calls; earlier tries hit Google's 504 (`deadline_exceeded`) and
passed on retry. A search for the bare name `ask_question` found nothing;
a request to find a tool by purpose searched for the prefixed name. Google's
demo weather server answered every `get_weather` call with an error that
day, so the test uses DeepWiki.
