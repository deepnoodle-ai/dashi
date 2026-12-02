# Run Gemini agents on the Interactions API

Status: In review\
PRD PR: #417  Implementation PR: TBD  Updated: 2026-12-02\
Spec: [design/gemini-interactions-chat.md](../design/gemini-interactions-chat.md)

## Problem

A Go developer runs Gemini agents with Dashi. Google now ships its new
agent features on the Interactions API only: tool retrieval (tool search),
remote MCP servers, and managed agents. Google calls `generateContent`
"legacy" since Interactions went GA in June 2026. Dashi sends Gemini model
calls through `generateContent` only, so the developer cannot reach these
features. The tool-search track needs this path for Gemini native tool
search.

## Context

- **Dashi today.** `gemini.New` speaks `generateContent` through Google's
  Go SDK, on the Gemini API (API key) or Vertex AI (Application Default
  Credentials), with signed-part replay, streaming, provider tools, meters,
  error reasons, and catalog facts. `gemini.NewInteractionsMedia` already
  calls Interactions for images and video, with raw HTTP.
- **Interactions** (https://ai.google.dev/api/interactions-api). A call
  returns a list of typed **steps**: `thought` (signed), `model_output`,
  `function_call`, and a call/result pair for each Google-run tool. With
  `store: false`, the client sends the whole history back as steps, each
  model step unchanged, or Google returns 400. Usage, streaming events,
  tool choice, and errors have new shapes. There is no temperature and no
  thinking budget. Caching is implicit only.
- **Vertex AI** offers Interactions on the same project and credentials
  as `generateContent`, in the `global`, `us`, and `eu` locations only.
- **Comparable libraries.** Google's SDKs default to `store: true`; their
  issues show broken chains, slower first text, and replay 400s. Dashi's
  OpenAI Responses client has the same shape (typed items, stateless).

## Users and job

**Primary:** a Go developer who runs Gemini agents with Dashi. Job: use
Google's newest Gemini agent features without losing what works today:
streaming, tools, reasoning, Spend, live updates, and replay.

## Concepts

- **Interactions client:** a Gemini model client that uses the
  Interactions API. It is a drop-in `Runner.Client`. Its API name is
  `google.interactions`, beside `google.generate_content`.

No other new concept. Google calls the typed items of a call "steps".
They are not Dashi turn steps: Dashi records them as message content.
Google-run tool steps appear as provider tool activity, and steps Dashi
does not know appear as opaque content, as on other providers.

## Feature parity

| Feature | `gemini.New` | `gemini.NewInteractions` |
|---|---|---|
| Streaming, tools, tool choice, media input | yes | yes |
| Reasoning effort and summaries, signed replay | yes | yes |
| Reasoning budget | yes | mapped to a thinking level, with a warning |
| Temperature | yes | omitted with a warning |
| Native `OutputSchema` | refused | refused |
| Usage, Spend, implicit cache reads | yes | yes |
| Google Search, URL context, code execution, file search | yes | yes |
| Output citations | no | yes |
| Vertex AI (ADC) | yes | yes (global, us, eu) |
| Remote MCP, tool search | no | later (issue, tool-search track) |

## Use cases

### UC-1: Switch an agent with one change

```go
client, err := gemini.NewInteractions(gemini.InteractionsConfig{}) // was gemini.New(gemini.Config{})
runner := dashi.Runner{Client: client, Tools: tools}
out, err := runner.Run(ctx, dashi.Turn{}, dashi.Start{
    Agent: dashi.Agent{Model: "gemini-4-hydrogen"},
    Input: []llm.Message{llm.UserMessage(llm.Text("What is the weather in Paris?"))},
})
```

Acceptance:
- [ ] The zero `InteractionsConfig` reads `GEMINI_API_KEY`, then
      `GOOGLE_API_KEY`, and calls `DefaultInteractionsEndpoint`. With no
      key, the first call fails before dispatch with `llm.ErrNoAPIKey`.
- [ ] `InteractionsConfig{Vertex: true}` resolves `Project`, `Location`,
      and `CredentialScope` as `gemini.Config` does and sends an ADC token.
      A location other than `global`, `us`, or `eu` fails `NewInteractions`
      with a message that lists them.
- [ ] `client.API()` is `"google.interactions"`; the turn records it.
- [ ] Streamed text, reasoning, and tool-call deltas reach live updates.
      Their indexes match the final message content.
- [ ] Every request sends `store: false` and no `previous_interaction_id`.
- [ ] `out.Spend` has input, cached, output, reasoning, and tool-use
      tokens and a cost from the catalog for each catalog Gemini model on
      the API-key endpoint. Vertex gets model facts from `Models`, as on
      `gemini.New`.
- [ ] A Start with an empty model gets the catalog default for "google".

### UC-2: Continue a multi-turn session with tools

The developer runs a session of several turns with local tool calls,
reasoning, and Google Search on the Interactions client.

Acceptance:
- [ ] Each request carries the full history as steps. Model steps
      replay under the spec's guarantee (section 5): Google's step
      boundaries, byte-equal from a complete call, JSON-equal from a
      stream, signatures unchanged. No call returns 400.
- [ ] A session that started on `gemini.New`, Anthropic, or OpenAI
      continues on the Interactions client with no 400. Text, tool calls,
      and tool results carry over; reasoning and Google-run tool activity
      from the old destination are omitted, and each omission is a
      recorded content change. Tool calls without an Interactions
      signature follow the rule in "Replay and history".
- [ ] A session continues from Interactions to another provider the same
      way. An unknown step that is not tool activity (UC-5) blocks the
      handoff: Prepare fails with an error that names the step type.
- [ ] A host replays a recorded Turn and gets the same facts.

### UC-3: Reasoning and structured output

Acceptance:
- [ ] `Reasoning.Effort` sends `thinking_level`, fitted to the model's
      levels as on `generateContent`. `ReasoningSummary` sends
      `thinking_summaries` `auto` or `none`.
- [ ] `Reasoning.BudgetTokens` sends a `thinking_level` by the
      [spec's budget rule](../design/gemini-interactions-chat.md#2-request-building),
      with a reasoning adjustment that records the budget and the level
      sent.
- [ ] `Temperature` is omitted with an adjustment, because Interactions
      has no such field.
- [ ] A Start with `OutputSchema` completes through `dashi_submit_output`,
      as on `generateContent`.

### UC-4: Google-run tools

```go
search := gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{})
runner := dashi.Runner{Client: client, Tools: tool.List(search, weather)}
```

Acceptance:
- [ ] The existing Google Search, URL context, code execution, and file
      search constructors work on both clients. Their tools keep recording
      `API: "google.generate_content"`; the Interactions client accepts
      that value as well as `google.interactions`.
- [ ] Their steps record as provider tool use and result, with the same
      meters as on `generateContent` (web searches, URL fetches, code runs,
      file searches).
- [ ] URL, file, and place annotations on text become text citations.

### UC-5: A step Dashi does not know yet (typed passthrough)

Google adds a step type, for example `tool_search_call`. The tool-search
track then adds only the request side (`tool_search`, `defer_loading`).

Acceptance:
- [ ] A new `<name>_call` / `<name>_result` step records as provider tool
      use / result with `Type` set to the step type. `Name` is the step's
      own `name` field when present, else `<name>`. Any other unknown
      step records as opaque content. Neither fails the call.
- [ ] Both replay to the same destination under the spec's guarantee.
- [ ] On handoff to another destination, unknown provider tool activity is
      omitted with a content change. Unknown opaque content keeps today's
      rule: Prepare refuses it.

### UC-6: Failures

Acceptance:
- [ ] A rejected call carries the same error categories and reasons as
      `generateContent` (rate limit, quota, context window, media), read
      from the Interactions error body.
- [ ] A stream that ends without `interaction.completed` returns an error
      and keeps the partial message.
- [ ] Status `incomplete` or `requires_continuation` stops as max tokens.

## Replay and history

- Dashi owns history. Each request sends every earlier message as steps:
  user messages as `user_input`, tool results as `function_result`, and
  each model step as Google sent it (JSON-equal when streamed; see the
  spec's section 5 for the guarantee).
- Edited text or arguments drop the private bytes only where no signature
  depends on them, as on `generateContent`. An edited signed step fails
  Prepare with a message that says to remove its replay data.
- Content from another API or provider follows the Runner's handoff rule:
  portable content carries over, reasoning and provider tool activity are
  omitted and recorded, unknown opaque content is refused.
- **Tool calls without an Interactions signature** (from `gemini.New` or
  another provider) go as plain `function_call` steps, or with Google's
  validator-skip signature if the live check needs it (spec section 5).
  Either way the turn does not fail.

## Requirements

- R-1: `gemini.NewInteractions` returns an `llm.Client` that passes the
  Gemini module's contract tests (reminders, complete-versus-stream facts,
  catalog, missing key, key isolation, timeouts, tool ID remap, error
  reasons) and the live probes named in Success.
- R-2: Prepare freezes the request body; Send dispatches those bytes.
- R-3: The catalog lists `google.interactions` for each documented model,
  with the same prices, limits, and thinking levels.
- R-4: A CLI settings destination may use `"api": "google.interactions"`.
  The built-in "google" destination stays on `generateContent`.
- R-5: An `Example*` test, `docs/guides` (model calls, tools, packages),
  and a CHANGELOG entry show the new client. The guide says which
  constructor to choose: `NewInteractions` for Interactions-only features,
  `New` otherwise.

## Not in scope

- Remote MCP (`mcp_server`). Replaying Google's own MCP result returns 400
  today (python-genai#3313), and Google says Gemini 3 lacks it. Dashi's
  `mcp` package already runs MCP servers as local tools. One issue tracks it.
- Vertex express mode (API key on Vertex). `gemini.New` refuses an API key
  with Vertex; both clients stay alike.
- Tool search. The tool-search track adds it on top of UC-5.
- Native `OutputSchema` (`response_format`). It stays refused, as on
  `generateContent`; one issue tracks it.
- Stored interactions, `previous_interaction_id`, background runs, long
  output past the 65,536-token cap, managed agents (Deep Research).
- Google Maps and computer use tools.
- Images, audio, or documents inside tool results (text only, as today).

## Decisions

- **A separate constructor, `NewInteractions`**, as `NewInteractionsMedia`
  and the OpenAI `responses` / `completions` split do. Rejected: an API
  field on `gemini.Config`, whose `{model}:generateContent` endpoint field
  would not apply.
- **`generateContent` stays the default** for `gemini.New` and the CLI.
  Interactions becomes the default when (a) the Success probes pass on
  both clients for one release, (b) an app runs Interactions for a release
  with no replay 400 or decode failure, and (c) Google prices both APIs the
  same. Rejected: switching some models now, before live use.
- **Always stateless, no knob.** Dashi owns history; storage adds latency,
  retention, and broken chains. Rejected: a `Store` field.
- **Raw HTTP, not the Go SDK's Interactions client.** The pinned SDK lacks
  new step types, re-bills on automatic continuation, and fails a whole
  response on one unknown value. Replay needs Google's own step JSON.
- **Default endpoint `/v1beta`.** The main purpose of this path is tool
  retrieval, which is on `/v1beta` only, and Dashi is pre-release.
  `Endpoint` selects `/v1`; the guide says the default is beta.
- **Vertex through the existing settings** (UC-1), reusing `gemini.New`'s
  host and ADC code. The effort is small.
- **Generic server tool steps.** Any `_call`/`_result` step pair is
  provider tool activity, so a session can move to another provider.
  Rejected: opaque for all unknown steps, which would block handoff.
- **Adjust what Interactions lacks.** A reasoning budget becomes a
  thinking level by the spec's budget rule; temperature is omitted. Both
  are recorded, so agents keep running. Rejected: failing the request.
- **No long output.** `max_output_tokens` is fitted to the catalog limit,
  so `requires_continuation` occurs only past it.
- **Text-only tool results, sent as a content list**, because a bare list
  fails silently (python-genai#1906).

## Success

These live probes pass on `gemini.New` and on `NewInteractions` with the
same model, with recorded runs in the PR (the last two run on
`NewInteractions` only):

- `AgentTurn`: the model calls the same local tool and the turn ends.
- `StructuredOutput`: the output validates against the schema.
- `LiveFinalFacts`: complete and streamed calls report the same facts.
- `LiveErrorReasons`: the context-window probe gets the same reason.
- `MultiTurnReplay` (new): three turns with a tool call, reasoning, and
  Google Search; no 400.
- `ForeignHistory` (new): a session with tool calls from `gemini.New`
  continues on Interactions; no 400.

Spend on both clients uses the same catalog prices. `gemini.New`'s tests
pass unchanged.

## Risks and open questions

- Mixed Google-run tools and functions can return 400 asking for
  `include_server_side_tool_invocations` (python-genai#2761). The
  `MultiTurnReplay` probe covers this mix; the request sends the field if
  Google needs it.
- Docs disagree on signatures on `function_call`. Replaying each model
  step's own JSON covers both readings.
- Vertex Interactions is newer; a manual check runs where ADC is set up.

No question blocks the build.
