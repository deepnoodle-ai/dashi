# Run Gemini agents on the Interactions API

Status: Draft\
PRD PR: TBD  Implementation PR: TBD  Updated: 2026-12-02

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
  Go SDK, with signed-part replay, streaming, provider tools, meters, error
  reasons, and catalog facts. `gemini.NewInteractionsMedia` already calls
  Interactions for images and video, with raw HTTP.
- **Interactions** (https://ai.google.dev/api/interactions-api). A call
  returns a list of typed **steps**: `thought` (signed), `model_output`,
  `function_call`, and a call/result pair for each Google-run tool. With
  `store: false`, the client sends the whole history back as steps, each
  model step unchanged, or Google returns 400. Usage, streaming events,
  tool choice, and errors have new shapes. There is no temperature and no
  thinking budget. Caching is implicit only.
- **Vertex AI** also offers Interactions (global, us, and eu locations).
- **Comparable libraries.** Google's SDKs default to `store: true`. Their
  issues show broken `previous_interaction_id` chains, slower first text
  with storage, and 400s on replay without signatures. Dashi's OpenAI
  Responses client has the same shape (typed items, stateless replay).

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
| Reasoning budget, temperature | yes | omitted with a warning |
| Native `OutputSchema` | refused | refused |
| Usage, Spend, implicit cache reads | yes | yes |
| Google Search, URL context, code execution, file search | yes | yes |
| Output citations | no | yes |
| Remote MCP | no | yes, unauthenticated |
| Vertex AI | yes | no (gap) |
| Tool search | no | after the tool-search track |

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
- [ ] `client.API()` is `"google.interactions"`; the turn records it.
- [ ] Streamed text, reasoning, and tool-call deltas reach live updates.
      Their indexes match the final message content.
- [ ] Every request sends `store: false` and no `previous_interaction_id`.
- [ ] `out.Spend` has input, cached, output, reasoning, and tool-use
      tokens and a cost from the catalog for each catalog Gemini model.
- [ ] A Start with an empty model gets the catalog default for "google".

### UC-2: Continue a multi-turn session with tools

The developer runs a session of several turns with local tool calls,
reasoning, and Google Search on the Interactions client.

Acceptance:
- [ ] Each request carries the full history as steps. Model steps are
      the bytes Google sent, signatures included. No call returns 400.
- [ ] A session that started on `gemini.New` continues on the
      Interactions client. Text, tool calls, and tool results carry over;
      reasoning and Google-run tool activity from the old API are omitted,
      and each omission is a recorded content change.
- [ ] A session continues from Interactions to another provider the same
      way.
- [ ] A host replays a recorded Turn and gets the same facts.

### UC-3: Reasoning and structured output

Acceptance:
- [ ] `Reasoning.Effort` sends `thinking_level`, fitted to the model's
      levels as on `generateContent`. `ReasoningSummary` sends
      `thinking_summaries` `auto` or `none`.
- [ ] `Reasoning.BudgetTokens` and `Temperature` are omitted with a
      warning on the request, because Interactions has no such fields.
- [ ] A Start with `OutputSchema` completes through `dashi_submit_output`,
      as on `generateContent`.

### UC-4: Google-run tools and remote MCP

```go
search := gemini.NewGoogleSearchTool(gemini.GoogleSearchToolOptions{})
docs, err := gemini.NewMCPTool(gemini.MCPToolOptions{
    Name: "docs", URL: "https://mcp.example.com/mcp",
})
runner := dashi.Runner{Client: client, Tools: tool.List(search, docs)}
```

Acceptance:
- [ ] Google Search, URL context, code execution, and file search tools
      from the existing constructors work on both clients.
- [ ] Their steps record as provider tool use and result, with the same
      meters as on `generateContent` (web searches, URL fetches, code runs,
      file searches).
- [ ] MCP steps record with `ServerName`. `NewMCPTool` fails on a name
      with "-" or a URL that is not plain HTTPS. `gemini.New` refuses the
      MCP tool before dispatch with a message that names Interactions.
- [ ] URL, file, and place annotations on text become text citations.

### UC-5: A step Dashi does not know yet (typed passthrough)

Google adds a step type, for example `tool_search_call`.

Acceptance:
- [ ] A new `<name>_call` / `<name>_result` step records as provider tool
      use / result with `Type` set to the step type. Any other unknown step
      records as opaque content. Neither fails the call.
- [ ] Both replay to the same destination byte for byte.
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
  each model step as Google sent it.
- Edited text or arguments drop the private bytes only where no signature
  depends on them, as on `generateContent`. An edited signed step fails
  Prepare with a message that says to remove its replay data.
- Content from another API or provider follows the Runner's handoff rule:
  portable content carries over, reasoning and provider tool activity are
  omitted and recorded, unknown opaque content is refused.

## Preparing for tool search

Tool search adds `tool_search_call` and `tool_search_result` steps, which
must replay unchanged. UC-5 gives every unknown step a typed record now, so
the tool-search track adds only the request side (`tool_search`,
`defer_loading`) and a display name. Shared notes coordinate the two tracks.

## Requirements

- R-1: `gemini.NewInteractions` returns an `llm.Client` that passes the
  Gemini module's contract tests (reminders, complete-versus-stream facts,
  catalog, missing key, key isolation, timeouts, tool ID remap, error
  reasons) and the live agent probes.
- R-2: Prepare freezes the request body; Send dispatches those bytes.
- R-3: The catalog lists `google.interactions` for each documented model,
  with the same prices, limits, and thinking levels.
- R-4: A CLI settings destination may use `"api": "google.interactions"`.
  The built-in "google" destination stays on `generateContent`.
- R-5: An `Example*` test, `docs/guides` (model calls, tools, packages),
  and a CHANGELOG entry show the new client.

## Not in scope

- Vertex AI Interactions. Its locations and auth differ; one issue tracks it.
- Tool search. The tool-search track adds it on top of UC-5.
- Native `OutputSchema` (`response_format`). It stays refused, as on
  `generateContent`; one issue tracks it.
- Stored interactions, `previous_interaction_id`, background runs, long
  output past the 65,536-token cap, managed agents (Deep Research).
- Google Maps and computer use tools; MCP headers and credentials.
- Images, audio, or documents inside tool results (text only, as today).

## Decisions

- **A separate constructor, `NewInteractions`**, as `NewInteractionsMedia`
  and the OpenAI `responses` / `completions` split do. Rejected: an API
  field on `gemini.Config`, whose Vertex and `{model}:generateContent`
  fields would not apply.
- **`generateContent` stays the default** for `gemini.New` and the CLI.
  Revisit after the new path has run in real apps for one release.
  Rejected: switching some models now, before live use.
- **Always stateless, no knob.** Dashi owns history; storage adds latency,
  retention, and broken chains. Responses does the same. Rejected: a
  `Store` field.
- **Raw HTTP, not the Go SDK's Interactions client.** The pinned SDK lacks
  new step types, re-bills on automatic continuation, and fails a whole
  response on one unknown value. Byte-exact replay needs raw bytes.
- **Default endpoint `/v1beta`**, because tool retrieval needs it. A `/v1`
  endpoint works through `Endpoint`.
- **API key only.** Vertex needs its own location and token rules.
- **Generic server tool steps.** Any `_call`/`_result` step pair is
  provider tool activity, so a session can move to another provider.
  Rejected: opaque for all unknown steps, which would block handoff.
- **Omit, with a warning, what Interactions lacks** (temperature, budget),
  so agents keep running. Rejected: failing the request.
- **Native structured output stays refused.** Parity with
  `generateContent`; the agent submit tool works on both.
- **Remote MCP is included, unauthenticated only**, like the Anthropic and
  OpenAI `NewMCPTool`. Tool definitions are recorded, so no tokens.
- **No long output.** `max_output_tokens` is fitted to the catalog limit,
  so `requires_continuation` occurs only past it.
- **Text-only tool results, sent as a content list**, because a bare list
  fails silently (python-genai#1906).

## Success

A Gemini agent switched to `NewInteractions` gives the same answers, tool
calls, Spend, and live updates in the live probes, and multi-turn sessions
replay with no 400s. `gemini.New` behaves exactly as before.

## Risks and open questions

- Mixed Google-run tools and functions can return 400 asking for
  `include_server_side_tool_invocations` (python-genai#2761). The live
  check covers this mix; the request sends the field if Google needs it.
- Docs disagree on signatures on `function_call`. Byte-exact replay of
  every model step covers both readings.
- Prices may differ by API. The catalog check compares Google's pricing
  page before release.
- Google says Gemini 3 lacks remote MCP, but its examples use it. Dashi
  does not block it; the guide states Google's model support.

No question blocks the build.
