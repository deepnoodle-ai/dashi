# Gemini chat on the Interactions API

**Status:** In review · **Author:** Claude · **Date:** 2026-12-02\
**PRD:** [gemini-interactions-chat](../prds/gemini-interactions-chat.md)\
**Workflow:** spec, then build in parallel, stacked on the PRD branch.

## Context

This spec adds a second Gemini model client that speaks the Interactions
API with raw HTTP, as `openai/responses` does. The PRD holds the problem
and the product decisions; wire facts come from
https://ai.google.dev/api/interactions-api (read 2026-12-02).

## Proposal

### 1. Files and types

In `providers/google/gemini`:

| File | Holds |
|---|---|
| `interactions.go` | `InteractionsConfig`, `InteractionsClient`, `NewInteractions`, `Provider`, `API`, `ModelInfo`, `Prepare`, `Send` |
| `interactions_request.go` | messages to steps, tools, `generation_config` |
| `interactions_response.go` | steps to content, status, usage, meters, citations |
| `interactions_stream.go` | the SSE step assembler |
| `vertex.go` | `vertexTransport`, the ADC transport shared with `sdk.go` |
| `reason.go` | `errorReason` also reads the Interactions error body |

```go
type InteractionsConfig struct {
    Provider        string // "" means "google", or "google-vertex" with Vertex
    APIKey          string // as Config; never read for Vertex
    Vertex          bool   // Project, Location, CredentialScope as in Config
    Project         string
    Location        string // global, us, or eu; others fail NewInteractions
    CredentialScope string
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
With Vertex and no `Client`, `vertexTransport` wraps the default transport
with `httptransport.AddAuthorizationMiddleware` and the quota-project
header, as `sdk.go` does today; `sdk.go` then calls the same helper. ADC is
found on the first send, so a missing credential fails before dispatch.
`InteractionsAPI`'s doc comment widens to "chat, image, and video".

Elsewhere: `internal/providercontent` gets an `interactions_replay.go`
case in `checkReplay`; `catalog/google.json` gets the destination and API
entries (section 7); `cmd/dashi` accepts `"google.interactions"` in
`destinations.go` and builds the client in `destination_clients.go`.

### 2. Request building

Prepare runs `providercontent.Adapt`, then `Fit`, then encodes, then
`providerhttp.Prepare` freezes the bytes (which adds `stream`):

```json
{"model":"gemini-4-hydrogen","store":false,"system_instruction":"...",
 "input":[{"type":"user_input","content":[{"type":"text","text":"Hi"}]}, ...],
 "tools":[{"type":"function","name":"get_weather","description":"...","parameters":{}},
          {"type":"google_search"}],
 "generation_config":{"max_output_tokens":8192,"thinking_level":"high",
   "thinking_summaries":"auto","stop_sequences":["END"],"tool_choice":"any"}}
```

| Dashi | Wire |
|---|---|
| system messages and system reminders | `system_instruction` string, joined as on `generateContent` |
| user text and media | `user_input` with `text`, `image`, `document`, `audio`, `video` blocks (`data` or `uri`, `mime_type`) |
| tool result | `function_result{call_id, name, is_error, result:[{type:"text",text}]}` |
| assistant content with Interactions replay | the recorded step (section 5) |
| foreign tool call | `function_call{id, name, arguments}` (section 5) |
| function tool | `{type:"function", name, description, parameters}` |
| Google tools | `google_search`, `url_context`, `code_execution`, `file_search{file_search_store_names, top_k, metadata_filter}` |
| `ToolChoice` auto / none / any / named | `auto` / `none` / `any` / `{allowed_tools:{mode:"any", tools}}` |
| `MaxTokens` | `max_output_tokens`, fitted to the catalog limit |
| `Reasoning.Effort` | `thinking_level`, fitted to the model's levels |
| `Reasoning.BudgetTokens` | `thinking_level` from the table below |
| `ReasoningSummary` | `thinking_summaries` `auto` or `none` |
| `Temperature` | omitted; `AdjustmentOmit` on `SettingTemperature` |

`providerTool` accepts a spec whose `API` is `API` or `InteractionsAPI`,
bound by the existing `boundTo` rule, so one constructor serves both
clients. The tools keep recording `google.generate_content`; a later tool
that only Interactions knows records `InteractionsAPI`, and `gemini.New`
refuses it through its existing API check. Only this request-building
check reads a tool's `API`; replay and handoff compare the content's
replay origin, which records the client's API. Under `auto` with both
Google tools and functions, `tool_choice` is omitted, because Google's
default there is `validated` and `auto` is refused. Parallel tools, native
`OutputSchema`, citation input, and image detail are refused as on
`generateContent`.

**Budget to level.** This is the one rule; the PRD links here. Google
documents no thresholds, so Dashi owns this table. A budget gets the level
of the first column whose limit is at or above it: 1,024 gives `minimal`,
2,000 gives `low`, 40,000 gives `xhigh`. It is not the level whose limit is
nearest by value. `Fit` then moves that level to the model's nearest
supported level. The client always records an `AdjustmentClamp` on
`SettingReasoning` with the budget as `Requested` and the level sent as
`Effective`, because a level does not bound tokens.

| Budget tokens | ≤ 1,024 | ≤ 4,096 | ≤ 16,384 | ≤ 32,768 | larger |
|---|---|---|---|---|---|
| `thinking_level` | `minimal` | `low` | `medium` | `high` | `xhigh` |

### 3. Response decoding

One wire step becomes one `llm.Content` with `Replay` unit
`llm.OpaqueUnitItem`, except `model_output`, whose content blocks each
become one `llm.Content` (Dashi's message content is block-level) with
unit `llm.OpaqueUnitMessagePart`. Its `Raw` is
`{"step": <the whole step>, "step_index": k, "block": i}`, so replay can
rebuild Google's step boundaries (section 5).

| Step | Content |
|---|---|
| `thought` | `ContentReasoning`, summary text, empty text when signature-only |
| `model_output` blocks | text (annotations become `Citations`), image, other blocks |
| `function_call` | `ToolCall{ID, Name, Input: arguments}` |
| `google_search`, `url_context`, `code_execution`, `file_search`, `google_maps` call / result | `ProviderToolUse` / `ProviderToolResult` |
| any other `<name>_call` / `<name>_result` | the same, generically (section 6) |
| any other type | `ContentOpaque`, `Type` = step type |

Status sets the stop: `completed` and `requires_action` give
`StopToolUse` when a `function_call` step exists (Google warns the status
may not say so), else `StopFinished`; `incomplete` and
`requires_continuation` give `StopOutputLimit`; `failed` with a blocked
code (`safety`, `recitation`, `prohibited_content`, ...) in `errors[]`
gives `StopRefusal` with that code as `Stop.Raw`; other `failed` returns
an error with the first `errors[]` message; `cancelled` gives `StopOther`.
Output size is capped at the media client's 64 MiB.

### 4. Streaming

| Event | Action |
|---|---|
| `interaction.created` | record the interaction ID for diagnostics only |
| `step.start{index, step}` | open a step buffer from the object; emit any text already in it |
| `step.delta{index, delta}` | apply the delta (below) and emit a Dashi delta |
| `step.stop{index}` | close the step: marshal the buffer, decode it as in section 3 |
| `interaction.status_update` / `.completed` | keep the latest `usage` and `status`; completed ends the content |
| `error` | `providerhttp` stream failure, classified as in section 8 |
| `done` / `[DONE]` | end; without a prior `interaction.completed`, error and keep the partial message |
| other | ignore, as Google asks |

Delta rules: `text` appends to the step's last text block (a new block
after a non-text block); `thought_summary` appends to the summary;
`thought_signature` sets `signature`; `arguments_delta` appends to a raw
string that is parsed into `arguments` at `step.stop` (invalid JSON keeps
`{}` and marks the content partial, as `stream.go` does);
`text_annotation_delta` appends to the text block's `annotations`; media
blocks append whole. Any other delta, including one named after the step
type (`google_search_call`, `tool_search_result`, unknown ones), is
merged field by field into the step, except `type`. That matches every
documented call and result delta, so a new step type replays without code.

**Delta indexes.** Dashi's content index is not Google's step index. The
assembler maps each step index to the content indexes it produced and
emits `llm.Delta.Index` from that map, as `stream.go` does for parts, so
live updates line up with the final message (`FinalFactsAgree`).

**Replay bytes from a stream** are the marshalled buffer, not Google's
literal bytes, because a stream never sends a whole step (section 5).

### 5. Replay

`checkInteractionsReplay` (in `internal/providercontent`, for the `item`
and `message_part` units) mirrors the Responses rules:

- **Guarantee.** Replay keeps Google's step boundaries. A step from a
  complete (non-streamed) call replays byte-equal to the step Google sent.
  A step from a stream replays JSON-equal to it: the same fields and
  values, signature unchanged.
- **`model_output` regrouping.** Consecutive contents with the same
  `step_index` and `step` are one step: when blocks `0..n-1` are all
  present and unedited, the encoder sends `step` once. When any block is
  edited, the encoder sends a plain `model_output` step built from the
  display copies of that step's blocks, with `ContentChangeStripReplay`.
- **Same origin** (provider, `google.interactions`, model, scope): send
  `Replay.Raw` unchanged. Known steps check that the display copy is
  unedited. Edited `model_output` text drops the replay and sends the
  display copy, with `ContentChangeStripReplay`. An edited `function_call`
  does the same when its raw step has no `signature`; with one, Prepare
  fails and says to remove the replay data. Reasoning and provider tool
  activity have no editable copy.
- **Foreign origin**, including `gemini.New`'s history: the existing
  `Adapt` rules apply. Reasoning is omitted (`ContentChangeOmitReasoning`),
  completed provider tool activity is omitted under `ProviderToolOmit`,
  other replay is stripped (`ContentChangeStripReplay`), unknown opaque
  content is refused, and IDs outside the portable subset are remapped.
- **Unsigned tool calls.** A foreign tool call is sent as a plain
  `function_call` step. Interactions docs say signatures live on `thought`
  and Google-run tool steps only. `generateContent` documents a skip value
  for calls it did not generate (`skip_thought_signature_validator`) and
  checks only the current turn. Part 1's live check (section 9) sends both
  forms; if the plain form gets "missing thought_signature", the encoder
  adds `"signature":"skip_thought_signature_validator"` to foreign
  `function_call` steps only. The verdict and the request bytes go into a
  fixture, so the choice is tested offline.

Interactions history going to another provider needs no new code.

### 6. Unknown steps: the contract for tool search

For a step type the client does not name:

- `<name>_call` becomes `ProviderToolUse{ID: id, Name, Type: step type,
  Input: arguments, Status}`. `Name` is the step's `name` field when it is
  a non-empty string, else `<name>`. `ServerName` comes from `server_name`.
- `<name>_result` becomes `ProviderToolResult{CallID: call_id, Type,
  IsError: is_error}`; text items in `result` become `Output` blocks.
- Both keep the raw step as `Replay` (unit item) and replay under the
  section 5 guarantee.
- Each `<name>_call` counts one `llm.UnrecognizedMeter(type)`, so it shows
  as unpriced, not free, until a track prices it.
- Anything else becomes `ContentOpaque{Type: step type}` and replays only
  to the same origin.

The tool-search track adds the request side, a display name, and a zero
price for its meter, and changes nothing here.

### 7. Usage, meters, and catalog

| Usage | From |
|---|---|
| `InputTokens` | `total_input_tokens − total_cached_tokens + total_tool_use_tokens` |
| `CacheReadInputTokens` | `total_cached_tokens` |
| `OutputTokens` | `total_output_tokens + total_thought_tokens` |
| `ReasoningTokens` | `total_thought_tokens` |
| `ToolUseInputTokens` | `total_tool_use_tokens` |

This is `generateContent`'s rule with new names. Meters come from steps:
each non-empty query in `google_search_call.arguments.queries` is one `MeterWebSearch`, and a
response with a search is one `MeterGroundedPrompt`; when the steps carry
no queries, `grounding_tool_count` for `google_search` is used instead.
Each `url_context_result` entry is one `MeterURLContext`; each
`code_execution_call` is one `MeterCodeExecution`; a response with a
`file_search_call` is one `MeterFileSearch`. The rules sit beside
`metadataMeters` in `meter.go` and share its comment.

`catalog/google.json` adds the destination `{"api":
"google.interactions", "endpoint": DefaultInteractionsEndpoint}` and lists
`google.interactions` in `apis` for each model on Google's Interactions
model list, with the same prices and limits. Vertex gets no catalog facts,
as on `gemini.New`.

### 8. Error reasons

`ParseRejection` already reads `{"error":{"code","message"}}` into `Code`. `errorReason` accepts `Code == "invalid_request"`
beside `INVALID_ARGUMENT` and keeps its message rules for context window
and media. 429 codes (`rate_limit_exceeded`, `quota_exceeded`) map to
`ErrorRateLimited` through the existing status rules; 402
`payment_required` is not retried. Stream `error` events go through
`providerhttp.StreamErrorCause` and `Classify`.

### 9. Tests

- **Unit, with fixtures** in `testdata/interactions/`, recorded once from
  live calls (text; streamed tool call with a thought; Google Search with
  annotations; error body; cut stream) plus a hand-edited unknown step.
  A streamed fixture and a non-streamed fixture each replay to the
  expected step JSON, including a `model_output` step with two blocks
  next to another `model_output` step. They also check request bytes, adjustments, the budget table, decoding,
  stream indexes and equality, replay edits, foreign history, meters, usage.
- **Contract tests** in the Gemini module: the cases in `contract_test.go`,
  `missing_key_test.go`, `credential_isolation_test.go`,
  `tool_id_remap_test.go`, and the timeout tests run against both clients
  through one table of constructors.
- **Example**: `ExampleNewInteractions` runs a turn against an
  `httptest` server that serves a fixture, with checked output.
- **Live** (build tag `live`, a few small calls): the probes in the PRD's
  Success section; `ForeignHistory` also runs the unsigned-call check in
  section 5. A Vertex smoke test runs only when `GOOGLE_CLOUD_PROJECT` and
  ADC exist.

### 10. PR plan

Two implementation PRs, stacked on the PRD branch:

1. `feat(gemini): run chat on the Interactions API`: sections 1-9 for the
   API-key client, with guides and the CHANGELOG entry (PRD R-5).
2. `feat(gemini): Interactions on Vertex AI and in the CLI`: the Vertex
   fields, `vertexTransport` (with `sdk.go` moved onto it), the CLI `api`
   value, and guide lines for both.

## Alternatives considered

Product-level alternatives are in the PRD's Decisions. Design-level:

- **One `llm.Content` per `model_output` step**, holding all its blocks.
  Dashi content is one block, so text and images in one step would need a
  new content shape. Each block's replay carries its step instead.
- **Merge adjacent `model_output` blocks into one step.** Simpler, but
  replay would no longer match Google's steps.
- **Shared codec with `generateContent`.** The wire shapes differ in
  every field name and in where signatures live.

## Tradeoffs and consequences

- Two Gemini codecs to maintain; fixes to one may need the other.
- Streamed replay bytes are rebuilt, so a Google field that arrives only
  in an unusual delta could be missed. The field-by-field merge and the
  equality fixture limit this.
- Dashi's budget thresholds guess at Google's own mapping.

## Open questions

The PRD's risks list them. Part 1's live probes decide
`include_server_side_tool_invocations` and plain versus skip-signature
foreign calls (section 5); prices are compared before part 1 merges.
