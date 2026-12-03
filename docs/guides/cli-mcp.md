# MCP tools in the CLI

Dashi can use project MCP tools beside its repository tools. Configure servers
under `mcpServers` in `~/.dashi/settings.json`, workspace `.mcp.json`, or a
file named with repeatable `--mcp-config FILE` flags. Explicit paths resolve
from the invocation directory. Stdio children run in the selected canonical
workspace, including when you launch with `--workspace` from elsewhere.

```json
{"mcpServers":{"docs":{"command":"documentation-server","args":["serve"],
  "env":{"TOKEN":"${DOCS_TOKEN}"}}}}
```

The CLI reads configuration files once. Later definitions replace earlier
ones, except a project entry cannot replace a trusted user/explicit entry.
Explicitly naming the project file makes that selection trusted. Missing
default files are quiet. Broken files warn and leave other files usable. An unreadable or malformed
shared settings file also removes its provider preferences. In that case,
select a valid destination with `--provider`, an exact registered `--model`,
or `/model DESTINATION MODEL` before work. Help, inspection, and valid MCP
startup remain available; invalid provider definitions and unknown selectors
still fail closed.

## Startup and calls

Project servers require startup consent before any server starts. Review the
source, command/arguments or HTTP destination, stdio directory, and variable
binding names. Literal credentials and variable defaults are redacted. Choose
“Start for this Dashi run” or “Do not start”. Consent lasts for this process;
new processes ask again. The stdio child inherits the process environment.

Trusted user/explicit entries need no startup prompt. Print mode and piped
input cannot approve project startup. `--yes` approves tool calls only; it
never supplies startup consent. Startup gates new requests and continuations. Input submitted before startup
finishes asks you to resubmit it; interactive drafts remain available. Ctrl-C
during piped startup cancels discovery before input is read and closes the child.
A stalled stdio child can require the existing shutdown grace period.

Tool calls still need approval of the qualified name and exact arguments.
Startup consent, trusted configuration, and remote read-only claims grant no
call or workspace permission. Cancellation reaches the server. A lost response
never triggers an automatic tool retry.

## Inspect and stop

`/mcp` shows source selection, ignored conflicts, connection state, timeout,
and the qualified/original tool names. It remains available during work and
opens no connection. `/resources` uses the same inventory. Failed or declined
servers do not prevent work with usable servers or repository tools.

The catalog is fixed for the run. If a server advertises changed tools, finish
work and restart Dashi. Session changes retain the existing runtime. Exit,
canceled startup, and failed initialization close owned connections and stdio
children. Recovery uses the runner's ordinary recorded-definition checks.

`MCP_TIMEOUT` accepts positive milliseconds for each server's startup and tool
discovery. The default is 10 seconds. Invalid or overflowing values warn and
use that default. Diagnostics never display raw server stderr or credentials.

## Tool search

Tool search is off by default: every MCP tool's full definition goes on every
model call. Turn it on, and the model sees a server's tools by name and a short
description and loads a tool's full definition when it needs it ([tool
search](tools.md#deferred-tools-and-tool-search)). A loaded tool stays loaded
for the session. Workspace, skill, and task tools always go in full.

Turn it on for every MCP server with `tool_search` in `~/.dashi/settings.json`
or the workspace `.dashi/settings.json` (the workspace file wins). A server's
own `toolSearch` key overrides it for that server; leave the key out to
inherit:

```json
{"tool_search": true,
 "mcpServers": {
   "github": {"command": "github-mcp"},
   "notes": {"command": "notes-mcp", "toolSearch": false}}}
```

Here GitHub's tools go through tool search and the small notes server's go in
full. The server key is camelCase like other `mcpServers` keys; the setting
is snake_case like other settings. Both take `true` or `false`; any other
value warns at startup and is ignored. Models with their own tool
search (Claude, GPT-5.4 and later on Responses, Muse, Gemini Interactions) run
it; others get Dashi's `dashi_search_tools`. `/mcp` shows, per server, `Tool
search: on (set for this server)`, `on (tool_search in FILE)`, or `off
(default)`.

Each search is one row: "Loaded tool: Create issue · github", or "Searched
tools for “issue”" when it loaded none. Expand the row for the input and
the loaded names. In a live run with 30 tools, the same request cost about
half as much with tool search on (`docs/dev/live-tests.md`).

## HTTP and compatibility

Stdio and streamable HTTP are supported. HTTP URLs require a literal scheme
and authority; URL userinfo and authority substitutions are rejected before
expansion or requests. Environment references may appear in the path.

Any configured HTTP header requires HTTPS, except literal `127.0.0.0/8` or
exactly `::1` loopback addresses. `localhost` and mapped/abbreviated IPs do not
qualify. Redirects are refused without requests to their targets.

OAuth, credential helpers, and legacy SSE remain unsupported. Inventory
identifies these gaps. Use streamable HTTP with caller-supplied headers where
possible. No reconnect, refresh, server installation, or browser login is
provided by this slice.

## Try the keyless workflow

Run `go test -run Example_mcpDocumentation -v` in `cmd/dashi`. The example
uses the actual CLI wiring and a self-hosted stdio documentation server. It
checks fetched guide bytes in the next model request and closes the child.
Only model replies are scripted. It needs no provider key.
