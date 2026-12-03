# Gemini chat on the Interactions API

**Status:** In review · **Author:** Claude · **Date:** 2026-12-02 ·
**PRD:** [gemini-interactions-chat](../prds/gemini-interactions-chat.md)\
**Workflow:** spec, then build in parallel, stacked on the PRD branch.

A second Gemini model client speaks the Interactions API with raw HTTP,
as `openai/responses` does. Wire facts:
https://ai.google.dev/api/interactions-api (read 2026-12-02).

### 1. Files and types

In `providers/google/gemini`: `interactions.go` (config, client,
`NewInteractions`, `llm.Client` methods), `interactions_request.go`,
`interactions_response.go`, `interactions_stream.go`, `vertex.go`
(`vertexAuth`, the ADC headers shared with the Vertex video client), and
`reason.go` (section 7).

```go
type InteractionsConfig struct {
    Provider        string // "" means "google", or "google-vertex" with Vertex
    APIKey          string // as Config; never read for Vertex
    Vertex          bool   // Project, Location, CredentialScope as in Config
    Project         string
    Location        string // global, us, or eu; us-*/europe-* mapped with an adjustment
    CredentialScope string // "" means "project:" + Project
    Endpoint        string // "" means DefaultInteractionsEndpoint or the Vertex URL
    Client           *http.Client
    Models           map[string]llm.ModelInfo
    CapabilityPolicy llm.CapabilityPolicy
    Timeouts         llm.HTTPTimeouts
}

func NewInteractions(config InteractionsConfig) (*InteractionsClient, error)
```

The Vertex endpoint is
`https://{vertexHost(location)}/v1/projects/{p}/locations/{l}/interactions`.
With Vertex and no `Client`, `Send` adds `vertexAuth`'s headers (ADC
token, quota project), as the Vertex video client does; `sdk.go` keeps
the SDK's credential path. ADC is found on the first send, so a missing
credential fails before dispatch. API-key and Vertex origins differ in
provider, endpoint, and credential, so each one's history is foreign on
the other, as on `gemini.New`. `InteractionsAPI`'s doc comment widens to "chat, image, and
video". `internal/providercontent` gets an `interactions_replay.go` case
in `checkReplay`; `catalog/google.json` gets entries (section 7);
`cmd/dashi` accepts `"google.interactions"` in `destinations.go` and
builds the client in `destination_clients.go`.

### 2. Request building

Prepare runs `providercontent.Adapt`, `Fit`, and the encoder (`model`,
`store: false`, `system_instruction`, `input`, `tools`,
`generation_config`); `providerhttp.Prepare` freezes the bytes, adding
`stream`.

- System messages and reminders: one `system_instruction` string,
  joined as on `generateContent`. User text and media: `user_input` with
  `text`, `image`, `document`, `audio`, `video` blocks (`data` or `uri`,
  `mime_type`).
- Tool result: `function_result{call_id, name, is_error,
  result:[{type:"text",text}]}`. Assistant content with Interactions
  replay: the recorded step; a foreign tool call: `function_call{id,
  name, arguments}` (section 5).
- Function tool: `{type:"function", name, description, parameters}`.
  Google tools: `google_search`, `url_context`, `code_execution`,
  `file_search{file_search_store_names, top_k, metadata_filter}`.
- `ToolChoice` auto / none / any / named: `auto` / `none` / `any` /
  `{allowed_tools:{mode:"any", tools}}`. `MaxTokens`:
  `max_output_tokens`, fitted to the catalog limit. `llm.Settings` has
  no stop sequences, so none are sent.
- `Reasoning.Effort`: `thinking_level`, fitted to the model's levels.
  `Reasoning.BudgetTokens`: `thinking_level` from the table below.
  `ReasoningSummary`: `thinking_summaries` `auto` or `none`.
  `Temperature`: omitted; `AdjustmentOmit` on `SettingTemperature`.

`providerTool` accepts a spec whose `API` is `API` or `InteractionsAPI`
(existing `boundTo` rule), so one constructor serves both clients; its
tools keep recording `google.generate_content`. A later
Interactions-only tool records `InteractionsAPI`, which `gemini.New`'s
API check refuses. Only this check reads a tool's `API`; replay and
handoff compare the content's replay origin (the client's API). Under
`auto` with both Google tools and functions, `tool_choice` is omitted:
Google's default there is `validated`, and `auto` is refused. Parallel
tools, citation input, and image detail are refused as on
`generateContent`. Native `OutputSchema` goes as `response_format`
(#416).

**Budget to level** (the one rule; the PRD links here). Google documents
no thresholds, so Dashi owns them. A budget gets the level of the first
column whose limit is at or above it, not the nearest by value: 1,024
gives `minimal`, 2,000 `low`, 40,000 `xhigh`. `Fit` then moves it to the
model's nearest supported level. The client always records an
`AdjustmentClamp` on `SettingReasoning` (budget as `Requested`, level
sent as `Effective`), because a level does not bound tokens.

| Budget tokens | ≤ 1,024 | ≤ 4,096 | ≤ 16,384 | ≤ 32,768 | larger |
|---|---|---|---|---|---|
| `thinking_level` | `minimal` | `low` | `medium` | `high` | `xhigh` |

### 3. Response decoding

One wire step becomes one `llm.Content` with `Replay` unit
`llm.OpaqueUnitItem`, except that each `model_output` block (Dashi
content is block-level) becomes one with unit `llm.OpaqueUnitMessagePart`
and `Raw` `{"step": <the whole step>, "step_index": k, "block": i}`, so
replay can rebuild Google's step boundaries.

- `thought`: `ContentReasoning`, summary text (empty when
  signature-only). `function_call`: `ToolCall{ID, Name, Input:
  arguments}`.
- `model_output` blocks: text (annotations become `Citations`), image,
  other blocks.
- `google_search`, `url_context`, `code_execution`, `file_search`,
  `google_maps` call / result: `ProviderToolUse` / `ProviderToolResult`;
  any other `<name>_call` / `<name>_result`: the same, generically
  (section 6). Any other type: `ContentOpaque`, `Type` = step type.

Status sets the stop: `completed` and `requires_action` give
`StopToolUse` when a `function_call` step exists (Google warns the status
may not say so), else `StopFinished`; `incomplete` and
`requires_continuation` give `StopOutputLimit`; `failed` with a blocked
code (`safety`, `recitation`, `prohibited_content`, ...) in `errors[]`
gives `StopRefusal` with that code as `Stop.Raw`; other `failed` returns
an error with the first `errors[]` message; `cancelled` gives
`StopOther`. Output is capped at 64 MiB, as in the media client.

### 4. Streaming

- `interaction.created`: keep the ID for diagnostics only.
  `step.start{index, step}`: open a step buffer from the object; emit
  any text already in it.
- `step.delta{index, delta}`: apply the delta (below), emit a Dashi
  delta. `step.stop{index}`: marshal the buffer, decode as in section 3.
- `interaction.status_update` / `.completed`: keep the latest `usage`,
  `status`; completed ends the content, as `completed` when no event
  gave a terminal status.
- `error`: `providerhttp` stream failure, classified as in section 7.
  `done` / `[DONE]`: end; without a prior `interaction.completed`, error
  and keep the partial message. Other events: ignore, as Google asks.

Deltas: `text` appends to the last text block (a new block after a
non-text block); `thought_summary` appends to the summary;
`thought_signature` sets `signature`; `arguments_delta` appends to a raw
string parsed into `arguments` at `step.stop` (invalid JSON keeps `{}`
and marks the content partial, as `stream.go` does);
`text_annotation_delta` appends to the text block's `annotations`; media
blocks append whole. Any other delta, including one named after the step
type (`google_search_call`, `tool_search_result`, unknown ones), merges
field by field into the step (except `type`); this matches every
documented call and result delta, so a new step type needs no code. The
assembler maps each Google step index to the Dashi content indexes it
produced and emits `llm.Delta.Index` from that map, as `stream.go` does
for parts, so live updates match the final message (`FinalFactsAgree`).
Stream replay bytes are the marshalled buffer, since a stream never
sends a whole step.

### 5. Replay

`checkInteractionsReplay` (in `internal/providercontent`, for the `item`
and `message_part` units) mirrors the Responses rules. Interactions
history going to another provider needs no new code.

- **Guarantee.** Replay keeps Google's step boundaries. A step from a
  complete call replays byte-equal to Google's until the history is saved
  and reloaded, and JSON-equal after; one from a stream JSON-equal (same
  fields and values, signature unchanged).
- **`model_output` regrouping.** Consecutive contents with the same
  `step_index` and `step` are one step, sent once when blocks `0..n-1`
  are all present and unedited; if any is edited, the encoder sends a
  plain `model_output` step from the blocks' display copies.
- **Same origin** (provider, `google.interactions`, model, scope): send
  `Replay.Raw` unchanged if the display copy is unedited. Edited text, or
  an edited `function_call` without a `signature` (sent with the skip
  value), drops the replay and sends the display copy; an edited signed
  `function_call` fails Prepare, which says to remove the replay data.
  Reasoning and provider tool activity have no editable copy. These edits
  record no content change: `llm` allows `ContentChangeStripReplay` only
  for replay data from another destination.
- **Foreign origin**, including `gemini.New`'s history: the existing
  `Adapt` rules apply (reasoning omitted with
  `ContentChangeOmitReasoning`, completed provider tool
  activity omitted under `ProviderToolOmit`, other replay stripped,
  unknown opaque content refused, non-portable IDs remapped).
- **Unsigned tool calls.** A tool call without a usable Interactions
  signature (foreign, or an edited unsigned call) is always sent as a
  `function_call` step with `"signature":"skip_thought_signature_validator"`:
  the live check found that Interactions refuses a plain one with "missing
  thought_signature". The request bytes are in a fixture, so this is
  tested offline.

### 6. Unknown steps: the contract for tool search

Beyond PRD UC-5: `<name>_call` becomes `ProviderToolUse{ID: id, Name,
Type: step type, Input: arguments, Status, ServerName: server_name}`;
`<name>_result` becomes `ProviderToolResult{CallID: call_id, Type,
IsError: is_error}`, text items in `result` as `Output` blocks. Both
keep the raw step as `Replay` (unit item). Each `<name>_call` counts one
`llm.UnrecognizedMeter(type)`: unpriced, not free, until priced. Other
unknown steps (`ContentOpaque`) replay only to the same origin. The
tool-search track adds the request side, a display name, and a zero
meter price, and changes nothing here.

### 7. Usage, meters, catalog, and errors

Usage (`generateContent`'s rule, new names): `InputTokens` =
`total_input_tokens − total_cached_tokens + total_tool_use_tokens`;
`CacheReadInputTokens` = `total_cached_tokens`; `OutputTokens` =
`total_output_tokens + total_thought_tokens`; `ReasoningTokens` =
`total_thought_tokens`; `ToolUseInputTokens` = `total_tool_use_tokens`.

Meters, from steps: each non-empty query in
`google_search_call.arguments.queries` is one `MeterWebSearch`, and a
response with a search is one `MeterGroundedPrompt` (with no queries in
the steps, `grounding_tool_count` for `google_search` is used instead);
each `url_context_result` entry is one `MeterURLContext`; each
`code_execution_call` is one `MeterCodeExecution`; a response with a
`file_search_call` is one `MeterFileSearch`. The rules sit beside
`metadataMeters` in `meter.go`, sharing its comment.

`catalog/google.json` adds the destination `{"api":
"google.interactions", "endpoint": DefaultInteractionsEndpoint}` and
lists `google.interactions` in `apis` for each model on Google's
Interactions list, same prices and limits; Vertex gets no catalog facts,
as on `gemini.New`.

Errors: `ParseRejection` already reads `{"error":{"code","message"}}` into
`Code`; `errorReason` accepts `Code == "invalid_request"` beside
`INVALID_ARGUMENT` and keeps its context-window and media message rules.
429 codes (`rate_limit_exceeded`, `quota_exceeded`) map to
`ErrorRateLimited` by the existing status rules; 402 `payment_required`
is not retried. Stream `error` events go through
`providerhttp.StreamErrorCause` and `Classify`.

### 8. Tests and PR plan

- **Unit**, with fixtures in `testdata/interactions/` recorded once from
  live calls (text; streamed tool call with a thought; Google Search with
  annotations; error body; cut stream) plus a hand-edited unknown step.
  A streamed and a non-streamed fixture each replay to the expected step
  JSON, including a two-block `model_output` step next to another; also
  request bytes, adjustments, budget table, decoding, stream indexes and
  equality, replay edits, foreign history, meters, usage.
- **Contract:** `interactions_contract_test.go` runs the contract cases
  (reminders, final facts, catalog, missing key, key isolation, tool ID
  remap, timeouts) on the Interactions client.
  `ExampleNewInteractions` runs a turn on an `httptest` fixture server,
  with checked output.
- **Live** (tag `live`, a few small calls): the PRD's Success probes;
  `ForeignHistory` also runs the section 5 unsigned-call check; a Vertex
  smoke test runs only if `GOOGLE_CLOUD_PROJECT` and ADC exist.

PRs: (1) `feat(gemini): run chat on the Interactions API`: sections 1-8
for the API-key client, guides, CHANGELOG (PRD R-5). (2) `feat(gemini):
Interactions on Vertex AI and in the CLI`: Vertex fields,
`vertexAuth` (the Vertex video client moved onto it), the CLI `api` value, guide
lines.

### 9. Alternatives, tradeoffs, open questions

Rejected (product ones are in the PRD): one `llm.Content` per
`model_output` step (new content shape); merging adjacent `model_output`
blocks (breaks Google's steps); a codec shared with `generateContent`
(no field name or signature place in common). Tradeoffs: two codecs;
rebuilt stream bytes could miss a field sent only in an unusual delta
(the merge and equality fixture limit this); budget thresholds guess at
Google's. Open questions are the PRD's risks, settled by part 1's live
probes; prices are compared before part 1 merges.
