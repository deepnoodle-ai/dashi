# Offer many tools without sending every definition on every call

Status: Draft\
PRD PR: #423  Implementation PR: TBD  Updated: 2026-12-02\
Spec: [`docs/design/tool-search.md`](../design/tool-search.md)

## Problem

An agent may have hundreds of tools: internal APIs, or several MCP
servers. Dashi sends every full tool definition on every model call. That
costs input tokens, fills the context window, and makes tool choice
worse as the list grows. The workarounds (`BeforeModel` with `Hide`, or a
custom `tool.Toolset`) reset the whole prompt cache when the offered
tools change. Five providers offer their own tool search, each with its
own wire format; without Dashi support a developer picks one or gives up
the savings.

## Context

- Provider tool search: Anthropic Messages (stable), OpenAI, Grok, and
  Meta Responses, and Gemini Interactions (preview). No provider charges
  for it; loaded definitions bill as input tokens, and each provider adds
  them after the cached prefix, so the cache survives. Other Dashi
  destinations have none. Details: discovery notes.
- Dashi decodes Anthropic's search result block as unknown content, so
  such a history cannot move to another provider.
- Pydantic AI has the model we want: one flag, the provider's search
  where it exists, a local search tool elsewhere. Other libraries' issue
  trackers show what to avoid: loaded tools lost after compaction or
  resume; one bad search block failing every later request; edited
  replays; tools re-sorted on load; a call to a tool that is not loaded
  ending the run.

## Users and job

**Primary:** a Go developer with many tools or MCP servers. Job: keep
the model accurate and the prompt small and cacheable, on any provider,
without provider-specific code. **Secondary:** a host that stores,
replays, and bills turns.

## Concepts

- **Deferred tool:** a tool with `Definition.DeferLoading` set. The model
  first knows it only by its name and a **short description** (the first
  sentence of `Description`, cut to 120 characters), until it loads the
  full definition. Other tools are **not deferred**.
- **Tool search:** the model looks for deferred tools and loads the ones
  it needs. The provider runs it where it can; Dashi runs it elsewhere.
- **Loaded tool:** a deferred tool whose full definition the model has
  received. It stays loaded for the rest of the conversation: the history
  carries the loaded set from one Turn to the next.

## API

```go
crm := tool.List{getCustomer, listOrders, refund /* ... 107 more */}
mcpTools, _ := mcp.Open(ctx, servers, mcp.Options{})
runner := dashi.Runner{
	Client: client,
	Tools: tool.Join(
		tool.List{lookupAccount, sendEmail}, // not deferred
		tool.DeferLoading(crm),               // short descriptions only
		tool.DeferLoading(mcpTools),          // every MCP tool
	),
}
// One tool: weather.Definition.DeferLoading = true

// Optional Anthropic tuning on the client; the zero value is BM25.
client, _ := messages.New(messages.Config{
	ToolSearchVariant: messages.ToolSearchVariantRegex,
})
```

No other setting exists. A call with at least one deferred tool offers
tool search; a call without one sends the same bytes as today.

## Per-provider behavior

| Destination | `ModelFact.ToolSearch` |
|---|---|
| Anthropic Messages, models the catalog marks | `provider` (BM25 by default) |
| OpenAI Responses, models the catalog marks | `provider` |
| Grok and Meta Responses | `provider` in a later part; `dashi` until then |
| Gemini Interactions | `provider` after the Interactions chat track ships |
| Everything else (Chat Completions, OpenRouter, Mistral, DeepInfra, Gemini generateContent, Bedrock, Ollama), and any model the catalog does not mark | `dashi` |

`provider` means the catalog feature `llm.FeatureToolSearch` is known
supported for the model. `dashi` means Dashi offers a tool named
`dashi_search_tools`. Its description lists each deferred tool's short
description. It takes `query` (words to rank by), `names` (exact tool names to
load), or both. A query ranks deferred tools by name, description, and
argument text and loads the best five; names load those tools directly.
The next call sends loaded definitions after the other tools, in load
order, and never re-sorts them.

Meta rejects its tool search with JSON-schema output or reasoning effort
`none`. On such a call the Meta adapter sends deferred tools in full and
Dashi warns `defer_loading_ignored`. The call never fails.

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
      recorded. If flat deferral saves nothing, the namespace follow-up
      issue opens with the numbers.

### UC-2: The same agent on Mistral or Chat Completions

- [ ] The request holds the 10 tools that are not deferred and
      `dashi_search_tools`; `ModelFact.ToolSearch` is `dashi`.
- [ ] The search is a recorded tool step; `Observer` and `Stream` show
      `tool_started` and `tool_finished` for it. No hook runs for it.
- [ ] The next call appends `refund` after the existing tools and leaves
      their order unchanged.
- [ ] `names: ["refund"]` loads `refund` without a query.
- [ ] A query with no match returns the deferred tool names, so the model
      can retry.

### UC-3: Four MCP servers, all deferred

- [ ] `tool.DeferLoading(mcpTools)` defers every MCP tool, including
      tools a later `Refresh` adds.
- [ ] Anthropic's server-side MCP connector (`messages.NewMCPTool`) with
      `DeferLoading` set sends `default_config.defer_loading`.

### UC-4: A later Turn moves from Anthropic to OpenAI

- [ ] The next Turn starts from `BuildHistory` with no host code. Its
      first OpenAI call succeeds. Anthropic search blocks are omitted,
      with an `omit_provider_tool_activity` content change.
- [ ] Tools loaded on Anthropic are still loaded on OpenAI: sent in full,
      without another search. The same holds after compaction.

### UC-5: A host replays a turn

- [ ] Replay from the record gives the same `TurnView`, `LoadedTools`,
      `ToolSearch`, and `Spend`, and makes no model call.
- [ ] The history replays to the same provider without a 400, with every
      provider search block sent back unchanged.

## Requirements

- R-1: The loaded set is recorded, never derived again from provider
  blocks. `ModelFact.LoadedTools` holds the deferred tools loaded before
  the call, in the order they were first loaded; tools that are not
  deferred never appear in it. A Turn's messages end with a loaded-tools
  message that holds the full set. The next Turn reads it from its
  history, compaction keeps it, and a provider handoff does not omit it.
- R-2: A call to a deferred tool that is not loaded runs like any other
  call, after argument validation, and the tool becomes loaded.
- R-3: Dashi recognizes provider search blocks by type, never by tool
  name. `dashi_search_tools` (`dashi.SearchToolsTool`) is a reserved
  name, like `dashi_submit_output`.
- R-4: A history that references a tool this call does not offer still
  sends without a 400. The tool cannot be called; Dashi records the
  adjustment.
- R-5: Deferral never fails a turn. A tool that cannot be deferred is
  sent in full with a `defer_loading_ignored` warning: a provider tool
  other than Anthropic's MCP connector, or a Meta call with the settings
  above.
- R-6: The cost estimate before a call counts deferred tools at the size
  the provider bills them, not at full definition size.

## Interactions

- **Agent.Tools** selects first. A selected deferred tool stays deferred.
  An unselected tool is neither offered nor searchable.
- **Hide** removes a deferred or loaded tool from search and from calls;
  `HiddenReply` works as today. Hiding a loaded tool still sends history
  without a 400 (R-4).
- **Tool choice** never changes `ToolSearch`. With `auto`, search is
  offered. With `any` (required), a named tool, or `none`, the call
  offers no search: it sends the tools that are not deferred, the loaded
  tools, and a named deferred tool, all in full, so only a real tool can
  meet `any`. Deferred tools that are not loaded are left out of that
  call with a `deferred_tools_dropped` warning. Search returns on the
  next `auto` call.
- **Structured output:** `dashi_submit_output` is never deferred.

## Scope

Required for this track: the core concept and records, the Dashi search
for every provider, Anthropic Messages, and OpenAI Responses. Grok, Meta,
and Gemini Interactions provider search are later stacked parts (#421,
#422). Each may move out without blocking the track; until then those
destinations use Dashi search.

Not in scope:

- Follow-up issues: tool search in the CLI (`cmd/dashi`, #418); OpenAI
  namespaces (if the live check shows no saving, #419); inline
  `tool_reference` results for Dashi search on Messages-format
  destinations (Ollama, #420).
- Automatic deferral above a tool count; a custom search function;
  OpenAI's client-run search; removing a loaded tool from the loaded set.
- OpenRouter's `deferred_tools` protocol, Anthropic on Bedrock and
  Vertex: Dashi has no such path today.

## Decisions

- **One flag, no setting.** A deferred tool turns tool search on.
  Rejected: an `llm.Settings.ToolSearch` switch; it adds a second way.
- **`DeferLoading` and "load"** follow the providers' terms. Rejected:
  `Deferred`, `Lazy`, `Discover`. `ToolSearchVariant` follows
  Anthropic's "variant"; "short description" follows Gemini's
  `short_description`.
- **Provider search only where the catalog says so.** Unknown support
  gets Dashi search. Rejected: falling back on a 400, which would change
  behavior mid-conversation.
- **The Anthropic variant is a client setting** (`messages.Config.
  ToolSearchVariant`), default BM25: it takes natural language and cannot
  fail on a bad pattern. Rejected: a `messages.NewToolSearchTool`
  provider tool; an Anthropic-only tool in `Runner.Tools` breaks a
  handoff, and the variant is a provider tuning choice.
- **Short description from `Description`;** no new field until a user
  asks.
- **Dashi search takes names too** (as Gemini's does) **and skips
  hooks** (it changes nothing, as provider search does).
- **The history carries the loaded set.** The zero-value path needs no
  host code. Rejected: a Start field the host copies from `TurnView`.
- **Loaded tools stay loaded after compaction,** which resets the cache
  anyway; the model never loses a tool it found.
- **Calls to tools that are not loaded run.** A deferred tool is
  offered, only shorter.
- **No search on a non-`auto` call.** It keeps the mode stable and stops
  a search call from meeting `any`. Cost: that call has no cache hit.

## Success

An agent with 100 or more deferred tools runs on Anthropic, OpenAI, and a
Chat Completions provider with no provider-specific code. Input tokens
per call drop by the size of the deferred schemas; the OpenAI number is
measured, not assumed. Cache reads continue across calls with provider
search. Replay and handoff never fail. Turns without deferred tools send
the same bytes as before.

## Risks and open questions

- Forced tool choice with deferred tools is undocumented everywhere.
  Mitigation: non-`auto` calls send no deferred form at all.
- Dashi search changes the tools list, which resets the cache after each
  load. Accepted: loads are rare; savings come from schemas never sent.
- Gemini Interactions is in preview; shapes may change before its part.
