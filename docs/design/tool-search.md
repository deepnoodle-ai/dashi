# Tool search

Status: Draft · Author: tool-search track · Date: 2026-12-02\
Workflow: Spec, then build in stacked parts with independent review.\
Requirements: [Offer many tools without sending every definition](../prds/tool-search.md)

The PRD holds the terms, rules, and decisions; this spec holds the
mechanics. Wire shapes come from provider docs read 2026-12-02.

## Types and where they live

| Package | Addition |
|---|---|
| `tool` | `Definition.DeferLoading bool` (`defer_loading`); `DeferLoading(set Toolset) Toolset`, which resolves `set` on each call and returns copies with the flag set, so MCP `Refresh` additions are deferred too. |
| `llm` | `FeatureToolSearch` (`tool_search`). `ContentLoadedTools` (`loaded_tools`) with `Content.LoadedTools []string` (the full set loaded before this message) and `LoadedToolsMessage(names []string) Message`. `Input.OfferedLoadedTools []string`: deferred tools in `Tools` that the model already loaded (empty in Dashi mode). `ProviderToolResult.LoadedTools []string`: tools loaded by this result. `RequestSnapshot.DeferLoadingIgnoredTools []string` (`defer_loading_ignored_tools`): tools sent in full although `DeferLoading` was set. |
| root `dashi` | `SearchToolsTool = "dashi_search_tools"`; `ToolSearchMode` with `ToolSearchModeProvider` (`provider`) and `ToolSearchModeDashi` (`dashi`); `ModelFact.LoadedTools` (`loaded_tools`) and `ModelFact.ToolSearch` (`tool_search`); `WarningDeferLoadingIgnored` (`defer_loading_ignored`) and `WarningDeferredToolsDropped` (`deferred_tools_dropped`). Files `run_tool_search.go`, `history_loaded_tools.go`. |
| `internal/toolsearch` | Short description, BM25 ranking over `tool.Definition`. No `dashi` types. |
| `internal/providercontent` | Shared adapter rules: drop loaded-tools messages; keep or drop replayed search blocks. |
| `providers/anthropic/messages` | Wire; `Config.ToolSearchVariant` (`ToolSearchVariantBM25` = `bm25`, the zero value; `ToolSearchVariantRegex` = `regex`). |
| `providers/openai/responses` | Wire for OpenAI, later Grok and Meta. |
| `catalog` | `tool_search: supported` on verified models only. |
| `compaction` | Keep the last loaded-tools message. |

`ModelFact.LoadedTools` is the full set loaded before this call, in
first-load order. It may name a tool this call does not offer (hidden,
unselected, or no longer deferred); such a name has no effect on the
wire. `ModelFact.Tools` keeps its meaning: every tool the call offered,
deferred ones with the flag set (in Dashi mode also those not sent),
plus `dashi_search_tools` in Dashi mode; tools dropped by a non-`auto`
call are not in it. `ToolSearch` is empty when the call offered no deferred tool.

## Building one call's tool list

`run_model.go` today: toolset → `selectTools` → output tool → hooks
(`Hide`) → fact. Tool search runs after hooks, in `run_tool_search.go`:

1. **Mode.** If no offered tool is deferred, stop: nothing changes. Else
   `ToolSearchModeProvider` when `Client.ModelInfo(model)` marks
   `FeatureToolSearch` supported, otherwise `ToolSearchModeDashi`. Tool
   choice never changes the mode.
2. **Loaded set.** The previous call's set plus loads since then; for
   the first call, the last loaded-tools message in the Turn's history.
3. **Non-auto tool choice** ([PRD rule](../prds/tool-search.md#tool-choice)).
   If the choice is set and not `auto`, the wire list is: tools that are
   not deferred, `dashi_submit_output` if structured, then loaded tools
   and a named deferred tool, all with the flag cleared. No
   `dashi_search_tools`, no flag, so no adapter adds a search tool;
   `Input.OfferedLoadedTools` is empty. One
   `WarningDeferredToolsDropped` names the deferred tools dropped. Skip
   step 4.
4. **Wire list (`llm.Input.Tools`).** Dashi mode: tools that are not
   deferred, `dashi_submit_output` if structured, `dashi_search_tools`,
   then loaded tools in load order with the flag cleared; deferred tools
   that are not loaded are dropped. Deferred provider tools go in full
   with `WarningDeferLoadingIgnored`. Provider mode: every tool in its
   order with the flag as set, and `Input.OfferedLoadedTools` set; the
   adapter adds the provider's search tool.
5. **Adapter warnings.** For each name in
   `RequestSnapshot.DeferLoadingIgnoredTools`, the root adds
   `WarningDeferLoadingIgnored`.

**Dispatch** binds model calls against the Turn's toolset after
`Agent.Tools` selection, minus tools hidden for this call, plus the
reserved tools. It does not bind against the wire list, which in Dashi
mode lacks deferred tools that are not loaded. So a call to such a tool runs after argument validation and
loads it (R-2); a hidden tool answers with `HiddenReply` as today.

## The loaded set across calls and Turns

Within a Turn the set grows from recorded facts only:

- a provider result: names in `ProviderToolResult.LoadedTools`;
- a `dashi_search_tools` outcome: `tool.Outcome.Data` is
  `{"loaded_tools":[...]}`, the tools loaded by this result;
- a finished call whose `ToolFact.Definition.DeferLoading` is set.

Each call's start step records the set in `ModelFact.LoadedTools`;
replay reads it and never recomputes it from blocks.

Across Turns, `TurnMessages` ends the Turn's messages with
`llm.LoadedToolsMessage(set)` when the set is non-empty: a standalone
user-role message holding the full ordered set. The last one in a
history wins. `BuildHistory` and `session` need no change. Rules:

- `llm.Input.Validate` and `validateHistory` accept it only alone in a
  user message; `ContextItem` rejects it.
- The root strips these messages from `Input.Messages`;
  `providercontent` drops any left (direct `llm` callers), with no
  content change, since it was never model content.
- `ForeignProviderToolActivity` does not touch it, so handoff keeps it.
- `compaction.Compactor` keeps the last one in `Keep[:SummaryAt]`, next
  to system messages; the summary transcript and the deterministic
  fallback skip it. Active compaction does not need it: replay state
  carries the set.
- Transcripts render it as one line, "Loaded tools: refund, …".

## Dashi search

`dashi_search_tools` is a local tool the runner executes without hooks,
as it handles `dashi_submit_output`. Schema:

```json
{"type":"object","properties":{
  "query":{"type":"string","description":"Words describing the tool you need."},
  "names":{"type":"array","items":{"type":"string"},"description":"Exact names of tools to load."}}}
```

Its description says to call it before using a listed tool, then lists
`name: short description` per deferred tool not yet loaded; past 200
tools it lists names only. The short description (PRD Concepts) ends at
`. `, `!`, `?`, or a newline and is cut at a word boundary.

`names` load the matching deferred tools; unknown names are listed back.
`query` ranks deferred tools not yet loaded with BM25 over the name
split on `_`, `-`, and case, the description, and argument names and
descriptions; the top five with a positive score load. A call with
neither argument gets an error result asking for one. The text result
lists the newly loaded names. A query with no match lists the first 200
deferred tool names not yet loaded, in toolset order, and the count of
the rest. The outcome's `Data` records the loads.

## Provider adapters

Shared rule (`providercontent`): a replayed search block pair is sent
only when the request offers the provider search tool and every tool the
block loaded. Otherwise the pair is dropped with an
`omit_provider_tool_activity` change (R-4, non-`auto` calls, Meta
conflicts). Each name in `Input.OfferedLoadedTools` that no kept block
loaded is sent in full (flag cleared), after the other tools in load
order. Handoff, compaction, and hiding fall back to this.

**Anthropic Messages.** Deferred tool: `defer_loading: true`, never with
`cache_control` (breakpoints move to the last tool that is not
deferred). When any wire tool is deferred, the adapter adds the search
tool for `Config.ToolSearchVariant`: BM25 `{"type":
"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"}` or the
regex type; with no deferred tool it sends none. `NewMCPTool` with
`DeferLoading` sends `default_config.defer_loading`; any other deferred
provider tool goes in `DeferLoadingIgnoredTools`. Decoding:
`server_tool_use` already decodes as `ProviderToolUse`. **Fix:**
`tool_search_tool_result` joins the provider-result case in
`messages.go` and decodes as `ProviderToolResult` with `LoadedTools`
from `content.tool_references[].tool_name`, and `IsError` for
`tool_search_tool_result_error` (HTTP 200). Today it decodes as
`ContentOpaque`, which blocks handoff. Replay sends the original bytes.
`meter.go` already bills neither search tool.

**OpenAI Responses.** Deferred function: `defer_loading: true`; the
adapter adds `{"type":"tool_search"}`. `tool_search_call` decodes as
`ProviderToolUse`, `tool_search_output` as `ProviderToolResult` with
`LoadedTools` from `tools[].name`; both replay as received, same origin
only. Deferred `mcp` provider tools go in `DeferLoadingIgnoredTools`.

**Grok and Meta (later part).** Same items; Grok args `{query, limit}`.
Meta rejects its tool search with JSON-schema output or reasoning effort
`none`; on such a call the adapter sends deferred tools in full, adds no
`tool_search`, and lists them in `DeferLoadingIgnoredTools` (R-5); the
shared rule drops old search items. Until this part, Meta uses Dashi
search and the rule does not apply.

**Gemini Interactions (last part).** `defer_loading` and
`short_description` on functions; `tool_search_call` and
`tool_search_result` steps with signatures replay unchanged.
`usage.total_tool_use_tokens` counts as input.

**Dashi-mode providers** need no adapter change: they never see a
deferred tool.

## Records, live updates, Spend, estimate

- **Facts and replay.** `LoadedTools` and `ToolSearch` are on the
  `model_call_started` step; replay checks the set it rebuilds against
  them. No new step kind.
- **Live updates.** As PRD UC-1 and UC-2; nothing new.
- **Spend.** No meter. Loaded definitions are input tokens.
- **Estimate (R-6).** `llm.EstimatedInputTokens` subtracts the `Schema`
  bytes of each wire tool with the flag set and not in
  `Input.OfferedLoadedTools`. Dashi mode needs nothing.

## Tradeoffs

Alternatives are in the PRD's Decisions.

- A non-`auto` call in provider mode changes the tools list and drops
  search blocks, so that call and the next miss the cache.
- After handoff or compaction, loaded tools flip from deferred to full,
  a one-time cache reset.
- `ModelFact.Tools` still records every deferred definition per call;
  records do not shrink.
- One stored message per Turn with loads; it is never sent.

## Tests

Each PRD use case gets a test. In addition:

- **Unit (root):** mode choice; list order; loaded-tools message last
  wins; hidden loaded tool; reserved name.
- **Dispatch:** the model calls a deferred tool it has not loaded,
  in Dashi mode and in provider mode; the call runs and loads the tool.
- **Non-auto tool choice:** in each mode, a named deferred tool and tool choice
  `any`: no search tool on the wire, no flag on any tool, one
  `deferred_tools_dropped` warning.
- **`dashi_search_tools`:** query, names, neither; a no-match query with
  300 deferred tools returns 200 names and the count of the rest.
- **`internal/toolsearch`:** short description cuts; ranking.
- **Provider contract tests:** Dashi-mode cases get no deferred tool;
  Anthropic and Responses fixtures with deferred tools; decode and
  byte-exact replay of search blocks; dropping on handoff, non-`auto`,
  and a missing referenced tool; estimate.
- **`ExampleRunner_deferLoading`:** fake client, one search, one call.
- **Live (a few small calls):** Anthropic: search, load, call, cache read
  above zero, and one `any` call with search blocks in history (no 400).
  OpenAI: the same, plus 30 small tools deferred against not deferred;
  log both input token counts in `docs/dev/live-tests.md`.

## Stacked PR plan

On `docs/tool-search-prd`:

1. **Core:** `tool`, `llm` types, root mode, lists, and dispatch, Dashi
   search, facts, loaded-tools message, compaction, estimate, the
   Anthropic decode fix, Example test, `tools.md`, `mcp.md`, provider
   matrix, CHANGELOG.
2. **Anthropic provider search:** catalog, wire,
   `Config.ToolSearchVariant`, MCP connector, live check.
3. **OpenAI provider search:** catalog, wire, live check with the saving
   measurement.
4. **Grok and Meta** (#421, may move out).
5. **Gemini Interactions** (#422), after gemini-interactions-chat merges
   (may move out).
