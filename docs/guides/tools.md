# Tools

This guide shows how to give an agent tools: local Go functions, tools that
run on the provider's servers, and the outcomes a tool returns. See
[running turns](running-turns.md) for how the runner executes them.

## Try it

Set `ANTHROPIC_API_KEY` and `ANTHROPIC_MODEL`, then run
`go run ./examples/tools` or `go run ./examples/provider_tools`.

```go
weather := tool.MustFunc(
    "get_weather",
    "Get the current weather for a city.",
    func(
        ctx context.Context,
        call tool.Call,
        in WeatherInput,
    ) (tool.Outcome, error) {
        return tool.Succeeded("18°C, partly cloudy"), nil
    },
)
search, err := messages.NewWebSearchTool(messages.WebSearchToolOptions{})
// Handle err, then:
runner.Tools = tool.List{weather, search}
```

For a coding agent, [coding tools](coding-tools.md) provides file and shell
tools for one directory.

`tool.List` is a fixed `tool.Toolset`. Implement `Toolset` yourself when the
available tools change between model calls.

## Choosing tools per agent

`Runner.Tools` is every tool the process can run. Each agent picks from it by
name with `Agent.Tools`; an empty list means all of them, and
`Agent.NoTools` offers none. One runner can then serve agents with different
tools:

```go
start := dashi.Start{
    Agent: dashi.Agent{Tools: []string{"get_weather"}},
    Input: input,
}
```

The runner applies the selection before each model call, before any
`BeforeModel` hook. A name the runner does not offer is skipped, and the turn
records a `tool_not_offered` warning once per name. The selection is part of
the agent, so the turn records it and it changes the derived `auto:` version.
The turn records the names sorted and without duplicates, so the order of the
list does not matter.

## Deferred tools and tool search

An agent with dozens or hundreds of tools need not send every full
definition on every call. Mark tools deferred, one at a time with
`Definition.DeferLoading`, or a whole toolset with `tool.DeferLoading`:

```go
runner := dashi.Runner{
    Client: client,
    Tools: tool.Join(
        tool.List{lookupAccount, sendEmail}, // not deferred
        tool.DeferLoading(crmTools),         // short descriptions only
    ),
}
```

The model first sees each deferred tool by its name and short description:
the first sentence of `Description`, cut to 120 characters. It loads the
full definition through tool search when it needs the tool. A loaded tool
stays loaded for the rest of the conversation. A call with no deferred tool
sends the same request as before.

`ModelFact.ToolSearch` records who runs the search:

| Destination | `ToolSearch` |
|---|---|
| Anthropic Messages: Claude 4.5 and later on the public endpoint (the catalog marks `llm.FeatureToolSearch`) | `provider`: Anthropic's tool search |
| OpenAI Responses: GPT-5.4 and later on the public endpoint and `responses.USEndpoint`, except `gpt-5.4-nano` and `gpt-5.5-pro` (the catalog marks `llm.FeatureToolSearch`) | `provider`: OpenAI's hosted tool search |
| Meta Responses: Muse Wonder, Spark, and Ember on the public endpoint (the catalog marks `llm.FeatureToolSearch`) | `provider`: Meta's hosted tool search |
| Gemini Interactions (`gemini.NewInteractions`): Gemini 4 Carbon, Neon, Hydrogen, and Argon, Gemini 3.8 Flash, and 3.6 Flash on the Gemini API (the catalog marks `llm.FeatureToolSearch`; preview) | `provider`: Google's tool search |
| Every other destination: Chat Completions (also for those GPT models), Mistral, OpenRouter, DeepInfra, Ollama, Grok, Bedrock, Gemini `generateContent` (`gemini.New`), Vertex Interactions | `dashi`: the `dashi_search_tools` tool |

To show a provider's search, `llm.ProviderToolResult.IsToolSearch` tells it
from other provider tool activity.

On Anthropic, deferred tools go with `defer_loading`, and Dashi adds the
search tool. The variant is a client setting; the zero value is BM25
(natural-language queries):

```go
client, _ := messages.New(messages.Config{
    ToolSearchVariant: messages.ToolSearchVariantRegex,
})
```

The search shows as provider tool activity, and its result's
`LoadedTools` load the tools. Loaded definitions arrive inside the history,
so the cached prompt survives a load. A replayed search is kept only when
the call offers the search tool and every tool it loaded; otherwise it is
dropped with an `omit_provider_tool_activity` change, and its loaded tools
go in full. Agent turns always drop; a direct `llm` caller needs
`ProviderToolOmit`, or Prepare fails on a search that loaded a tool the
request does not offer. Beside a deferred MCP connector (Anthropic's or
Gemini's), a loaded tool the call does not list is taken as the
connector's, unless the history shows it is a function tool (a
loaded-tools message or a tool call names it). On Gemini a loaded server
tool is named `server:tool`, so only that server's tool (`mcp:server`)
holds it.
So a direct caller with a deferred connector that removes a loaded
function tool must add `llm.LoadedToolsMessage` naming its loaded function
tools; Prepare then fails, or the search drops with `ProviderToolOmit`.
Agent turns do this for you: in provider mode, once the Turn has loaded a
tool, each model input after the first call ends with a loaded-tools
message naming the Turn's loaded set, so a tool loaded and then hidden in
the same Turn also drops the search. A gateway
without tool search lists
`llm.FeatureToolSearch` in `messages.Config.Unsupported`. `messages.NewMCPTool` with `DeferLoading` defers the server's
tools through the connector's `default_config`. Other provider tools go in
full with a warning.

On OpenAI Responses, deferred function tools go with `defer_loading`, and
Dashi adds `{"type":"tool_search"}`; the search runs on OpenAI's side. Its
`tool_search_call` and `tool_search_output` items show as provider tool
activity, and the output's `LoadedTools` load the tools. Replay follows the
same keep-or-drop rule. OpenAI defers only a function's parameters: the
model still sees each deferred tool's name and description. Short flat
tools therefore save almost nothing; namespaces (below) hide descriptions
too. Provider tools, including `NewMCPTool`, go in full with a warning.

### Namespaces

A namespace is a named, described group of deferred tools. On OpenAI
Responses the model sees only the group's name and description until it
loads tools from it. In one live run, 30 short tools cost 977 input tokens
in full, 1,250 flat deferred, and 444 in three namespaces
(`docs/dev/live-tests.md`). Other providers ignore namespaces: Anthropic
already hides deferred tools, and Dashi search lists one line per tool.

```go
tools := tool.Join(
    tool.DeferLoading(crm),                                 // flat
    tool.DeferLoading(billing, tool.WithNamespace(
        "billing", "Invoices, payments, and refunds.")),    // one namespace
    tool.DeferLoading(mcpTools),                            // one per server
)
```

A namespace never changes a tool's name, and calls bind by name. Each MCP
server's tools form a namespace named after the configured server
([MCP](mcp.md#many-servers)); other tools join one only through
`tool.WithNamespace` or `Definition.Namespace`. `WithNamespace` replaces
any namespace, and an empty name removes it. A name may use letters,
digits, `_`, and `-`, up to 64 characters; Dashi replaces any other
character with `_` and cuts longer names. Tools that share a name form
one namespace; if their descriptions differ, the first wins and an OpenAI
call records a `namespace_merged` warning. An empty description becomes an
automatic one: `name: short description` for each tool, joined by `; `,
cut at 500 characters with `and N more.` Only deferred tools are grouped,
and a call whose tool choice is not `auto` sends none. A namespace named
like a tool gets `_tools` appended.

Keep each namespace under 10 tools, as OpenAI advises: a search without a
query loads the whole namespace (live: all 40 tools of a 40-tool server).
Split a large MCP server as [MCP](mcp.md#many-servers) shows.

Meta uses the same Responses wire, items, and replay rule. The model chooses
how many tools a search loads: in live tests, `muse-ember-1.0` loaded every
deferred tool on its first search, so Ember keeps the cache prefix but saves
few tokens per call (see `docs/dev/live-tests.md`). Meta rejects tool search
with reasoning effort `none`, so such a call sends deferred tools in full with
a `defer_loading_ignored` warning (no catalog Muse model accepts `none`; this
applies to models you describe yourself). Meta's JSON-schema limit needs no
rule: agent turns get structured output through `dashi_submit_output`, and the
Meta client refuses `llm.Input.OutputSchema`. xAI limits its tool search to
alpha users (a 403 for others), so Grok runs Dashi's search. Meta gets
deferred tools flat, without namespaces: it accepts them but names a
namespaced call `weather.get_weather` instead of OpenAI's separate
`namespace` field, which Dashi does not map yet.

On Gemini Interactions, deferred function tools go with `defer_loading`,
and `short_description` when Dashi's short description is shorter than
`Description`; Dashi adds `{"type":"tool_search"}`. The
`tool_search_call` and `tool_search_result` steps show as provider tool
activity and replay unchanged with their signatures, under the same
keep-or-drop rule. Each search is an extra model call over the whole
context, billed as input (`Usage.ToolUseInputTokens`, counted in
`InputTokens`): in a live run, a search on a 2,000-token prompt added about
4,100 input tokens, while 30 large tools cost 13,472 input tokens in full
and 812 deferred (`docs/dev/live-tests.md`). Defer large tool sets, not a
few small tools. Google documents tool search for the Gemini API only, so
Vertex Interactions runs Dashi's search. `gemini.NewMCPTool` with
`DeferLoading` defers the server's tools: the search loads them under
server-prefixed names, such as `deepwiki:ask_wiki_question`. Other provider
tools go in full with a warning, and namespaces are ignored.

`dashi_search_tools` (`dashi.SearchToolsTool`) lists every deferred
tool, loaded or not, in toolset order. It takes `query` or `names`. A query ranks deferred
tools by name, description, and argument text, ignoring common words such
as "the". It loads each hit that scores at least half the top score, at
most five, so a query with one clear match loads one tool. `names` loads
exact tools. A query with no match lists the deferred tool names so the
model can try again. Later calls send loaded tools in full after the
other tools, in load order, so the start of the list never changes. The
search is a recorded tool step with `tool_started` and `tool_finished`
updates; no hook runs for it, and its outcome's `Data` is
`{"loaded_tools":[...]}`. The name is reserved.

Each call records the deferred tools loaded before it in
`ModelFact.LoadedTools`. A call to a deferred tool that is not loaded still
runs, after argument validation, and loads it. `TurnMessages` ends with a
loaded-tools message (`llm.LoadedToolsMessage`) that holds the full set, so
the next Turn, compaction, and a move to another provider keep it with no
host code. The next request carries the last one for the adapter, which
drops it before the wire; the model never sees it. It
also appears in `Session.History` and `NextHistory`, so a saved history
keeps the set. A chat display skips messages whose content has Kind
`llm.ContentLoadedTools`.

- `Agent.Tools` selects first; a tool it leaves out is not searchable.
- A `BeforeModel` hide removes a deferred or loaded tool from the search
  and from the call.
- A call whose tool choice is not `auto` offers no search. It sends the
  tools that are not deferred, the loaded tools, and a named deferred tool,
  all in full, and drops the rest with a `deferred_tools_dropped` warning.
- A tool that cannot be deferred, such as a provider tool when Dashi runs
  the search or on a call whose tool choice is not `auto`, is sent in full with a `defer_loading_ignored` warning. A
  direct `llm` caller finds these names in
  `RequestSnapshot.DeferLoadingIgnoredTools`. A model whose tool search
  support is unknown, such as one on a custom Messages endpoint, gets every
  tool in full; add `ModelInfo` evidence to defer there.
- The cost estimate before a call leaves out the schemas of deferred tools
  that are not loaded, and their descriptions too when they are in a
  namespace. Loaded definitions count as input tokens.

A load appends the tool after `dashi_search_tools`, whose description
does not change, so the tool list up to that point stays the same. The
cached prompt after it resets once per load. The saving comes from
schemas never sent.

## Defining tools

`tool.Func` generates the tool's input schema from its argument type `T` once,
when the tool is built, and validates every call against it before your
function runs. `tool.MustFunc` is the same but panics instead of returning an
error, for a tool built once at startup, as the examples do. The rules:

- `T` must be a struct or a pointer to one, other than `time.Time`;
  `tool.Func` returns an error otherwise, including for maps and `any`.
- Each exported field is a property named by its `json` tag, or by its Go name
  without one. `json:"-"` skips a field.
- A field is required unless its `json` tag has `omitempty`. A `required`
  tag (`true` or `false`) overrides that; `omitzero` and pointer types do not.
  An omitted field decodes to its zero value.
- `description` and `enum` (comma-separated values) describe the field to the
  model. `format`, `pattern`, `minimum`, `maximum`, `minLength`, `maxLength`,
  `minItems`, and `maxItems` constrain it; a malformed number tag is ignored.
- `default` and `example` are hints to the model only: a default is never
  applied to an omitted field.
- Pointer fields accept an explicit JSON `null` and decode it as nil. A pointer
  field is still required unless its `json` tag has `omitempty` or a
  `required:"false"` tag. An omitted optional pointer also decodes as nil;
  inspect `call.Args` when the distinction between omitted and null matters.
- `nullable:"false"` can forbid null for a pointer with a concrete schema
  type. `nullable:"true"` on a non-pointer field, and `nullable:"false"` on an
  unconstrained `*any` or `*json.RawMessage`, fail when the tool is built.
  Malformed `nullable` tags and tags on flattened embedded structs fail too.
- Structs are open at every level by default: unknown properties are accepted
  by validation and ignored by ordinary Go struct decoding. Pass
  `tool.WithStrictArguments()` to `tool.Func` to reject them at the root and
  in nested structs. An embedded struct without a `json` name is flattened,
  and its fields are optional when it is embedded by pointer; with a name it
  is a regular field.
- In fields, `[]byte` is a base64 string, `time.Time` a date-time string, and
  `any` or `json.RawMessage` accept any value. A number or bool field with
  the `json` `,string` option, or a field of a type that decodes from text
  with `encoding.TextUnmarshaler`, is a string, as `encoding/json` reads it.
  A string field with `,string` is a string holding a JSON string literal,
  such as `"\"abc\""`, because `encoding/json` decodes only that. Maps need
  string keys; channels, functions, and complex numbers fail when the tool is
  built.
- A recursive type must recurse through a struct, as in
  `type Node struct{ Children []Node }`; `type Nodes []Nodes` fails when the
  tool is built.

The runner checks every call's arguments against the schema before any
`BeforeTool` hook sees it. A call that does not match is not run: it is recorded
as `not_executed` with the reason `invalid arguments`, and the model sees
`Invalid tool arguments: …` so it can retry. An executor called directly refuses
such a call the same way, with an `invalid input: …` message.

### Unknown-key migration note

`tool.Func` now accepts extra object keys by default. For example, a tool with
required `query` and optional `region` accepts
`{"query":"yes","regoin":"us"}`; `region` remains unset. A misspelled
**required** field still fails. Choose `tool.WithStrictArguments()` for a tool
whose exact argument names matter, including a side-effecting tool whose
approval display lists only declared fields:

```go
deploy := tool.MustFunc("deploy", "Deploy a version", deployFn,
    tool.WithStrictArguments())
```

Case-only aliases of declared names are rejected even in default mode:
`{"query":"yes","QUERY":"evil"}` could otherwise validate `query` as
`"yes"` but decode `"evil"` into the Go field. Duplicate object keys keep
their last value, including when a nested object repeats. The typed callback
decodes that same last-key JSON meaning, while `Call.Args` stays raw. Ordinary
surplus keys are still accepted. When the matching typed executor is bound,
case-alias checks run before `BeforeTool` hooks and after hook rewrites. A
definition advertised without its executor can still reach a held approval;
the call cannot gain an executor later in that same run. On resume, the bound
executor checks again before its callback runs. A Toolset lookup error stops
the turn before the hook sees the call.

The schema sent to a provider guides generation and Dashi validates returned
arguments locally. It does not guarantee a provider will sample only declared
keys. `Call.Args` and `BeforeTool` hooks see the effective raw JSON, including
ignored keys; if a hook rewrites it, `Call.RequestedArgs` retains the model's
original JSON. The typed callback's ordinary struct fields do not receive
unknown sibling keys, but `Call.Args`, `any`, `json.RawMessage`, and custom
decoders are not sanitized. Declare a map or write a custom tool when dynamic
keys have meaning. Existing hand-written schemas keep their own
`additionalProperties` policy.

### Read-only and idempotent tools

Pass `tool.ReadOnly()` for a tool that changes nothing, and `tool.Idempotent()`
for one where a repeat has the same effect as one call. They set
`Definition.Annotations.ReadOnly` and `Idempotent`; without them each hint is
nil, meaning unknown.

```go
search := tool.MustFunc("search_notes", "Searches the notes.", searchFn,
    tool.ReadOnly())
```

The hints change behavior. When a crash loses a call's result, a resumed turn
reruns the call only if the tool has either hint; otherwise it does not run the
call again and records that its result is unknown: the earlier run may have
taken effect. A read-only subagent gets only tools marked read-only.

## Outcomes and errors

Return `tool.Succeeded(text)` for the common case. `tool.Detached(id)` hands
work to another system whose result the host records later with `Resolve`, and
`tool.Waiting(reason)` pauses the call until the host resolves it. `Waiting("")`
and `Detached("")` are invalid; the runner stops the turn if an executor
returns them.

To report a failure, return an error: the model sees its text, and the runner
keeps it for the host. Wrap it with `tool.Fatal` to stop the turn instead.
`tool.Failed(text)` is for resolving an external or detached call, or for
attaching a `Cost` to a failure.

`Outcome.Data` is optional structured detail for the host, as raw JSON. The
turn record keeps it and `ToolView.Outcome` returns it, but the model never
sees it. Use it for facts a host reads back later, such as an ID the result
refers to, instead of parsing the result text. Data that is not valid JSON or
exceeds 64 KiB is dropped with a `WarningToolDataDropped` warning; the call
still succeeds. Data describes the result the tool returned, so the record
keeps it only while the model sees that result. When an `AfterTool` hook
replaces or withholds the result, or `Limits.ToolResultBytes` shortens it,
the outcome is recorded without Data, with the same warning. A change the
model does not see keeps it: a hook that returns the result unchanged, or one
that changes only `Output.Display`.

A failed, denied, or skipped call reaches the model as a result flagged as an
error. Anthropic and Gemini carry the flag natively. OpenAI Responses and Chat
Completions have no flag, so the result text is preceded by `Tool failed:` and
the prepared request records an `encode_tool_error` content change, not a
warning.

## Large results

A tool can return more text than the model needs. By default, Dashi limits the
text of each tool result in the messages the model sees to 64 KiB. This
includes error results. Set `Agent.Limits.ToolResultBytes` for another limit. A
negative value turns the limit off. A value below 1 KiB becomes 1 KiB, and
`Start` records a `WarningLimitAdjusted`.

When a result is over the limit, the model sees the first half and the last
half of the allowed text. A marker between them gives the original size and the
omitted size. It asks for a smaller part and does not tell the model to run the
call again. The cuts fall on rune boundaries, so the text stays valid UTF-8.
Kept text stays in the block where it was, so text and images keep their
order. The limit also counts the separators that providers add between text
blocks, and Dashi drops empty text blocks. Images and other non-text blocks
stay in place and do not count.

The turn record keeps the full result in `ToolView.Outcome`.
`ToolView.Result()` returns the result as the model sees it, and
`ToolView.Shortened()` returns the sizes and the limit, as recorded when the
call finished. Replay, `dashi.TurnMessagesFull`, and recovery read the
recorded result. They never compute it again, so a new limit applies only to
new turns. `Observer` and `Stream` events carry the full result,
so a live reader can show all of it to a person
([example](../../examples/bigresult/main.go)).

The limit applies to each result. Parallel calls add up: eight results of
64 KiB send 512 KiB. Set a lower limit when `ToolConcurrency` is high.
Shortening is not redaction. Secrets in the kept text stay in the messages the
model sees, and the full result stays in the record.

## Tool progress

A long-running tool can report a status snapshot with `tool.Report`. Each
report replaces the previous one; `Total` of zero means unknown, and `Data`
holds optional JSON for custom displays.

```go
tool.Report(ctx, tool.Progress{
	Message: fmt.Sprintf("processed %d/%d records", i, total),
	Done:    float64(i),
	Total:   float64(total),
})
```

Snapshots arrive as `Event.Progress` on `Runner.Stream` and on
`Runner.Observer`, labeled with the call's `CallID` and tool `Name`. They are
previews: never recorded, never replayed, and never shown to the model, so the
tool's `Outcome` must still carry its full result. `Report` never blocks and
does nothing when no one listens. When the consumer is slower than the tool,
snapshots merge and the latest wins. On `Stream`, the last report before
`Execute` returns arrives before the call's `tool_finished` step. `Observer`
gets progress at the lowest priority and may drop it: progress fills at most
half its preview queue, and deltas evict queued progress when the queue is
full. Nothing for a call follows its `tool_finished` step, and no progress is
delivered once the turn's context ends, such as after breaking a `Stream`
range. A snapshot may wait while the runner authorizes or commits another
call.
Report at human rates, a few times a second at most, and throttle rendering
if needed. To test a tool on its own, install a reporter with
`tool.WithReporter`. See `examples/tool_progress`, and
[live updates](live-updates.md) for serving progress to browsers.

## Provider tools

Provider packages construct tools that the provider runs inside the model
call, such as `messages.NewWebSearchTool` or `gemini.NewGoogleSearchTool`.
Each takes an options struct whose zero value works where the provider allows
it, and returns an error only when its options can be invalid. The result is a
`tool.Tool` with no executor: the runner never runs it and no hook sees
its calls. For a direct model call, pass its `Definition` in
`llm.Input.Tools`.

A provider tool is bound to one configured destination, named by the client's
`Provider()`. Anthropic and Gemini options have a `Provider` field; leave it
empty for the default destination and set it for one with a custom name. An
empty `Provider` on a Gemini tool without options, such as Google Search, also
works with a Vertex client that uses the default provider name; a client with
a custom name needs `Provider` set. The Gemini tools work on both `gemini.New`
and `gemini.NewInteractions`; on Interactions their calls and results record
as provider tool use and result, with the same meters.

The remote MCP tools (`messages.NewMCPTool`, `responses.NewMCPTool`,
`gemini.NewMCPTool`) let the provider call a public MCP server's tools. They
send no authentication. `gemini.NewMCPTool` works only on
`gemini.NewInteractions` on the Gemini API: `gemini.New` and Vertex AI refuse
it before sending. Its calls record as provider tool use with `Name` the
remote tool and `ServerName` the server; Google bills them as tool-use input
tokens. See [MCP servers](mcp.md#provider-run-servers).
