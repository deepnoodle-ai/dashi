# Tool search

Status: Draft · Author: tool-search track · Date: 2026-12-02\
Workflow: Spec, then build in stacked parts with independent review.\
Requirements: [Offer many tools without sending every definition](../prds/tool-search.md)

The PRD holds the terms, rules, and decisions; this spec holds the
mechanics. Wire shapes come from provider docs read 2026-12-02.

## Types and where they live

| Package | Addition |
|---|---|
| `tool` | `Definition.DeferLoading bool` (`defer_loading`); `DeferLoading(set Toolset, opts ...DeferLoadingOption) Toolset`, which resolves `set` on each call and returns copies with the flag set, so MCP `Refresh` additions are deferred too. Part 3b: `Namespace{Name, Description}` and `Definition.Namespace` (`namespace`, omitzero); `WithNamespace(name, description string) DeferLoadingOption`, which replaces any namespace. |
| `mcp` | Part 3b: sets `Definition.Namespace` per server ([Namespaces](#namespaces)). |
| `llm` | `FeatureToolSearch` (`tool_search`). `ContentLoadedTools` (`loaded_tools`) with `Content.LoadedTools []string` (the full set loaded before this message) and `LoadedToolsMessage(names []string) Message`. `Input.OfferedLoadedTools []string`: deferred tools in `Tools` that the model already loaded (empty in Dashi mode). `ProviderToolResult.LoadedTools []string`: tools loaded by this result. `RequestSnapshot.DeferLoadingIgnoredTools []string` (`defer_loading_ignored_tools`): tools sent in full although `DeferLoading` was set. |
| root `dashi` | `SearchToolsTool = "dashi_search_tools"`; `ToolSearchMode` with `ToolSearchModeProvider` (`provider`) and `ToolSearchModeDashi` (`dashi`); `ModelFact.LoadedTools` (`loaded_tools`) and `ModelFact.ToolSearch` (`tool_search`); `WarningDeferLoadingIgnored` (`defer_loading_ignored`) and `WarningDeferredToolsDropped` (`deferred_tools_dropped`); part 3b: `WarningNamespaceMerged` (`namespace_merged`). Files `run_tool_search.go`, `history_loaded_tools.go`. |
| `internal/toolsearch` | Short description, BM25 ranking over `tool.Definition`. No `dashi` types. |
| `internal/providercontent` | Shared adapter rules: drop loaded-tools messages; keep or drop replayed search blocks. |
| `providers/anthropic/messages` | Wire; `Config.ToolSearchVariant` (`ToolSearchVariantBM25` = `bm25`, the zero value; `ToolSearchVariantRegex` = `regex`). |
| `providers/openai/responses` | Wire for OpenAI, later Grok and Meta. |
| `catalog` | `tool_search: supported` on verified models only. |
| `compaction` | Keep the last loaded-tools message. |

`ModelFact.LoadedTools` (PRD R-1) may name a tool this call does not
offer (hidden, unselected, or no longer deferred), with no wire effect.
`ModelFact.Tools` keeps its meaning: every tool offered (dispatch binds
calls to these), not the wire list. Deferred tools keep the flag, in
Dashi mode also those not sent; `dashi_search_tools` is last in Dashi mode
on every `auto` call; the provider's search tool is not in
it; tools a non-`auto` call dropped stay in it. `ToolSearch` is empty
when the call offered no deferred tool.

## Building one call's tool list

`run_model.go` today: toolset → `selectTools` → output tool → hooks
(`Hide`) → fact. Tool search runs after hooks (`run_tool_search.go`):

1. **Mode.** If no offered tool is deferred, stop: nothing changes. Else
   `ToolSearchModeProvider` when `Client.ModelInfo(model)` marks
   `FeatureToolSearch` supported, otherwise `ToolSearchModeDashi`.
2. **Loaded set.** The previous call's set plus loads since then; for
   the first call, the last loaded-tools message in the Turn's history.
3. **Non-auto tool choice** ([PRD rule](../prds/tool-search.md#tool-choice)).
   Wire order: tools that are not deferred, `dashi_submit_output` if
   structured, then loaded tools and a named deferred tool. No
   `dashi_search_tools` and no flag, so no adapter adds a search tool;
   `Input.OfferedLoadedTools` is empty; one
   `WarningDeferredToolsDropped` names the dropped tools. In both modes a
   deferred provider tool stays in its place, sent in full with
   `WarningDeferLoadingIgnored` (R-5), and is not dropped. Skip step 4.
4. **Wire list (`llm.Input.Tools`).** Dashi mode: tools that are not
   deferred, `dashi_submit_output` if structured, `dashi_search_tools`,
   then loaded tools in load order with the flag cleared; unloaded
   deferred tools are dropped. Deferred provider tools go in full
   with `WarningDeferLoadingIgnored`. Provider mode: every tool in its
   order with the flag as set, and `Input.OfferedLoadedTools` set; the
   adapter adds the provider's search tool.
5. **Adapter warnings.** The root adds `WarningDeferLoadingIgnored` for
   each name in `RequestSnapshot.DeferLoadingIgnoredTools`.

**Dispatch** binds model calls against the Turn's toolset after
`Agent.Tools` selection, minus tools hidden for this call, plus the
reserved tools; not against the wire list, which in Dashi mode lacks
unloaded deferred tools. So such a call runs and loads the tool (R-2); a
hidden tool answers with `HiddenReply` as today.

## The loaded set across calls and Turns

Within a Turn the set grows from recorded facts only: names in
`ProviderToolResult.LoadedTools`; a `dashi_search_tools` outcome, whose
`tool.Outcome.Data` is `{"loaded_tools":[...]}` (the tools loaded by
this result); and a finished call whose
`ToolFact.Definition.DeferLoading` is set.

Across Turns, `TurnMessages` ends the Turn's messages with
`llm.LoadedToolsMessage(set)` when the set is non-empty: a standalone
user-role message holding the full ordered set; the last in a history
wins. `BuildHistory` and
`session` need no change. Rules:

- `llm.Input.Validate` and `validateHistory` accept it only alone in a
  user message; `ContextItem` rejects it.
- The root keeps the history's last one in `Input.Messages` (earlier
  ones are left out) so the adapter can read it (see Provider adapters);
  `providercontent` drops it before the wire with no content change,
  since it was never model content. Every adapter goes through it.
  `ForeignProviderToolActivity` does not touch it, so handoff keeps it.
- `compaction.Compactor` keeps the last one in `Keep[:SummaryAt]` with
  the system messages; the summary transcript and deterministic fallback
  skip it. Active compaction needs none: replay state carries the set,
  and it never covers history. Transcripts skip it.

## Dashi search

`dashi_search_tools` is a local tool the runner executes without hooks,
as it handles `dashi_submit_output`. Schema:

```json
{"type":"object","properties":{
  "query":{"type":"string","description":"Words describing the tool you need."},
  "names":{"type":"array","items":{"type":"string"},"description":"Exact names of tools to load."}}}
```

Its description says to call it before using a listed tool, then lists
`name: short description` per deferred tool, loaded or not, in toolset
order, so the description does not change as tools load; past 200 tools,
names only. The short description (PRD Concepts) ends at `. `, `!`,
`?`, or a newline and is cut at a word boundary.

`names` load the matching deferred tools; unknown names are listed back.
`query` ranks unloaded deferred tools with BM25 over the name split on
`_`, `-`, and case, the description, and argument names and
descriptions, ignoring common English stop words ("the", "to"); each
hit scoring at least half the top score loads, at most five, so a query
with one clear match loads one tool. Neither argument:
an error result asking for one. The text result lists the newly loaded
names; a query with no match lists the first 200 unloaded deferred tool
names, in toolset order, and the count of the rest. A result that loads
tools ends with a `Definitions:` line and a JSON array of those tools as
`{"type":"function","name","description","parameters"}`, the shape of
OpenAI's `tool_search_output`, as native search results show what they
load. The same definitions also go on the wire with the next call; the
copy in the result is for models that do not look there. The outcome's
`Data` records the loads.

## Provider adapters

Shared rule (`providercontent`): a replayed search block pair is sent
only if the request offers the provider search tool and every tool the
block loaded; otherwise it is dropped with an
`omit_provider_tool_activity` change (R-4, non-`auto` calls, Meta
conflicts). A name in `Input.OfferedLoadedTools` is covered by a kept
block that loaded it or by a tool call to it in the messages; covered
tools stay deferred in place, and only uncovered ones are sent in full
(flag cleared), after the other tools in load order. A deferred MCP
connector counts as holding any loaded name the request does not list,
unless the history shows it is a function tool: a loaded-tools message
names it (that set holds only function tools) or a function tool call
does; then the pair drops. Without `ProviderToolOmit`,
a pair that loaded a tool the request does not offer fails Prepare. A
direct `llm` caller has no runner record, so beside a deferred connector
it must add `llm.LoadedToolsMessage` naming its loaded function tools to
get the drop or the error; without one the pair is kept. The runner is
such a caller within a Turn: in provider mode, after the Turn's first
model call, it ends the model input with a loaded-tools message naming
the replayed loaded set, so a function tool loaded and hidden in the
same Turn, never called, is not taken as the connector's (#434).
Preparation drops the message, so the wire body is unchanged. Handoff,
compaction, and hiding fall back to this. Dashi-mode providers need no
adapter change: they never see a deferred tool.

**Anthropic Messages.** Deferred tool: `defer_loading: true`, never with
`cache_control` (breakpoints move to the last tool that is not
deferred). When any wire tool is deferred, the adapter adds the search
tool for `Config.ToolSearchVariant`: BM25 `{"type":
"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"}` or the
regex type. `NewMCPTool` with
`DeferLoading` sends `default_config.defer_loading`; any other deferred
provider tool goes in `DeferLoadingIgnoredTools`. Decoding:
`server_tool_use` already decodes as `ProviderToolUse`. **Fix:**
`tool_search_tool_result` joins the provider-result case in
`messages.go` and decodes as `ProviderToolResult` with `LoadedTools`
from `content.tool_references[].tool_name`, and `IsError` for
`tool_search_tool_result_error` (HTTP 200), replacing today's
`ContentOpaque`. Replay sends the original bytes. `meter.go` already
bills neither search tool.

**OpenAI Responses.** Deferred function: `defer_loading: true`; the
adapter adds `{"type":"tool_search"}`. `tool_search_call` decodes as
`ProviderToolUse`, `tool_search_output` as `ProviderToolResult` with
`LoadedTools` from `tools[].name`; both replay as received, same origin
only. Deferred `mcp` provider tools go in `DeferLoadingIgnoredTools`.

**Grok and Meta.** Meta: same items and replay rule as OpenAI; the
catalog marks every Muse chat model. Meta rejects its tool search with
reasoning effort `none`; then the adapter sends deferred tools in full,
adds no `tool_search`, and lists them in `DeferLoadingIgnoredTools`
(R-5). JSON-schema output never reaches Meta's wire (turns use
`dashi_submit_output`; the client refuses `OutputSchema`). xAI's tool
search (args `{query, limit}`) is for alpha users only, so Grok uses
Dashi search.

**Gemini Interactions (part 5).** `defer_loading` on deferred functions,
plus `short_description` when Dashi's is shorter; `{"type":"tool_search"}`
last. `tool_search_call` decodes as `ProviderToolUse` named
`tool_search` (no meter: no separate charge), `tool_search_result` as
`ProviderToolResult` with `LoadedTools` from `result[].name` minus
Google's `default_api:` prefix (live); both replay unchanged with their
signatures. `usage.total_tool_use_tokens` is input. `gemini.NewMCPTool`
with `DeferLoading` sends `defer_loading` on its `mcp_server` entry
(#452). Google names a loaded server tool `server:tool` (live), so with
`AdaptOptions.ServerPrefixedLoadedTools` such a name belongs only to the
deferred tool `mcp:server`; a request without that server drops the pair.
Other provider tools go in full. Vertex: Google documents no tool search,
so the client reports the feature unsupported and Dashi search runs (and
refuses `mcp_server`).

## Namespaces

Part 3b. Only OpenAI Responses sends namespaces (Meta names namespaced
calls `ns.tool`, which Dashi does not map, so its tools go flat); the
Anthropic, Gemini, and Grok adapters ignore `Definition.Namespace`
(Anthropic already hides deferred descriptions; Gemini has
`short_description`). Only deferred tools are grouped; other tools go
flat.

**Setting it.** `WithNamespace` sets every tool of the set, replacing
any namespace; without it, `DeferLoading` leaves `Namespace` as it is,
so plain tools stay flat. `mcp` sets `Name` to the sanitized configured
server name and `Description` to `serverInfo.description`, else the
short description of `instructions`, else empty. `toolsearch.Namespaces`
sanitizes each name like an MCP tool name (letters, digits, `_`, `-`;
anything else becomes `_`; cut to the tool name limit), never failing.
To split a server, two small `tool.Toolset` filters over it each go
through `DeferLoading`; `mcp.md` shows it.

**Root (step 4).** Tools with one namespace name form one namespace,
placed at its first tool; the first nonempty description wins, and two
different nonempty descriptions add one `WarningNamespaceMerged`. On the
wire copies, an empty description becomes the automatic description
(PRD API): `name: short description` per tool, in order, joined by `; `,
cut at an entry boundary within 500 characters with `; and N more.` A
namespace named like an offered tool gets `_tools` appended (OpenAI
gives a flat function a namespace equal to its name). Non-`auto` calls
send no deferred tool, so no namespace.

**Responses adapter.** A namespace is sent as
`{"type":"namespace","name","description","tools":[...]}`, inner order
kept, `defer_loading` on each inner function. A name in
`Input.OfferedLoadedTools` that no kept block loaded goes inside its
namespace with the flag cleared. Decoding already flattens namespaces
into `LoadedTools`. A `function_call` Dashi builds (not raw replay) for
a namespaced tool sets `namespace`: live, without it the model repeated
a call whose result it already had.

**Replay and handoff.** Calls bind by name (PRD R-7), so a foreign
Responses call's `namespace` is familiar in `providercontent` and
handoff drops it. The shared replay rule adds: a search pair is dropped
(`omit_provider_tool_activity`) when a tool it loaded is in another
namespace on this call (a renamed `WithNamespace` or server), so loaded
tools are sent in full.

**Dashi search** ignores namespaces: one line per tool, as before.

**Size.** A 40-tool namespace lists for 391 input tokens (1,225 in
full), but a search without a query loads all 40 (PRD Decisions), so
`tools.md` advises under 10 tools per namespace.

## Records, Spend, estimate, tradeoffs

- **Facts and replay.** `LoadedTools` and `ToolSearch` are on the
  `model_call_started` step; replay reads them, never recomputes the set
  from blocks, and checks the set it rebuilds against them; no new step
  kind. Live updates as PRD UC-1 and UC-2. No Spend meter; loaded
  definitions are input tokens.
- **Estimate (R-6).** `llm.EstimatedInputTokens` subtracts the `Schema`
  bytes of each wire tool flagged and not in `Input.OfferedLoadedTools`,
  and its `Description` bytes too when it has a namespace, then adds
  each namespace's description once; Dashi mode needs nothing. Records
  need no new field: `ModelFact.Tools` carries each definition's
  namespace.
- **Tradeoffs** (alternatives are in the PRD's Decisions). A non-`auto`
  call in provider mode changes the tools list and drops search blocks:
  it and the next call miss the cache. After handoff or compaction,
  loaded tools the kept history does not call flip from deferred to
  full, a one-time cache reset. A direct call to a deferred tool keeps
  it deferred, so the cache holds; if compaction drops that call, the
  tool goes in full, a one-time reset.
  `ModelFact.Tools` still records every deferred definition per call, so
  records do not shrink. Each Turn with loads stores one message that is
  never sent.

## Tests

Each PRD use case gets a test, plus:

- **Unit (root):** mode choice; list order; loaded-tools message last
  wins; hidden loaded tool; reserved name. Dispatch, in each mode: a
  call to an unloaded deferred tool runs and loads it.
  `ExampleRunner_deferLoading`: fake client, one search, one call.
- **Non-auto tool choice:** in each mode, a named deferred tool, `any`,
  and `none`: no search tool on the wire, no flag on any tool, one
  `deferred_tools_dropped` warning; a deferred provider tool sent in full.
- **`dashi_search_tools`:** query, names, neither; a no-match query with
  300 deferred tools returns 200 names and the count of the rest.
  `internal/toolsearch`: short description cuts; ranking.
- **Provider contract:** Dashi-mode cases get no deferred tool;
  Anthropic and Responses fixtures with deferred tools; decode and
  byte-exact replay of search blocks; dropping on handoff,
  non-`auto`, and a missing referenced tool; estimate.
- **Namespaces:** plain set stays flat; MCP namespace per server and
  its description fallbacks; `WithNamespace` part of a server; automatic
  description cut; same name merges, warning only for two descriptions;
  Responses fixture with namespaces, mixed loaded and unloaded tools,
  `namespace` on built calls; foreign call with a namespace; renamed
  group drops the pair; Dashi search unchanged.
- **Live (a few small calls):** Anthropic: search, load, call, cache read
  above zero, one `any` call with search blocks in history (no 400).
  OpenAI: the same plus 30 small tools deferred against not deferred,
  both input token counts logged in `docs/dev/live-tests.md`. Part 3b,
  one run: the same 30 tools in full, flat, and in three namespaces;
  load, call, and an `any` call after a namespaced load; right tool from
  automatic descriptions; a 40-tool namespace's loads; Anthropic to
  OpenAI handoff.

## Stacked PRs on `docs/tool-search-prd`

1. **Core:** `tool`, `llm` types, root mode, lists, dispatch, Dashi
   search, facts, loaded-tools message, compaction, estimate, Anthropic
   decode fix, Example test, `tools.md`, `mcp.md`, provider matrix,
   CHANGELOG.
2. **Anthropic provider search:** catalog, wire,
   `Config.ToolSearchVariant`, MCP connector, live check.
3. **OpenAI provider search:** catalog, wire, live saving measurement.
   **3b. Namespaces** (#419), stacked on part 3: `tool` and `mcp`
   names, automatic description, Responses wire, replay rule,
   estimate, live check, `tools.md` and `mcp.md` (keep groups under 10
   tools; split a large server).
4. **Grok and Meta** (#421, may move out).
5. **Gemini Interactions** (#422), after gemini-interactions-chat merges
   (may move out).
