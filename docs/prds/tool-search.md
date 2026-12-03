# Offer many tools without sending every definition on every call

Status: Shipped in #427, #432, #435, #437, #438, and #440\
PRD PR: #423  Implementation PRs: #427 (core), #432 (Anthropic), #435 (OpenAI),
#438 (namespaces, #419), #437 (Meta), #440 (Gemini)  Updated: 2026-12-03\
Spec: [`docs/design/tool-search.md`](../design/tool-search.md)

## Problem

An agent may have hundreds of tools, often from several MCP servers.
Dashi sends every full definition on every call: that costs input tokens,
fills the context window, and worsens tool choice. The workarounds
(`Hide`, a custom `tool.Toolset`) reset the prompt cache. Five providers
offer their own tool search, each with its own wire format.

Provider search is free; loaded definitions bill as input after the
cached prefix, so the cache survives. Pydantic AI has the model we want:
one flag, provider search where it exists, a local search tool
elsewhere. Other libraries' issues show what to avoid: loaded tools lost
after compaction or resume, bad search blocks failing later requests,
edited replays, re-sorted tools, and calls to unloaded tools ending the
run. On OpenAI a deferred function still shows its name and description:
in one live run, 30 short tools cost 977 input tokens in full, 1,250
deferred, and 444 in three namespaces.

**Users.** Primary: a Go developer with many tools, who needs the model
accurate and the prompt small and cacheable on any provider. Secondary: a
host that stores, replays, and bills turns.

## Concepts

- **Deferred tool:** a tool with `Definition.DeferLoading` set. Until it
  loads, the model knows only its name and **short description** (the
  first sentence of `Description`, cut to 120 characters; no new field
  yet). Other tools are **not deferred**.
- **Tool search:** the model finds deferred tools and loads the ones it
  needs, run by the provider where it can and by Dashi elsewhere.
- **Loaded tool:** a deferred tool whose full definition the model has
  received; it stays loaded for the rest of the conversation.
- **Namespace** (OpenAI's term): a named, described group of deferred
  tools. Where the provider supports namespaces, the model sees only the
  group's name and description until it loads tools from it. An MCP
  server's tools form one, named after the configured server; other
  tools join one only through `tool.WithNamespace`, which also replaces
  a server's. Tools given one namespace name form one namespace.

## Per-provider behavior

`ModelFact.ToolSearch` is `provider` on Anthropic Messages and on
OpenAI and Meta Responses for models the catalog marks
`llm.FeatureToolSearch` supported; Meta runs its own tool search. Grok
stays `dashi` until xAI opens tool search beyond alpha users (#421).
Gemini Interactions is `provider` on the Gemini API (#422) and `dashi`
on Vertex, where Google documents no tool search. Everything else, and any unmarked model, is `dashi`: Dashi
offers `dashi_search_tools`, which
lists each deferred tool's short description and loads tools by query
or exact name ([spec](../design/tool-search.md#dashi-search)). Loaded
definitions are appended after the other tools in load order, never re-sorted.

## API

```go
runner := dashi.Runner{
	Client: client,
	Tools: tool.Join(
		tool.List{lookupAccount, sendEmail}, // not deferred
		tool.DeferLoading(crm),               // flat: no namespace
		tool.DeferLoading(billing, tool.WithNamespace(
			"billing", "Invoices, payments, and refunds.")),
		tool.DeferLoading(mcpTools),          // one namespace per server
	),
}
// One tool: weather.Definition.DeferLoading = true (no namespace)
// Optional Anthropic tuning; the zero value is BM25.
client, _ := messages.New(messages.Config{
	ToolSearchVariant: messages.ToolSearchVariantRegex,
})
```

No other setting exists. A call with at least one deferred tool offers
tool search; a call without one sends the same bytes as today. A set
without `WithNamespace` stays flat. An MCP server's namespace is its
configured name, described by the server's description or instructions.
An empty description becomes an **automatic description**: `name: short
description` for each tool, joined by `; ` and cut at 500 characters
with `and N more.` To split a large server, pass part of its tools
through `tool.DeferLoading(part, tool.WithNamespace(...))`.

## Use cases

### UC-1: 120 tools, 110 deferred, on Anthropic and OpenAI

- [x] The request sends the 10 other tools in full, the 110 in the
      provider's deferred form, and the provider's search tool.
- [x] The model searches, loads `refund`, and calls it; `BeforeTool` and
      `AfterTool` run for it as for any tool.
- [x] The record shows the search as provider tool activity; the next
      call's `ModelFact.LoadedTools` is `["refund"]`, `ToolSearch` is
      `provider`.
- [x] `Spend` counts the tokens; no tool search meter; cost not partial.
- [x] A second call in the turn reads the cached prefix (live: cache
      read tokens above zero).
- [x] OpenAI live check records input tokens with and without deferral;
      if flat deferral saves nothing, #419 gets the numbers.

### UC-2: The same agent on Mistral or Chat Completions

- [x] The request holds the 10 other tools and `dashi_search_tools`;
      `ModelFact.ToolSearch` is `dashi`.
- [x] The search is a recorded tool step; `Observer` and `Stream` show
      `tool_started` and `tool_finished`. No hook runs for it.
- [x] The next call appends `refund` after the existing tools, whose
      order is unchanged.
- [x] `names: ["refund"]` loads `refund` without a query.
- [x] "refund the customer's order" among several `refund_*` tools loads
      only the clear match.
- [x] A query with no match returns deferred tool names (at most 200) so
      the model can retry.
- [x] Calling `refund` without searching first runs it and loads it
      (R-2).

### UC-3: Four MCP servers, all deferred

- [x] `tool.DeferLoading(mcpTools)` defers every MCP tool, including
      tools a later `Refresh` adds.
- [x] Anthropic's server-side MCP connector (`messages.NewMCPTool`) with
      `DeferLoading` set sends `default_config.defer_loading`.

### UC-4: A later Turn moves from Anthropic to OpenAI

- [x] The next Turn starts from `BuildHistory` with no host code; its
      first OpenAI call succeeds. Anthropic search blocks are dropped
      with an `omit_provider_tool_activity` content change.
- [x] Tools loaded on Anthropic stay loaded on OpenAI, sent in full
      without another search; likewise after compaction.

### UC-5: A host replays a turn

- [x] Replay from the record gives the same `TurnView`, `LoadedTools`,
      `ToolSearch`, and `Spend`, with no model call.
- [x] The history replays to the same provider without a 400, every
      provider search block sent back unchanged.

### UC-6: Grouped deferred tools on OpenAI

- [x] 30 short tools in three `WithNamespace` groups send three
      namespaces; `live-tests.md` logs one run of them in full, flat
      deferred, and grouped (977, 1,250, 444 input tokens).
- [x] The model loads `crm_refund` and calls it with `namespace: "crm"`;
      Dashi binds it by name; `LoadedTools` is `["crm_refund"]`.
- [x] From the automatic description of an unclearly named server, the
      model picks the right tool ("money back": `issue_refund`).
- [x] Four deferred MCP servers send four namespaces; a `WithNamespace`
      part of one is its own; a 40-tool server's loads are logged.
- [x] One name with two descriptions: one namespace and a
      `namespace_merged` warning.
- [x] Anthropic to OpenAI and back: no 400; each call item Dashi builds
      for a namespaced tool names its namespace.
- [x] Anthropic requests and `dashi_search_tools` are unchanged.

## Requirements

- R-1: The loaded set is recorded, never derived from provider blocks.
  `ModelFact.LoadedTools` holds the deferred tools loaded before the
  call, in first-load order. A Turn's messages end with a loaded-tools
  message holding the full set, which the next Turn reads and compaction
  and handoff keep.
- R-2: A call to a deferred tool that is not loaded runs like any other
  call, after argument validation, and loads the tool, in both modes
  (Dashi mode does not send that tool): a deferred tool is offered, only
  shorter. In provider mode the tool stays deferred on the wire while a
  call to it is in the history, so the prompt cache holds.
- R-3: Dashi recognizes provider search blocks by type, never by tool
  name. `dashi_search_tools` (`dashi.SearchToolsTool`) is a reserved
  name, like `dashi_submit_output`.
- R-4: A history that references a tool this call does not offer still
  sends without a 400; the tool cannot be called, and Dashi records the
  adjustment.
- R-5: Deferral never fails a turn. A tool that cannot be deferred (a
  provider tool other than Anthropic's MCP connector, or a call whose
  settings the provider's search rejects) is sent in full with a
  `defer_loading_ignored` warning.
- R-6: The cost estimate before a call counts deferred tools at the size
  the provider bills them, not at full definition size.
- R-7: Tool names stay unique in a call; a namespace never changes a
  tool's identity. A namespace affects deferred tools only, on providers
  that support it, and never fails a call (R-5 applies).

## Interactions

- **Agent.Tools** selects first; a selected deferred tool stays
  deferred, and an unselected one is neither offered, searchable, nor
  callable.
- **Hide** removes a deferred or loaded tool from search and calls;
  `HiddenReply` works as today, and history still sends without a 400
  (R-4).
- <a id="tool-choice"></a>**Tool choice** never changes `ToolSearch`.
  With `auto`, search is offered. With `any` (required), a named tool, or
  `none`, the call offers no search tool in either mode and sends in
  full, defer flag cleared, the tools that are not deferred, the loaded
  tools, a named deferred tool, and deferred provider tools (R-5), so
  only a real tool can meet `any`. Other deferred tools that are not
  loaded are dropped from that call with one `deferred_tools_dropped`
  warning. Search returns on the next `auto` call. Other sections link
  to this rule.
- **Structured output:** `dashi_submit_output` is never deferred.

## Scope

Required: the core concept and records, Dashi search for every provider,
Anthropic Messages, OpenAI Responses, and namespaces (#419). Grok, Meta (#421), and Gemini
Interactions (#422) provider search are later stacked parts; each may
move out without blocking the track.

Not in scope:
- Follow-ups: CLI tool search (#418); inline `tool_reference` results for Dashi search on Messages-format
  destinations such as Ollama (#420).
- Automatic deferral above a tool count; a custom search function;
  OpenAI's client-run search; removing a tool from the loaded set;
  splitting a large namespace automatically; namespace names made from
  tool-name prefixes; namespaces in Dashi search.
- OpenRouter's `deferred_tools` protocol, Anthropic on Bedrock and
  Vertex: Dashi has no such path today.

## Decisions

- **One flag, no setting:** a deferred tool turns search on. Rejected:
  an `llm.Settings.ToolSearch` switch, a second way.
- **Provider terms:** `DeferLoading` and "load" (providers),
  `ToolSearchVariant` (Anthropic), "short description" (Gemini's
  `short_description`). Rejected: `Deferred`, `Lazy`, `Discover`.
- **Provider search only where the catalog says so.** Rejected: falling
  back on a 400, which changes behavior mid-conversation.
- **The Anthropic variant is a client setting,** default BM25: natural
  language, cannot fail on a bad pattern. Rejected:
  `messages.NewToolSearchTool`; an Anthropic-only tool in `Runner.Tools`
  breaks handoff.
- **Dashi search takes names too** (as Gemini's does) **and skips
  hooks** (it changes nothing, as provider search does).
- **A Dashi query loads only strong hits:** BM25 without common English
  stop words; a hit loads if it scores at least half the top score, at
  most five. Loads last for the conversation, so each extra load is sent
  on every later call. Rejected: the top five with a positive score,
  which loaded five `refund_*` tools for one refund.
- **The history carries the loaded set** (R-1): no host code, and the
  model never loses a tool it found. Rejected: a Start field the host
  copies from `TurnView`; deriving the set from provider blocks, which
  compaction and handoff drop.
- **No search on a non-`auto` call** ([rule](#tool-choice)): keeps the
  mode stable and stops a search call meeting `any`, which no provider
  documents with deferred tools. Cost: that call has no cache hit.

- **Namespaces only for stable names** (#419): MCP servers by configured
  name, other sets through `WithNamespace`. Rejected: tool-name
  prefixes with an `other_tools` fallback, which change when a set gains
  a tool and merge unrelated sets.
- **An MCP server is one namespace** (as Codex does). Rejected: one per
  `DeferLoading(mcpTools)`, which merges servers.
- **Automatic descriptions list short descriptions:** live, the model
  chose the right tool from them (discovery probe: 731 tokens against
  439 for explicit descriptions). Rejected: tool names only.
- **One name, one namespace:** sets may share one on purpose; with
  different descriptions the first wins, with a `namespace_merged`
  warning. Rejected: refusing at setup, which fails a working call (R-5).
- **No automatic split:** a search without a query loaded all 40 tools
  of a 40-tool namespace (next call 1,702 input tokens; 1,225 for the 40
  in full), and loads last. Docs advise under 10 tools, as OpenAI does,
  and show the split. Rejected: chunks with unreadable names.
- **Namespace on `tool.Definition`,** so records and replay carry it.
  Rejected: a separate `llm.Input` list to keep in step.
- **Dashi search is unchanged.** Rejected: one line per namespace, which
  hides short descriptions on fallback providers.

## Success and risks

Success: an agent with 100 or more deferred tools runs on Anthropic,
OpenAI, and a Chat Completions provider with no provider-specific code;
input tokens per call drop by the deferred schemas, and on OpenAI by the
descriptions too (measured). Risks: a search without a query loads a
whole namespace (live: all 40 tools); each Dashi search load resets the
cache (accepted: loads are rare); Gemini Interactions is in
preview, so shapes may change before its part.
