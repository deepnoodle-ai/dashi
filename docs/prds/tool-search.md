# Offer many tools without sending every definition on every call

Status: Draft\
PRD PR: #423  Implementation PR: TBD  Updated: 2026-12-02\
Spec: [`docs/design/tool-search.md`](../design/tool-search.md)

## Problem

An agent may have hundreds of tools, often from several MCP servers.
Dashi sends every full definition on every model call: that costs input
tokens, fills the context window, and makes tool choice worse. The
workarounds (`Hide`, a custom `tool.Toolset`) reset the prompt cache.
Five providers offer their own tool search, each with its own wire
format.

## Context

- Provider search (Anthropic Messages; OpenAI, Grok, and Meta
  Responses; Gemini Interactions in preview) is free; loaded definitions
  bill as input after the cached prefix, so the cache survives.
- Dashi decodes Anthropic's search result as unknown content, which
  blocks handoff.
- Pydantic AI has the model we want: one flag, provider search where it
  exists, a local search tool elsewhere. Other libraries' issues show
  what to avoid: loaded tools lost after compaction or resume, bad
  search blocks failing later requests, edited replays, re-sorted tools,
  and calls to tools that are not loaded ending the run.

## Users and job

**Primary:** a Go developer with many tools. Job: keep the model
accurate and the prompt small and cacheable, on any provider.
**Secondary:** a host that stores, replays, and bills turns.

## Concepts

- **Deferred tool:** a tool with `Definition.DeferLoading` set. The model
  first knows it only by its name and a **short description** (the first
  sentence of `Description`, cut to 120 characters), until it loads the
  full definition. Other tools are **not deferred**.
- **Tool search:** the model looks for deferred tools and loads the ones
  it needs. The provider runs it where it can; Dashi runs it elsewhere.
- **Loaded tool:** a deferred tool whose full definition the model has
  received. It stays loaded for the rest of the conversation.

## API

```go
runner := dashi.Runner{
	Client: client,
	Tools: tool.Join(
		tool.List{lookupAccount, sendEmail}, // not deferred
		tool.DeferLoading(crm),               // short descriptions only
		tool.DeferLoading(mcpTools),          // every MCP tool
	),
}
// One tool: weather.Definition.DeferLoading = true

// Optional Anthropic tuning; the zero value is BM25.
client, _ := messages.New(messages.Config{
	ToolSearchVariant: messages.ToolSearchVariantRegex,
})
```

No other setting exists. A call with at least one deferred tool offers
tool search; a call without one sends the same bytes as today.

## Per-provider behavior

| Destination | `ModelFact.ToolSearch` |
|---|---|
| Anthropic Messages, OpenAI Responses: models the catalog marks | `provider` |
| Grok and Meta Responses, Gemini Interactions | `provider` in a later part; `dashi` until then |
| Everything else, and any model the catalog does not mark | `dashi` |

`provider` means the catalog marks `llm.FeatureToolSearch` supported for
the model. `dashi` means Dashi offers its own search tool,
`dashi_search_tools`, which lists each deferred tool's short description
and loads tools by query or by exact name
([spec](../design/tool-search.md#dashi-search)). Loaded definitions are
appended after the other tools in load order, never re-sorted.

## Use cases

### UC-1: 120 tools, 110 deferred, on Anthropic and OpenAI

- [ ] The request sends the 10 tools that are not deferred in full, the
      110 deferred ones in the provider's deferred form, and the
      provider's search tool.
- [ ] The model searches, loads `refund`, and calls it. `BeforeTool` and
      `AfterTool` run for `refund` as for any tool.
- [ ] The turn record shows the search as provider tool activity.
      `ModelFact.LoadedTools` of the next call is `["refund"]`.
      `ModelFact.ToolSearch` is `provider`.
- [ ] `Spend` counts the tokens; no tool search meter; cost not partial.
- [ ] A second call in the same turn reads the cached prefix (live check:
      cache read tokens above zero).
- [ ] OpenAI live check: input tokens with and without deferral are both
      recorded. If flat deferral saves nothing, #419 gets the numbers.

### UC-2: The same agent on Mistral or Chat Completions

- [ ] The request holds the 10 tools that are not deferred and
      `dashi_search_tools`; `ModelFact.ToolSearch` is `dashi`.
- [ ] The search is a recorded tool step; `Observer` and `Stream` show
      `tool_started` and `tool_finished` for it. No hook runs for it.
- [ ] The next call appends `refund` after the existing tools and leaves
      their order unchanged.
- [ ] `names: ["refund"]` loads `refund` without a query.
- [ ] A query with no match returns deferred tool names (at most 200), so
      the model can retry.
- [ ] The model calls `refund` without searching first; the call runs and
      loads `refund` (R-2).

### UC-3: Four MCP servers, all deferred

- [ ] `tool.DeferLoading(mcpTools)` defers every MCP tool, including
      tools a later `Refresh` adds.
- [ ] Anthropic's server-side MCP connector (`messages.NewMCPTool`) with
      `DeferLoading` set sends `default_config.defer_loading`.

### UC-4: A later Turn moves from Anthropic to OpenAI

- [ ] The next Turn starts from `BuildHistory` with no host code. Its
      first OpenAI call succeeds. Anthropic search blocks are dropped,
      with an `omit_provider_tool_activity` content change.
- [ ] Tools loaded on Anthropic are still loaded on OpenAI: sent in full,
      without another search. The same holds after compaction.

### UC-5: A host replays a turn

- [ ] Replay from the record gives the same `TurnView`, `LoadedTools`,
      `ToolSearch`, and `Spend`, and makes no model call.
- [ ] The history replays to the same provider without a 400, with every
      provider search block sent back unchanged.

## Requirements

- R-1: The loaded set is recorded, never derived from provider blocks.
  `ModelFact.LoadedTools` holds the deferred tools loaded before the
  call, in first-load order. A Turn's messages end with a loaded-tools
  message holding the full set; the next Turn reads it, compaction keeps
  it, and handoff does not drop it.
- R-2: A call to a deferred tool that is not loaded runs like any other
  call, after argument validation, and the tool becomes loaded. This
  holds in both modes, although Dashi mode does not send that tool.
- R-3: Dashi recognizes provider search blocks by type, never by tool
  name. `dashi_search_tools` (`dashi.SearchToolsTool`) is a reserved
  name, like `dashi_submit_output`.
- R-4: A history that references a tool this call does not offer still
  sends without a 400. The tool cannot be called; Dashi records the
  adjustment.
- R-5: Deferral never fails a turn. A tool that cannot be deferred (a
  provider tool other than Anthropic's MCP connector, or a call whose
  settings the provider's search rejects) is sent in full with a
  `defer_loading_ignored` warning.
- R-6: The cost estimate before a call counts deferred tools at the size
  the provider bills them, not at full definition size.

## Interactions

- **Agent.Tools** selects first. A selected deferred tool stays deferred.
  An unselected tool is neither offered, searchable, nor callable.
- **Hide** removes a deferred or loaded tool from search and from calls;
  `HiddenReply` works as today. Hiding a loaded tool still sends history
  without a 400 (R-4).
- <a id="tool-choice"></a>**Tool choice** never changes `ToolSearch`.
  With `auto`, search is offered. With `any` (required), a named tool, or
  `none`, the call offers no search tool in either mode and clears the
  defer flag on every tool it sends: the tools that are not deferred, the
  loaded tools, and a named deferred tool, all in full, so only a real
  tool can meet `any`. Deferred tools that are not loaded are dropped
  from that call with one `deferred_tools_dropped` warning. Search
  returns on the next `auto` call. This is the only statement of the
  rule; other sections link here.
- **Structured output:** `dashi_submit_output` is never deferred.

## Scope

Required for this track: the core concept and records, Dashi search for
every provider, Anthropic Messages, and OpenAI Responses. Grok, Meta
(#421), and Gemini Interactions (#422) provider search are later stacked
parts; each may move out without blocking the track.

Not in scope:

- Follow-up issues: tool search in the CLI (#418); OpenAI namespaces
  (#419); inline `tool_reference` results for Dashi search on
  Messages-format destinations such as Ollama (#420).
- Automatic deferral above a tool count; a custom search function;
  OpenAI's client-run search; removing a loaded tool from the loaded set.
- OpenRouter's `deferred_tools` protocol, Anthropic on Bedrock and
  Vertex: Dashi has no such path today.

## Decisions

- **One flag, no setting.** A deferred tool turns tool search on.
  Rejected: an `llm.Settings.ToolSearch` switch; it adds a second way.
- **Provider terms.** `DeferLoading` and "load" follow the providers;
  `ToolSearchVariant` follows Anthropic's "variant"; "short description"
  follows Gemini's `short_description`. Rejected: `Deferred`, `Lazy`,
  `Discover`.
- **Provider search only where the catalog says so.** Rejected: falling
  back on a 400, which would change behavior mid-conversation.
- **The Anthropic variant is a client setting,** default BM25: it takes
  natural language and cannot fail on a bad pattern. Rejected: a
  `messages.NewToolSearchTool` provider tool; an Anthropic-only tool in
  `Runner.Tools` breaks a handoff.
- **Short description from `Description`;** no new field yet.
- **Dashi search takes names too** (as Gemini's does) **and skips
  hooks** (it changes nothing, as provider search does).
- **The history carries the loaded set, and compaction keeps it.** No
  host code; the model never loses a tool it found. Rejected: a Start
  field the host copies from `TurnView`; deriving the set from provider
  blocks, which compaction and handoff drop.
- **Calls to tools that are not loaded run.** A deferred tool is
  offered, only shorter.
- **No search on a non-`auto` call** ([rule](#tool-choice)). It keeps
  the mode stable and stops a search call from meeting `any`, whose use
  with deferred tools no provider documents. Cost: that call has no
  cache hit.

## Success

An agent with 100 or more deferred tools runs on Anthropic, OpenAI, and a
Chat Completions provider with no provider-specific code, and input
tokens per call drop by the size of the deferred schemas (measured on
OpenAI).

## Risks

- Each Dashi search load resets the cache. Accepted: loads are rare.
- Gemini Interactions is in preview; shapes may change before its part.
