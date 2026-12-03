# Use many MCP tools in the terminal without a large prompt

Status: Approved\
Issue: #418  PRD PR: #447 (with the implementation)  Implementation PR: #447  Updated: 2026-12-03\
Library PRD: [`tool-search.md`](tool-search.md)

## Problem

A developer who configures MCP servers in `dashi` sends every MCP tool's
full definition on every model call. One GitHub-style server has dozens of
tools. Several servers fill the context window, cost input tokens on every
call, and make tool choice worse. The library now offers tool search, but
the CLI does not use it, so the CLI user pays the full cost.

## Context

- The library defers a toolset with `tool.DeferLoading`. Each MCP server's
  tools form one namespace. The provider runs the search where the catalog
  says it can (Anthropic, OpenAI, and Meta Responses, Gemini Interactions);
  elsewhere the model gets `dashi_search_tools`.
- Costs differ by who searches. Provider search on Anthropic and OpenAI
  runs inside the model call, and loaded definitions arrive in the
  history, so the prompt cache survives. Dashi's search is one more model
  call per search, and each load appends a definition to the tool list, so
  the cache misses once per load. On Gemini Interactions each search is an
  extra model call over the context (live: about 4,100 input tokens on a
  2,000-token prompt), but 30 large tools fell from 13,472 to 812 input
  tokens.
- `cmd/dashi` joins workspace, skill, MCP, and decide tools in `wire.go`.
  The MCP catalog is fixed for the run once startup ends. The transcript
  shows no provider tool activity today, and `dashi_search_tools` shows
  as a generic row.
- Claude Code turns tool search on by default once MCP tools pass a share
  of the context window, with `ENABLE_TOOL_SEARCH` to force it. Anthropic's
  guidance names "10+ tools" as the point where search pays.

## Users and job

Primary: a developer who codes with `dashi` and has MCP servers
configured. They want the MCP tools available without a slower, costlier,
less accurate agent, and without setup. Subagents (tasks) get the same
tools through the same toolset, so the same rule and rows apply to them.

## Concepts

- **Tool search:** the model sees MCP tools by name and a short
  description, and loads a tool's full definition when it needs it.
- **Loaded tool:** an MCP tool whose full definition the model has
  received. It stays loaded for the rest of the session.

The UI uses these two terms only. "Deferred" stays a library term.

## Use cases

### UC-1: Many MCP tools on a model with its own tool search

Configure servers with 30 MCP tools. Start `dashi` on Claude or GPT-5.4+.
Ask for a task that needs one MCP tool.

Acceptance:
- [ ] With no `tool_search` setting, the 30 MCP tools go through tool
      search. Workspace, skill, and task tools never do.
- [ ] One row per search, for both provider search and Dashi's search:
      "Loaded tool: Create issue · github" (or "Loaded tools: A, B, C and
      2 more"), or "Searched tools for “issue”" when it loaded none
      ("Searched tools" without a query). Dashi's search reads
      "Searching tools for “issue”…" while it runs. Expanding a row shows
      the input and the loaded tool names. Line mode shows the tool name,
      the query, and "loaded …" or "no tool loaded".
- [ ] The loaded tool runs under the normal call approval.
- [ ] `/mcp` says "Tool search: on (auto, default). The model sees the 30
      MCP tools by name and loads each one when it needs it."
- [ ] Live check, logged in `docs/dev/live-tests.md`: the same prompt on
      Anthropic with `on` and `off` and 30 MCP tools. Record input tokens
      per call and that the model called the right MCP tool.

### UC-2: Few MCP tools, or a model without its own tool search

Acceptance:
- [ ] With 9 or fewer MCP tools, or on a model whose catalog entry has no
      tool search (Chat Completions, Mistral, Ollama, Grok, ...), nothing
      changes: requests match today's. `/mcp` says why: "It starts at 10
      MCP tools", or "MODEL has no tool search of its own; set
      "tool_search": "on" to use Dashi's."
- [ ] Switching models with `/model` applies the rule to the next turn's
      model.

### UC-3: Choose the mode

Set `"tool_search"` in `~/.dashi/settings.json` or the workspace
`.dashi/settings.json`.

Acceptance:
- [ ] `on` sends every MCP tool through tool search on every model, using
      Dashi's search where the provider has none. `off` never does.
      `auto` (and an absent key) is the default rule.
- [ ] The workspace file wins over the user file. `/mcp` names the source.
- [ ] Any other value, or a non-string, prints one warning naming the
      file; the next file or the default applies. Startup never fails
      because of this key.

## Requirements

- R-1: The CLI marks only MCP tools, through `tool.DeferLoading`. It adds
  no search logic of its own.
- R-2: `auto` turns tool search on for a model call when the MCP catalog
  has 10 or more tools and the turn's model runs its own search, as the
  library decides it (`dashi.ToolSearchModeFor`). The choice holds for a
  whole turn.
- R-3: The transcript recognizes a provider search with
  `llm.ProviderToolResult.IsToolSearch`, never by provider type or tool
  name in CLI code.
- R-4: A session that loaded tools and reopens with another mode or model
  still sends without error (the library's R-4).

## Not in scope

- A `--tool-search` flag or `DASHI_TOOL_SEARCH` variable. A settings key
  is enough until someone asks.
- Tool search for workspace, skill, or task tools. The coding agent needs
  them on most turns.
- The session's loaded set in `/mcp`. The rows show each load.
- Splitting a large server into several namespaces.

## Decisions

- **`auto` uses provider search only, from 10 MCP tools.** Provider search
  keeps the cache and needs no extra call on Anthropic and OpenAI. Dashi's
  search loses the cache once per load: in a 50k-token session that costs
  more than tens of small definitions save. Rejected: always on (costs
  more for small setups and on Dashi-search destinations); off by default
  (the user must know the feature exists); a higher count for Dashi's
  search (a second number to explain; `on` covers huge catalogs).
- **Gemini Interactions counts as provider search.** Its extra call costs
  about one context per search, and searches are rare; large catalogs
  save more. Accepted risk.
- **A tool count, not a token estimate.** A user can predict it.
  Rejected: a share of the context window, which changes with the model.
- **One key, `tool_search`, with `auto`, `on`, `off`.** The library's term.
  Rejected: `defer_mcp_tools` (a boolean has no `auto`).
- **A project file may set it.** It grants no authority and sends nothing
  outside, unlike `decide`.
- **Two small library additions:** `dashi.ToolSearchModeFor(client, model)`
  (the runner's own rule, now public) and
  `llm.ProviderToolResult.IsToolSearch()`. Rejected: copying the catalog
  check or provider types into the CLI. The count rule stays in the CLI;
  it moves into the library when a second program needs it.

## Success

A developer with 30 or more MCP tools sees fewer input tokens per call on
Anthropic and OpenAI, and the agent still finds and uses the right tool.
Nothing changes for users with fewer than 10 MCP tools or on models
without their own tool search.

## Risks and open questions

- The model may skip the search and guess a tool's arguments. The library
  runs and loads such a call; a bad argument fails as a normal tool error
  the model sees.
- None blocks the build.
