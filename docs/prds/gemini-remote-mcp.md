# Let Gemini call a remote MCP server

Status: Approved (author; owner reviews in the implementation PR)\
Issue: #415  Updated: 2026-12-03\
Parent: [Gemini chat on the Interactions API](gemini-interactions-chat.md)

## Problem

A developer who runs an agent on `gemini.NewInteractions` wants the model
to use tools on a public MCP server. Today Dashi's `mcp` package must run
the server's tools as local tools: the app opens the connection, lists
the tools, and executes each call itself. Claude and OpenAI models can
instead have the provider call the server (`messages.NewMCPTool`,
`responses.NewMCPTool`). Google's Interactions API offers the same
`mcp_server` tool; Dashi refuses it.

The Interactions chat PRD deferred this tool for two reasons. Both have
changed (Google docs and raw probes, read 2026-12-03):

- Google's reference and guide now show `mcp_server` on
  `gemini-3.8-flash`. Raw calls on `gemini-2.5-flash`, `gemini-3.8-flash`,
  and `gemini-4-hydrogen` ran the server's tools.
- Stateless replay of Google's own MCP steps returned 200. The 400 in
  python-genai#3313 (still open) needs a result whose
  `structured_content` holds a `$ref`; dropping that field is the
  workaround the issue thread confirms.

## Use case

```go
weather, err := gemini.NewMCPTool(gemini.MCPToolOptions{
    Name: "weather_service",
    URL:  "https://example.com/mcp",
})
runner := &dashi.Runner{Client: interactions, Tools: tool.List{weather}}
```

The model calls the server's tools; Google runs each call. The Turn
records each call and result as provider tool activity, with
`ProviderToolUse.Name` the remote tool's name and `ServerName` the
server. A later Turn replays them (no 400). `gemini.New` refuses the tool
with a message that names `NewInteractions`. A Vertex client refuses it
too: Vertex answered `mcp_server` with a 400. On a model that lacks remote
MCP, Google's error passes through unchanged.

Google runs every call; no Dashi hook sees it first. The doc comment and
`mcp.md` say so, point to `AllowedTools` for tools that change data, and
say when Dashi's `mcp` package fits better. Google bills MCP calls as
tool-use tokens, which Dashi already counts as input; no meter is added.

## Requirements

- R-1: `gemini.NewMCPTool(MCPToolOptions{Provider, Name, URL,
  AllowedTools})` returns a provider tool named `"mcp:" + Name`, with spec
  `Type` `mcp_server` and `API` `InteractionsAPI`. `Name` must be
  lowercase snake_case (Google returns 400 otherwise); `URL` must be
  HTTPS with no credentials, query, or fragment. The constructor returns
  an error for either, like the other providers' constructors.
- R-2: No authentication, as on Anthropic and OpenAI: tool definitions
  are recorded in Turn facts, so a header token would be stored.
- R-3: The wire tool is `{type:"mcp_server", name, url}`, plus
  `allowed_tools:[{mode:"auto", tools}]` when `AllowedTools` is set.
- R-4: `mcp_server_tool_call` and `mcp_server_tool_result` decode as
  provider tool activity. The display name drops Google's `server:`
  prefix; a result's `is_error` and text are read from its result object
  (`{call_tool_result_json, is_error, result, structured_content}`).
  Replay sends Google's step unchanged, except that `result.structured_content`
  is dropped from the request when it holds a `$ref`
  (python-genai#3313); `call_tool_result_json` keeps the whole result, and
  the recorded step keeps Google's bytes.
- R-5: Tool search: a deferred MCP tool sends `defer_loading` on its
  `mcp_server` entry beside Google's `tool_search` (#452). Where Google's
  tool search is off, it goes in full and is listed in
  `DeferLoadingIgnoredTools` with a warning (tool-search R-5).
- R-6: A Vertex client refuses the tool before sending.

## Not in scope

- Authentication (`headers`, `credential`): needs a way to keep secrets
  out of recorded facts. Google's server-managed `credential` ID is a
  candidate.
- `gemini.New`: generateContent has no remote MCP tool.

## Decisions

- **Interactions only, bound by `API`:** `gemini.New`'s existing API check
  refuses the tool. Rejected: a separate Interactions tool package.
- **Constructor errors for bad names:** Google's 400 arrives only at send
  time, after a Turn has started. Rejected: rewriting the name, which the
  developer chose and which appears in tool names.
- **Deferred like Anthropic's connector (#452):** first shipped in full;
  deferral then followed Google's documented `mcp_server` shape, and the
  shared replay rule already covered a server's loaded names.

## Success

A live check on the Gemini API: a streamed Turn calls a public MCP
server's tool and answers; a blocking second Turn replays the history (no
400). Logged in `docs/dev/live-tests.md`, with `tools.md`, `mcp.md`, and
the CHANGELOG updated. The `$ref` strip has a unit test only: no public
server returns that shape.
