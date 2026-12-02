# Offer many tools without sending every definition on every call

Status: Draft\
PRD PR: TBD  Implementation PR: TBD  Updated: 2026-12-02\
Spec: TBD (`docs/design/tool-search.md`)

## Problem

A developer builds an agent with dozens to hundreds of tools: internal
APIs, or several MCP servers. Today Dashi sends every full tool
definition on every model call. That costs input tokens on each call,
fills the context window, and makes tool choice worse as the list grows.
Google advises tool search past roughly 20 to 30 tools.

The only workarounds are a `BeforeModel` hook with `Hide` and
`HiddenReply`, or a custom `tool.Toolset`. Both change the offered tools,
which resets the whole prompt cache, and both need code the developer
writes again for each provider.

Anthropic, OpenAI, xAI, Meta, and Gemini now offer native tool search,
each with its own wire format. Without Dashi support, a developer must
pick one provider's format or give up the savings.

## Context

- Native search: Anthropic Messages (stable), OpenAI, Grok, and Meta
  Responses, and Gemini Interactions (preview). No provider charges for
  it; loaded definitions bill as input tokens, and each provider adds
  them after the cached prefix, so the cache survives. Chat Completions,
  Gemini generateContent, Mistral, DeepInfra, and Amazon models on
  Bedrock have no native search. Details: discovery notes.
- Dashi has no tool search. It decodes Anthropic's search result block
  as unknown content, so such a history cannot move to another provider.
- Comparable libraries: Pydantic AI has the model we want (one flag;
  native where it exists, a local search tool elsewhere). Vercel AI SDK
  has a provider-neutral, library-run search. The OpenAI Agents SDK and
  LangChain support native search only.
- Their issue trackers show the failure modes to avoid: loaded tools lost
  after compaction or resume; one bad search block in history failing
  every later request; replayed blocks edited, which breaks the cache;
  tools re-sorted on load; a call to an unloaded tool ending the run.

## Users and job

**Primary:** a Go developer who builds an agent with many tools or
several MCP servers. Job: keep the model accurate and the prompt small
and cacheable as the tool count grows, on any provider, without
provider-specific code. **Secondary:** a host that stores, replays, and
bills turns.

## Concepts

- **Deferred tool:** a tool the model first sees as a short entry, its
  name and a short description, until it loads the full definition. A
  tool with `Definition.DeferLoading` set.
- **Tool search:** the step in which the model looks for deferred tools
  and loads the ones it needs. The provider runs it where it can; Dashi
  runs it everywhere else. The developer does not choose.
- **Loaded tool:** a deferred tool whose full definition the model has
  received. It stays loaded for the rest of the session.

## API

```go
crm := tool.List{getCustomer, listOrders, refund /* ... 107 more */}
mcpTools, _ := mcp.Open(ctx, servers, mcp.Options{})
runner := dashi.Runner{
	Client: client,
	Tools: tool.Join(
		tool.List{lookupAccount, sendEmail}, // always loaded
		tool.DeferLoading(crm),               // short entries only
		tool.DeferLoading(mcpTools),          // every MCP tool
	),
}
// One tool: weather.Definition.DeferLoading = true

// Optional Anthropic tuning; without it Dashi uses BM25.
search := messages.NewToolSearchTool(messages.ToolSearchToolOptions{
	Method: messages.ToolSearchMethodRegex,
})
```

No other setting exists. A call with at least one deferred tool offers
tool search; a call without one is unchanged.

## Per-provider behavior

| Destination | Tool search |
|---|---|
| Anthropic Messages, models the catalog marks | native (BM25 by default) |
| OpenAI Responses (gpt-5.4 and later), Grok, Meta | native |
| Gemini Interactions | native, after the Interactions chat track ships |
| Chat Completions (OpenAI, OpenRouter, Mistral, DeepInfra), Gemini generateContent, Bedrock, Ollama | Dashi |
| Any model the catalog does not mark | Dashi |

Native means the catalog feature `llm.FeatureToolSearch` is known
supported for the model. Dashi search adds a tool named
`dashi_tool_search`. Its description lists each deferred tool's short
entry. It takes a query, ranks deferred tools by name, description, and
argument text, and loads the best five. The next call sends loaded
definitions after the other tools, in load order. Where the destination
accepts inline references (the Messages format), the adapter sends them
inline instead, so the tools list does not change.

## Use cases

### UC-1: 120 tools, 110 deferred, on Anthropic and OpenAI

- [ ] The request sends the 10 loaded tools in full and the 110 deferred
      ones in the provider's deferred form, plus the native search tool.
- [ ] The model searches, loads `refund`, and calls it. `BeforeTool` and
      `AfterTool` run for `refund` as for any tool.
- [ ] The turn record shows the search (query and loaded names) as
      provider tool activity, and `ModelFact.Loaded` of the next call
      lists `refund`. `ModelFact.ToolSearch` is `native`.
- [ ] `Spend` counts the tokens; no tool search meter, and cost is not
      partial.
- [ ] A second call in the same turn reads the cached prefix (live check:
      cache read tokens above zero).

### UC-2: The same agent on Mistral or Chat Completions

- [ ] The request holds the 10 loaded tools and `dashi_tool_search`;
      `ModelFact.ToolSearch` is `dashi`.
- [ ] The search is a recorded tool step; `Observer` and `Stream` show
      `tool_started` and `tool_finished` for it. No hook runs for it.
- [ ] The next call appends `refund` after the existing tools and leaves
      their order unchanged.
- [ ] A query with no match returns the list of deferred tool names, so
      the model can retry.

### UC-3: Four MCP servers, all deferred

- [ ] `tool.DeferLoading(mcpTools)` defers every MCP tool, including
      tools a later `Refresh` adds.
- [ ] Anthropic's server-side MCP connector (`messages.NewMCPTool`) with
      `DeferLoading` set sends `default_config.defer_loading`.

### UC-4: A session moves from Anthropic to OpenAI

- [ ] The next OpenAI call succeeds. Anthropic search blocks are omitted,
      with an `omit_provider_tool_activity` content change.
- [ ] Tools loaded on Anthropic are still loaded on OpenAI: sent in full,
      without another search.

### UC-5: A host replays a turn

- [ ] Replay from the record gives the same `TurnView`, `Loaded`,
      `ToolSearch`, and `Spend`, and makes no model call.
- [ ] The history replays to the same provider without a 400, with every
      native search block sent back unchanged.

## Requirements

- R-1: The loaded set is a recorded fact (`ModelFact.Loaded`), not
  derived again from provider blocks. The next call, the next turn, a
  resumed turn, a compacted history, and a provider handoff start from
  it. After compaction, loaded tools are sent in full.
- R-2: A call to a deferred tool that is not loaded runs like any other
  call, after argument validation, and the tool becomes loaded.
- R-3: Dashi recognizes native search blocks by type, never by tool name.
  `dashi_tool_search` is a reserved name, like `dashi_submit_output`.
- R-4: A history that references a tool this call does not offer still
  sends without a 400. The tool cannot be called; Dashi records the
  adjustment.
- R-5: Deferral never fails a turn. When a tool cannot be deferred, Dashi
  sends it loaded with a `defer_loading_ignored` warning: provider tools
  other than an MCP connector, and the output tool.
- R-6: The cost estimate before a call counts deferred tools at the size
  the provider bills them, not at full definition size.

## Interactions

- **Agent.Tools** selects first. A selected deferred tool stays deferred.
  An unselected tool is neither offered nor searchable.
- **Hide** removes a deferred or loaded tool from search and from calls;
  `HiddenReply` works as today. Hiding a loaded tool still sends history
  without a 400 (R-4).
- **Tool choice:** a forced choice that names a deferred tool sends that
  tool loaded for the call. `auto`, `required`, and `none` are unchanged;
  where a provider allows search only with `auto`, that call uses Dashi
  search.
- **Structured output:** `dashi_submit_output` is never deferred.

## Not in scope

- Tool search in the CLI (`cmd/dashi`). Follow-up issue.
- Automatic deferral above a tool count or context share. Deferral stays
  an explicit choice, so the cache stays predictable.
- A custom search function, and OpenAI's client-executed search.
- OpenAI namespaces. Flat deferred functions first; group by MCP server
  if live checks show no saving (follow-up issue).
- Unloading tools during a session.
- OpenRouter's own `deferred_tools` protocol, Anthropic models on Bedrock
  and Vertex: Dashi has no such path today.

## Decisions

- **One flag, no setting.** A deferred tool turns tool search on.
  Rejected: an `llm.Settings.ToolSearch` switch; it adds a second way.
- **`DeferLoading` and "load"** follow the providers' terms. Rejected:
  `Deferred`, `Lazy`, `Discover`.
- **Native only where the catalog says so.** Unknown support gets Dashi
  search, which works on every model. Rejected: trying native and
  falling back on a 400; one error would change behavior mid-session.
- **BM25 by default on Anthropic.** It takes natural language and cannot
  fail on a bad pattern. Regex stays an option.
- **Dashi search skips hooks.** It reads definitions only and changes
  nothing, as native search does, so behavior matches across providers.
- **Loaded tools stay loaded, also after compaction.** Compaction resets
  the cache anyway, so sending them in full then costs little, and the
  model never loses a tool it found. Rejected: unloading on compaction;
  models then call from memory and fail.
- **Append in load order.** Loaded definitions go after the other tools
  and never re-sort, so the longest prefix stays cached.
- **Unloaded calls run.** Ending the turn would punish the model for a
  tool Dashi knows; a deferred tool is offered, only shorter.
- **Gemini native last.** It needs the Interactions chat path; until
  then Gemini uses Dashi search.

## Success

An agent with 100 or more deferred tools runs on Anthropic, OpenAI, and a
Chat Completions provider with no provider-specific code. Input tokens
per call drop by the size of the deferred schemas. Cache reads continue
across calls on native providers. Replay and handoff never fail. Turns
without deferred tools send the same bytes as before.

## Risks and open questions

- Native support for forced tool choice is undocumented. Mitigation: the
  forced tool is sent loaded; live check on Anthropic and OpenAI.
- Dashi search on Chat Completions changes the tools list, which resets
  that provider's cache after each load. Accepted: loads are rare, and
  savings come from the schemas never sent.
- Gemini Interactions is preview; shapes may change before the last part.
