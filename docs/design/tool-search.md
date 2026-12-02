# Tool search

Status: Draft · Author: tool-search track · Date: 2026-12-02\
Workflow: Spec, then build in stacked parts with independent review.\
Requirements: [Offer many tools without sending every definition](../prds/tool-search.md)

## Context

The PRD defines the terms. This spec says where the types live, how one
call builds its tool list, how the loaded set survives Turns, and how
each adapter maps and replays search blocks. Wire shapes come from
provider docs read 2026-12-02.

## Types and where they live

| Package | Addition |
|---|---|
| `tool` | `Definition.DeferLoading bool` (`defer_loading`); `DeferLoading(set Toolset) Toolset`, which resolves `set` on each call and returns copies with the flag set, so MCP `Refresh` additions are deferred too. |
| `llm` | `FeatureToolSearch` (`tool_search`): the provider's own tool search. `ContentLoadedTools` (`loaded_tools`) with payload `Content.LoadedTools []string` (the full set loaded before this message), and `LoadedToolsMessage(names []string) Message`. `Input.LoadedTools []string`: deferred tools in `Tools` that the model already loaded (empty in Dashi mode, which sends them in full). `ProviderToolResult.LoadedTools []string`: tools loaded by this result. `RequestSnapshot.DeferLoadingIgnoredTools []string` (`defer_loading_ignored_tools`): names of tools sent in full although `DeferLoading` was set; only the root turns it into a warning. |
| root `dashi` | `SearchToolsTool = "dashi_search_tools"`; `ToolSearchMode` with `ToolSearchModeProvider` (`provider`) and `ToolSearchModeDashi` (`dashi`); `ModelFact.LoadedTools` (`loaded_tools`) and `ModelFact.ToolSearch` (`tool_search`); `WarningDeferLoadingIgnored` (`defer_loading_ignored`), `WarningDeferredToolsDropped` (`deferred_tools_dropped`): deferred tools that were not loaded were left out of a call whose tool choice was not auto. Files `run_tool_search.go` and `history_loaded_tools.go`. |
| `internal/toolsearch` | Short description, BM25 ranking over `tool.Definition`. No `dashi` types. |
| `internal/providercontent` | Shared adapter rules: drop loaded-tools messages; keep or omit replayed search blocks. |
| `providers/anthropic/messages` | Wire; `Config.ToolSearchVariant` of type `ToolSearchVariant`, with `ToolSearchVariantBM25` (`bm25`, the zero-value default) and `ToolSearchVariantRegex` (`regex`). |
| `providers/openai/responses` | Wire for OpenAI, later Grok and Meta. |
| `catalog` | `tool_search: supported` on verified models only. |
| `compaction` | Keep the last loaded-tools message. |

`ModelFact.LoadedTools` holds the names of deferred tools loaded before
this call started (the full set), in first-load order. It may name a tool this call does
not offer (hidden, unselected, or no longer deferred); such a name has no
effect on the wire. `ModelFact.Tools` keeps its meaning: every tool the
call offered, deferred ones with the flag set, plus `dashi_search_tools`
in Dashi mode. `ToolSearch` is empty when the call offered no deferred
tool.

## Building one call's tool list

`run_model.go` today: toolset → `selectTools` → output tool → hooks
(`Hide`) → fact. Tool search runs after hooks, in `run_tool_search.go`:

1. **Mode.** If no offered tool is deferred, stop: nothing changes. Else
   `ToolSearchModeProvider` when `Client.ModelInfo(model)` marks
   `FeatureToolSearch` supported, otherwise `ToolSearchModeDashi`. Only
   the destination model picks the mode; tool choice never does.
2. **Loaded set.** The previous call's set plus loads since then (see
   below); for the first call, the last loaded-tools message in the
   Turn's history.
3. **Tool choice.** With `auto` or no choice, continue. Otherwise the
   call offers no search: deferred tools that are not loaded are dropped,
   except a named one, and the rest are sent in full. One
   `WarningDeferredToolsDropped` names the dropped tools.
4. **Wire list (`llm.Input.Tools`).** In Dashi mode: tools that are not
   deferred, `dashi_submit_output` if structured, `dashi_search_tools`,
   then loaded tools in load order with the flag cleared. Deferred tools
   that are not loaded are not sent. Deferred provider tools are sent in full
   with `WarningDeferLoadingIgnored`. In provider mode: every tool in
   its order with the flag as set, and `Input.LoadedTools` set. The
   adapter adds the provider's search tool.
5. **Warnings from the adapter.** For each name in
   `RequestSnapshot.DeferLoadingIgnoredTools`, the root adds
   `WarningDeferLoadingIgnored`.

Dispatch accepts a call to any tool in `ModelFact.Tools`, so a deferred
tool that is not loaded runs (R-2). Hidden tools answer as today.

## The loaded set across calls and Turns

Within a Turn the set grows from recorded facts only:

- a provider result: names in `ProviderToolResult.LoadedTools`;
- a `dashi_search_tools` outcome: `tool.Outcome.Data` is
  `{"loaded_tools":[...]}`, the tools loaded by this result;
- a finished call whose `ToolFact.Definition.DeferLoading` is set.

Each call's start step records the set in `ModelFact.LoadedTools`, so
replay reads it and never recomputes it from blocks.

Across Turns, `TurnMessages` ends the Turn's messages with
`llm.LoadedToolsMessage(set)` when the final set is non-empty: a
standalone user-role message, like a reminder, holding the full ordered
set. The last one in a history wins. `BuildHistory` and `session` need
no change. Rules for the new content kind:

- `llm.Input.Validate` and `validateHistory` accept it only alone in a
  user message; `ContextItem` rejects it.
- The root strips these messages from `Input.Messages`;
  `providercontent` drops any left (direct `llm` callers), with no
  content change, since it was never model content.
- `ForeignProviderToolActivity` does not touch it (it is not provider
  activity), so handoff keeps it.
- `compaction.Compactor` keeps the last one in `Keep[:SummaryAt]`, next
  to system messages; the summary transcript and the deterministic
  fallback skip it. Active compaction does not need it: replay state
  carries the set.
- Transcripts render it as one line, "Loaded tools: refund, …".

## Dashi search

`dashi_search_tools` is a local tool the runner executes without hooks,
like `dashi_submit_output` is handled by the runner. Schema:

```json
{"type":"object","properties":{
  "query":{"type":"string","description":"Words describing the tool you need."},
  "names":{"type":"array","items":{"type":"string"},"description":"Exact names of tools to load."}}}
```

Its description says to call it before using a listed tool, then lists
`name: short description` per deferred tool not yet loaded; past 200
tools it lists names only. The short description is the first sentence of `Description` (up to
`. `, `!`, `?`, or a newline), cut at a word boundary to 120 characters.

`names` load the matching deferred tools; unknown names are listed back.
`query` ranks deferred tools not yet loaded with BM25 over the name split on
`_`, `-`, and case, the description, and argument names and descriptions;
the top five with a positive score load. A call with neither argument
gets an error result that tells the model to pass one. The text result
lists the newly loaded names, now callable; a query with no match lists all deferred
names. The outcome's `Data` records the loads.

## Provider adapters

Shared rule (`providercontent`): a replayed search block pair is sent
only when the request offers the provider search tool and every tool the
block loaded. Otherwise the pair is omitted with an
`omit_provider_tool_activity` change (R-4, non-`auto` calls, Meta
conflicts). Each name in `Input.LoadedTools` that no kept block loaded
is sent in full (flag cleared), appended after the other tools in load
order. This is what handoff, compaction, and hiding fall back to.

**Anthropic Messages.** Deferred tool: `defer_loading: true`, never with
`cache_control` (breakpoints move to the last tool that is not
deferred). When any wire tool is deferred, the adapter adds the search
tool for `Config.ToolSearchVariant`: BM25 `{"type":
"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"}` or the
regex type; with no deferred tool it sends none, so a search tool never
meets `any`. `NewMCPTool` with `DeferLoading` sends
`default_config.defer_loading`; any other deferred provider tool goes in
`DeferLoadingIgnoredTools`.
Decoding: `server_tool_use` already decodes as `ProviderToolUse`.
**Fix:** `tool_search_tool_result` joins the provider-result case in
`messages.go` and decodes as `ProviderToolResult` with `LoadedTools`
from `content.tool_references[].tool_name`, and `IsError` for
`tool_search_tool_result_error` (HTTP 200). Today it decodes as
`ContentOpaque`, which blocks handoff. Replay sends the original bytes.
`meter.go` already bills neither search tool. Pause_turn needs nothing
new.

**OpenAI Responses.** Deferred function: `defer_loading: true`; adapter
adds `{"type":"tool_search"}`. `tool_search_call` decodes as
`ProviderToolUse`, `tool_search_output` as `ProviderToolResult` with
`LoadedTools` from `tools[].name`; both replay as received, same origin
only. Deferred `mcp` provider tools may later map to `defer_loading`;
until then `DeferLoadingIgnoredTools`.

**Grok and Meta (later part).** Same items; Grok args `{query, limit}`.
Meta: with JSON-schema output or effort `none`, the adapter sends
deferred tools in full, no `tool_search`, and lists them in
`DeferLoadingIgnoredTools`; the shared rule omits old search items.

**Gemini Interactions (last part).** `defer_loading` and
`short_description` (the short description) on functions; `tool_search_call`
and `tool_search_result` steps with signatures replay unchanged.
`usage.total_tool_use_tokens` counts as input.

**Dashi-mode providers** need no adapter change: they never see a
deferred tool.

## Records, live updates, Spend, estimate

- **Facts and replay.** `LoadedTools` and `ToolSearch` are on the
  `model_call_started` step; replay checks the set it rebuilds against
  them like other start fields. No new step kind.
- **Live updates.** Dashi search streams `tool_started` and
  `tool_finished`. Provider search arrives as provider tool activity in
  model deltas and results, as web search does today.
- **Spend.** No meter. Loaded definitions are input tokens.
- **Estimate (R-6).** `llm.EstimatedInputTokens` subtracts, for each
  wire tool with the flag set and not in `Input.LoadedTools`, the bytes of
  its `Schema`: it counts name and description, the most any provider
  shows. Dashi mode needs nothing: tools that are not loaded are not in
  the body.

## Alternatives considered

- **Loaded set from a Start field the host copies.** Rejected: every host
  must write code, and `session` would need it too.
- **Derive the set from provider blocks in history.** Rejected:
  compaction removes them and handoff omits them (the pitfall in three
  other libraries).
- **A `messages.NewToolSearchTool` provider tool for the variant,**
  like `NewWebSearchTool`. Rejected: an Anthropic-only tool in
  `Runner.Tools` fails a handoff to another provider, and the variant is
  a provider tuning choice, so it is a `messages.Config` field.

## Tradeoffs

- A non-`auto` call in provider mode changes the tools list and omits
  search blocks, so that call and the next miss the cache.
- After handoff or compaction, loaded tools flip from deferred to full,
  a one-time cache reset.
- `ModelFact.Tools` still records every deferred definition per call, as
  today; records do not shrink.
- One stored message per Turn with loads; it is never sent.

## Tests

- **Unit (root):** mode choice; list order and load-order append; tool
  choice rule and warning; a call to a tool that is not loaded runs and
  loads it; hidden loaded tool; loaded-tools message written, read, last
  wins; compaction keeps it; replay
  equality; `dashi_search_tools` query, names, no match, reserved name.
- **`internal/toolsearch`:** short description cuts; ranking.
- **Provider contract tests (`providers/*_test.go`):** every Dashi-mode
  case gets no deferred tool; Anthropic and Responses request fixtures
  with deferred tools and the search tool; decode and byte-exact replay
  of search blocks; omission on handoff, on non-`auto`, on a missing
  referenced tool; Anthropic search result no longer opaque; estimate.
- **`ExampleRunner_deferLoading`:** a fake client, two deferred tools,
  one search, one call.
- **Live (a few calls, small inputs):** Anthropic: search, load, call,
  cache read above zero. OpenAI: the same, plus one call with 30 small
  tools deferred and one not deferred; log both input token counts in
  `docs/dev/live-tests.md`.

## Stacked PR plan

On `docs/tool-search-prd` (the PRD PR holds the PRD and this spec):

1. **Core:** `tool`, `llm` types, root mode and lists, Dashi search,
   facts, loaded-tools message, compaction, estimate, the Anthropic
   decode fix,
   Example test, `tools.md`, `mcp.md`, provider matrix, CHANGELOG.
2. **Anthropic provider search:** catalog, wire,
   `Config.ToolSearchVariant`, MCP connector, live check.
3. **OpenAI provider search:** catalog, wire, live check with the
   saving measurement.
4. **Grok and Meta** (may slip to an issue).
5. **Gemini Interactions,** after gemini-interactions-chat merges (may
   slip to an issue).

## Open questions

- Does Anthropic accept `any` with deferred tools in history but no
  search tool? The design avoids the case by omitting blocks; the
  Anthropic live check tries one `any` call to confirm no 400.
