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
  guidance names "10+ tools" as the point where search pays; most MCP
  servers have that many on their own.

## Users and job

Primary: a developer who codes with `dashi` and has MCP servers
configured. They want large MCP servers available without a slower,
costlier, less accurate agent, and want to choose which servers that
applies to. Subagents (tasks) get the same tools through the same toolset,
so the same setting and rows apply to them.

## Concepts

- **Tool search:** the model sees MCP tools by name and a short
  description, and loads a tool's full definition when it needs it.
- **Loaded tool:** an MCP tool whose full definition the model has
  received. It stays loaded for the rest of the session.

The UI uses these two terms only. "Deferred" stays a library term.

## Use cases

### UC-1: Turn tool search on for every MCP server

Set `"tool_search": true` in `~/.dashi/settings.json` or the workspace
`.dashi/settings.json`. Configure servers with 30 MCP tools. Ask for a task
that needs one MCP tool.

Acceptance:
- [ ] Every MCP tool goes through tool search. Workspace, skill, and task
      tools never do. Each server's tools stay one namespace.
- [ ] Claude, GPT-5.4+ on Responses, Muse, and Gemini Interactions run
      their own search; other models get `dashi_search_tools`. The library
      picks; the CLI only marks tools.
- [ ] One row per search, for both kinds: "Loaded tool: Create issue ·
      github" (or "Loaded tools: A, B, C and 2 more"), or "Searched tools
      for “issue”" when it loaded none. Dashi's search reads "Searching
      tools for “issue”…" while it runs. Expanding a row shows the input
      and the loaded names. Line mode shows the tool name, the query, and
      "loaded …" or "no tool loaded".
- [ ] The loaded tool runs under the normal call approval.
- [ ] Live check, logged in `docs/dev/live-tests.md`: the same prompt on
      Anthropic with tool search on and off and 30 MCP tools. Record input
      tokens per call and that the model called the right MCP tool.

### UC-2: Choose per server

Set `"toolSearch": true` or `false` on one entry under `mcpServers`.

Acceptance:
- [ ] The server's key wins over `tool_search` for that server, both ways:
      defer a big GitHub server while the rest go in full, or keep a small
      server in full while the rest are deferred. No key inherits.
- [ ] `/mcp` shows, under each server, "Tool search: on (set for this
      server)", "Tool search: on (tool_search in FILE)", or "Tool search:
      off (default)".

### UC-3: Default and bad values

Acceptance:
- [ ] With neither key set, nothing changes: requests match today's.
- [ ] The workspace settings file wins over the user file.
- [ ] A value that is not `true` or `false`, in either place, prints one
      warning naming the file (and server); the next file, the setting, or
      the default applies. Startup never fails because of these keys.

## Requirements

- R-1: The CLI marks a server's MCP tools deferred
  (`tool.Definition.DeferLoading`). It adds no search logic of its own and
  never asks which model or provider is in use.
- R-2: The transcript recognizes a provider search with
  `llm.ProviderToolResult.IsToolSearch`, never by provider type or tool
  name in CLI code.
- R-3: A session that loaded tools and reopens with another setting or
  model still sends without error (the library's R-4).

## Not in scope

- A `--tool-search` flag or `DASHI_TOOL_SEARCH` variable. Settings keys
  are enough until someone asks.
- Tool search for workspace, skill, or task tools. The coding agent needs
  them on most turns.
- The session's loaded set in `/mcp`. The rows show each load.
- Splitting a large server into several namespaces.

## Decisions

- **Off by default; the user opts in.** Requests stay as they are until the
  user turns tool search on.
- **Rejected: `auto` with a 10-tool threshold** (the first version of this
  PR). The owner's reason: most MCP servers have 10 or more tools, so
  `auto` was effectively always on. Also rejected: deciding by model in the
  CLI; the library already picks provider or Dashi search.
- **A global setting and a per-server key.** `tool_search` sets the
  default for all MCP servers; a server's `toolSearch` overrides it, so a
  user defers a large server and keeps a small one in full.
- **Booleans, spelled by their file's convention.** `tool_search` matches
  the settings file (`show_thinking`); `toolSearch` matches the
  `mcpServers` entries (`disabled`). "Tool search" is the
  library's term. Rejected: `"on"`/`"off"` strings (nothing between them).
- **Project files may set both.** They grant no authority and send
  nothing outside, unlike `decide`.
- **One small library addition:** `llm.ProviderToolResult.IsToolSearch()`.
  Rejected: copying provider block types into the CLI.

## Success

A developer who turns tool search on for large servers sees fewer input
tokens per call, and the agent still finds and uses the right tool. Users
who set nothing see no change.

## Risks and open questions

- The model may skip the search and guess a tool's arguments. The library
  runs and loads such a call; a bad argument fails as a normal tool error
  the model sees.
- None blocks the build.
