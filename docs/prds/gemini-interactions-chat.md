# Run Gemini agents on the Interactions API

Status: Shipped in #429, #431, and #442\
PRD PR: #417  Implementation PRs: #429, #431, #442  Updated: 2026-12-02\
Spec: [design/gemini-interactions-chat.md](../design/gemini-interactions-chat.md)

## Problem

A Go developer runs Gemini agents with Dashi and wants Google's newest
agent features (tool retrieval, remote MCP servers, managed agents)
without losing streaming, tools, reasoning, Spend, live updates, or
replay. Google ships them on the Interactions API only, and calls
`generateContent` "legacy" since Interactions went GA in June 2026. Dashi
sends Gemini model calls through `generateContent` only (`gemini.New`,
on Google's Go SDK); `gemini.NewInteractionsMedia` already calls
Interactions for images and video, with raw HTTP. The tool-search track
needs this path for Gemini native tool search.

[Interactions](https://ai.google.dev/api/interactions-api) calls return
typed **steps**: `thought` (signed), `model_output`, `function_call`,
and a call/result pair per Google-run tool. With `store: false`, the
client sends the whole history back, each model step unchanged, or
Google returns 400. No temperature, no thinking budget, implicit caching
only. Vertex AI offers it on the same project and credentials, in
`global`, `us`, and `eu` only.

## Concepts and parity

The one new concept is the **Interactions client:** a drop-in Gemini
`Runner.Client` with API name `google.interactions` (beside
`google.generate_content`). Google's "steps" are not Dashi turn steps:
Dashi records them as message content, Google-run tool steps as provider
tool activity, unknown steps as opaque content, as on other providers.

`gemini.NewInteractions` matches `gemini.New` on streaming, tools, tool
choice, media input, reasoning effort and summaries, signed replay,
usage, Spend, implicit cache reads, Google Search, URL context, code
execution, file search, and Vertex AI with Application Default
Credentials (global, us, eu only).
Interactions maps a reasoning budget to a thinking level and omits
temperature, each with a warning (UC-3), and adds output citations
(UC-4). Native `OutputSchema` (`response_format`) followed on both
clients in #416. Remote MCP (one issue) and tool search (the tool-search track, on top of UC-5) come
later.

## Use cases

### UC-1: Switch an agent with one change

- [x] The zero `InteractionsConfig` reads `GEMINI_API_KEY`, then
      `GOOGLE_API_KEY`, and calls `DefaultInteractionsEndpoint`; with no
      key, the first call fails before dispatch with `llm.ErrNoAPIKey`.
- [x] `InteractionsConfig{Vertex: true}` resolves `Project`, `Location`,
      and `CredentialScope` as `gemini.Config` does (an empty scope
      defaults to `project:` + Project) and sends an ADC token. A
      `us-*` or `europe-*` region goes to `us` or `eu` with a recorded
      `location` adjustment; any other location outside `global`, `us`,
      and `eu` fails `NewInteractions` with a message that names its
      source and lists them.
- [x] `client.API()` is `"google.interactions"`; the turn records it.
- [x] Streamed text, reasoning, and tool-call deltas reach live updates,
      with indexes that match the final message content.
- [x] Every request sends `store: false` and no `previous_interaction_id`.
- [x] `out.Spend` has input, cached, output, reasoning, and tool-use
      tokens and a catalog cost for each catalog Gemini model on the
      API-key endpoint; Vertex gets model facts from `Models`, as on
      `gemini.New`.
- [x] A Start with an empty model gets the catalog default for "google".

The one change:

```go
client, err := gemini.NewInteractions(gemini.InteractionsConfig{}) // was gemini.New(gemini.Config{})
runner := dashi.Runner{Client: client, Tools: tools}
out, err := runner.Run(ctx, dashi.Turn{}, dashi.Start{
    Agent: dashi.Agent{Model: "gemini-4-hydrogen"},
    Input: []llm.Message{llm.UserMessage(llm.Text("What is the weather in Paris?"))},
})
```

### UC-2: Continue a multi-turn session with tools

Several turns with local tool calls, reasoning, and Google Search. Dashi
owns history; replay and edit rules are in
[spec section 5](../design/gemini-interactions-chat.md#5-replay).

- [x] Each request sends every earlier message as steps; model steps
      replay under the spec's guarantee (Google's step boundaries,
      byte-equal from a complete call, JSON-equal from a stream,
      signatures unchanged). No call returns 400.
- [x] A session from `gemini.New`, Anthropic, or OpenAI continues with no
      400: text, tool calls, and tool results carry over; reasoning and
      Google-run tool activity are omitted, each a recorded content
      change. Tool calls without an Interactions signature go with Google's
      validator-skip signature, which the live check showed is needed;
      the turn does not fail.
- [x] A session continues from Interactions to another provider the same
      way. An unknown step that is not tool activity (UC-5) blocks the
      handoff: Prepare fails with an error that names the step type. Text
      with citations, as in Google Search answers, hands off without its
      citations (issue #426).
- [ ] A host replays a recorded Turn and gets the same facts.

### UC-3: Reasoning and structured output

- [x] `Reasoning.Effort` sends `thinking_level`, fitted to the model's
      levels as on `generateContent`; `ReasoningSummary` sends
      `thinking_summaries` `auto` or `none`.
- [x] `Reasoning.BudgetTokens` sends a `thinking_level` by the
      [spec's budget rule](../design/gemini-interactions-chat.md#2-request-building),
      with a reasoning adjustment recording the budget and level sent.
- [x] `Temperature` is omitted with an adjustment (no such field).
- [x] A Start with `OutputSchema` completes through `dashi_submit_output`,
      as on `generateContent`.

### UC-4: Google-run tools

- [x] The existing Google Search, URL context, code execution, and file
      search constructors work on both clients. Their tools keep
      recording `API: "google.generate_content"`, which the Interactions
      client accepts as well as `google.interactions`.
- [x] Their steps record as provider tool use and result, with
      `generateContent`'s meters (web searches, URL fetches, code runs,
      file searches).
- [x] URL, file, and place annotations on text become text citations.

### UC-5: A step Dashi does not know yet (typed passthrough)

Google adds a step type, such as `tool_search_call`; the tool-search
track adds only the request side (`tool_search`, `defer_loading`).

- [x] A new `<name>_call` / `<name>_result` step records as provider tool
      use / result with `Type` set to the step type and `Name` from the
      step's `name` field, else `<name>`. Any other unknown step records
      as opaque content. Neither fails the call.
- [x] Both replay to the same destination under the spec's guarantee.
- [x] On handoff, unknown provider tool activity is omitted with a
      content change; unknown opaque content is refused by Prepare, as
      today.

### UC-6: Failures

- [x] A rejected call carries `generateContent`'s error categories and
      reasons (rate limit, quota, context window, media), read from the
      Interactions error body.
- [x] A stream that ends without `interaction.completed` returns an error
      and keeps the partial message.
- [x] Status `incomplete` or `requires_continuation` stops as max tokens.

## Requirements

- R-1: `gemini.NewInteractions` returns an `llm.Client` that passes the
  Gemini module's contract tests (reminders, complete-versus-stream facts,
  catalog, missing key, key isolation, timeouts, tool ID remap, error
  reasons) and the Success probes.
- R-2: Prepare freezes the request body; Send dispatches those bytes.
- R-3: The catalog lists `google.interactions` for each documented model,
  with the same prices, limits, and thinking levels.
- R-4: A CLI settings destination may use `"api": "google.interactions"`;
  the built-in "google" destination stays on `generateContent`.
- R-5: An `Example*` test, `docs/guides` (model calls, tools, packages),
  and a CHANGELOG entry show the new client; the guide says to use
  `NewInteractions` for Interactions-only features, `New` otherwise.

## Not in scope

- Remote MCP (`mcp_server`): replaying Google's MCP result returns 400
  (python-genai#3313), Google says Gemini 3 lacks it, and Dashi's `mcp`
  package runs MCP servers locally. Both reasons later changed:
  [remote MCP PRD](gemini-remote-mcp.md).
- Vertex express mode (API key on Vertex): `gemini.New` refuses it too.
- Stored interactions, `previous_interaction_id`, background runs, long
  output past the 65,536-token cap, managed agents (Deep Research);
  Google Maps and computer use tools; images, audio, or documents inside
  tool results (text only, as today).

## Decisions

- **A separate constructor, `NewInteractions`**, like
  `NewInteractionsMedia` and OpenAI's `responses` / `completions`.
  Rejected: an API field on `gemini.Config`, whose endpoint would not
  apply.
- **`generateContent` stays the default** for `gemini.New` and the CLI
  until (a) the Success probes pass on both clients for one release, (b)
  an app runs Interactions for a release with no replay 400 or decode
  failure, and (c) Google prices both APIs the same. Rejected: switching
  some models now, before live use.
- **Always stateless, no knob:** storage adds latency, retention, and
  broken chains (Google's SDKs default to `store: true`; their issues
  show broken chains, slower first text, and replay 400s). Rejected: a
  `Store` field.
- **Raw HTTP, like Dashi's OpenAI Responses client (typed items,
  stateless), not the pinned Go SDK,** which lacks new step types,
  re-bills on automatic continuation, and fails a response on one
  unknown value; replay needs Google's own step JSON.
- **Default endpoint `/v1beta`** (tool retrieval is there only; Dashi is
  pre-release); `Endpoint` selects `/v1`, and the guide says the default
  is beta.
- **Vertex through the existing settings** (UC-1), reusing `gemini.New`'s
  host and ADC code.
- **Generic server tool steps** (UC-5), so a session can move
  providers. Rejected: opaque for all unknown steps, blocking handoff.
- **Adjust what Interactions lacks** (UC-3), recorded, so agents keep
  running. Rejected: failing the request.
- **No long output:** `max_output_tokens` fits the catalog limit, so
  `requires_continuation` occurs only past it.
- **Text-only tool results, sent as a content list:** a bare list fails
  silently (python-genai#1906).

## Success and risks

These live probes pass on `gemini.New` and `NewInteractions` with the
same model, runs recorded in the PR (the last two on `NewInteractions`
only): `AgentTurn` (the model calls the same local tool and the turn
ends); `StructuredOutput` (the output validates against the schema);
`LiveFinalFacts` (complete and streamed calls report the same facts);
`LiveErrorReasons` (the context-window probe gets the same reason);
`MultiTurnReplay`, new (three turns with a tool call, reasoning, and
Google Search; no 400); `ForeignHistory`, new (a session with tool calls
from `gemini.New` continues on Interactions, and an open tool call from
Interactions continues on `gemini.New`; no 400). Spend on both
clients uses the same catalog prices. `gemini.New`'s tests pass
unchanged.

Risks: mixed Google-run tools and functions can return 400 asking for
`include_server_side_tool_invocations` (python-genai#2761);
`MultiTurnReplay` covers it, and the request sends the field if needed.
Docs disagree on signatures on `function_call`; replaying each model
step's own JSON covers both readings. Vertex Interactions is newer; a
manual check runs where ADC is set up. No question blocks the build.
