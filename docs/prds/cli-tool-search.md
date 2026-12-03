# Use many MCP tools in the terminal without a large prompt

Status: Draft\
Issue: #418  PRD PR: in the implementation PR  Updated: 2026-12-03\
Library PRD: [`tool-search.md`](tool-search.md)

## Problem

A developer who configures MCP servers in `dashi` sends every MCP tool's
full definition on every model call. One GitHub-style server has dozens of
tools. Several servers fill the context window, cost input tokens on every
call, and make tool choice worse. The library now offers tool search: a
deferred tool is sent as a short description until the model loads it.
The CLI does not use it, so the CLI user pays the full cost.

## Context

- The library defers a toolset with `tool.DeferLoading`. Each MCP server's
  tools form one namespace. The provider runs the search where it can
  (`ModelFact.ToolSearch` is `provider`); elsewhere the model gets
  `dashi_search_tools` (`dashi`). A loaded tool stays loaded for the
  conversation. A call with no deferred tool sends the same request as
  before.
- `cmd/dashi` joins workspace, skill, MCP, and decide tools in `wire.go`.
  The MCP catalog is fixed for the run once startup finishes.
- The transcript shows no provider tool activity today. A
  `dashi_search_tools` call shows as a generic row, "Dashi search tools".
- Claude Code defers MCP tools by default once they pass a share of the
  context window, with `ENABLE_TOOL_SEARCH` to force it on or off.
  Anthropic's tool search guidance names "10+ tools" as the point where
  search pays.

## Users and job

Primary: a developer who codes with `dashi` and has one or more MCP
servers configured. They want the MCP tools available without a slower,
costlier, less accurate agent, and without any setup.

## Concepts

- **Tool search** (the library's term): the model sees deferred MCP tools
  by name and short description, and loads a full definition when it needs
  the tool. The user meets this term in settings, `/mcp`, and the
  transcript.

## Use cases

### UC-1: Many MCP tools, no setup

Configure two servers with 30 tools in total. Start `dashi`. Ask for a
task that needs one MCP tool.

Acceptance:
- [ ] With no `tool_search` setting, every MCP tool is deferred, because
      there are 10 or more. Workspace and skill tools are never deferred.
- [ ] On Anthropic (provider search), the transcript shows one row per
      search: "Loaded tools: Create issue · github" when it loaded tools,
      "Searched tools" when it loaded none. Expanding the row shows the
      search input and the loaded tool names.
- [ ] On a destination without provider search, the `dashi_search_tools`
      row reads "Searching tools for “issue”…" while it runs, and
      "Loaded tools: Create issue · github" or "Searched tools for
      “issue”" when done. Line mode shows the same text.
- [ ] The loaded MCP tool then runs under the normal call approval.
- [ ] `/mcp` shows "Tool search: on (30 MCP tools deferred) · auto" or
      the equivalent for the effective mode, with the setting's source.

### UC-2: Few MCP tools

Configure one server with 4 tools.

Acceptance:
- [ ] With no setting, no tool is deferred. Requests match today's.
      `/mcp` says tool search is off because there are fewer than 10 MCP
      tools.

### UC-3: Choose the mode

Set `"tool_search": "on"` or `"off"` in `~/.dashi/settings.json` or the
workspace `.dashi/settings.json`.

Acceptance:
- [ ] `on` defers every MCP tool at any count. `off` defers none.
      `auto` (and an absent key) is the default rule.
- [ ] The workspace file wins over the user file.
- [ ] Any other value, or a non-string, prints one warning naming the
      file and uses `auto`. Startup never fails because of this key.

## Requirements

- R-1: The CLI defers only MCP tools, through `tool.DeferLoading`. It adds
  no search logic of its own.
- R-2: In `auto`, the CLI counts the MCP tools of the run's fixed catalog.
  10 or more turns deferral on for every MCP tool.
- R-3: The transcript recognizes a provider search by a public library
  method, never by provider type or tool name in CLI code.
- R-4: A session that loaded tools and then reopens with another mode
  still sends without error (the library's R-4 covers this).

## Not in scope

- A `--tool-search` flag or `DASHI_TOOL_SEARCH` variable. A settings key
  is enough until someone asks.
- Deferring workspace, skill, or task tools. The coding agent needs them
  on most turns.
- Listing the session's loaded set in `/mcp`. The transcript rows show
  each load.
- Splitting a large server into several namespaces.

## Decisions

- **Default `auto` at 10 MCP tools.** Small setups keep today's requests
  and need no search step; large setups get the savings without setup.
  Matches Anthropic's guidance. Rejected: always defer (an extra search
  step for a 2-tool server on destinations without provider search);
  never by default (the user must know the feature exists).
- **A tool count, not a token estimate.** A user can predict it.
  Rejected: Claude Code's share of the context window, which changes with
  the model.
- **One key, `tool_search`, with `auto`, `on`, `off`.** The library's term.
  Rejected: `defer_mcp_tools` (a boolean has no `auto`).
- **A project file may set it.** It grants no authority; it only changes
  how tools are sent. Unlike `decide`, it sends nothing outside.
- **Library addition: `llm.ProviderToolResult.IsToolSearch()`.** The CLI
  needs to tell a search from other provider activity. The library already
  knows the types internally. Rejected: matching provider types in the CLI.

## Success

A developer with 30 or more MCP tools sees smaller input token counts per
call on Anthropic and OpenAI, and the agent still finds and uses the right
tool. Nothing changes for users with fewer than 10 MCP tools.

## Risks and open questions

- The model may skip the search and guess a deferred tool's arguments.
  The library runs and loads such a call (its R-2); a bad argument fails
  as a normal tool error the model sees.
- None blocks the build.
