# Model calls

This guide shows how to prepare, send, and stream one model call without an
agent or session.

## Try it

Requires Go 1.27. Set `OPENAI_API_KEY` (and optionally `OPENAI_MODEL`), then
run:

```sh
go run ./examples/basic
```

The [example](../../examples/basic/main.go) uses the Responses client:

```go
client, err := responses.New(responses.Config{})
// Handle err, then:
request, err := client.Prepare(ctx, llm.Input{
    Model:  model,
    Stream: true,
    Messages: []llm.Message{
        llm.UserMessage(llm.Text("Say hello in one sentence.")),
    },
})
// Handle err and record request.Snapshot() if needed, then:
var result llm.Result
for event, err := range llm.Stream(ctx, client, llm.Call{Request: request}) {
    if event.Delta != nil { /* show provisional progress */ }
    if event.Result != nil { result = *event.Result }
    if err != nil { log.Fatal(err) }
}
// Inspect result.Stop before acting on tool calls; pass result.Warnings on.
```

Running the example makes a paid request.

For independent public reasoning-summary requests, see
[reasoning summaries](reasoning-summaries.md).

## Native structured output on OpenAI and Gemini

For a direct call that needs one JSON object, set `llm.Input.OutputSchema`.
The OpenAI Responses and Chat Completions clients send OpenAI's strict JSON
Schema format; both Gemini clients send Google's JSON Schema response format.
Each checks the finished reply locally. `Result.Output` contains the
validated JSON object; `Result.Message` and `Result.Raw` still describe the
provider response.

Google constrains decoding to a subset of JSON Schema and ignores the rest
(such as `minLength` or `pattern`), so a reply can still fail Dashi's check
with a protocol error. Gemini also accepts tools beside a schema, which Google calls a
preview: a reply that calls a tool has no `Output` yet, and the schema
shapes the answer that follows the tool results. In live checks Gemini 4
answered after tool results, while `gemini-3.8-flash` and
`gemini-3.1-flash-lite` on Interactions called the tool again every time;
with those models, make the last call without tools.

```go
schema := json.RawMessage(`{
    "type": "object",
    "properties": {"label": {"type": "string"}},
    "required": ["label"],
    "additionalProperties": false
}`)
result, err := llm.Generate(ctx, client, llm.Input{
    Model:        model,
    Messages:     []llm.Message{llm.UserMessage(llm.Text("Classify this item"))},
    OutputSchema: schema,
}, nil)
if err != nil {
    return err // result may still contain usage or response evidence
}
if result.Stop.Kind != llm.StopFinished {
    return fmt.Errorf("model stopped: %s", result.Stop.Kind)
}
var value struct {
    Label string `json:"label"`
}
if err := json.Unmarshal(result.Output, &value); err != nil {
    return err
}
```

On the OpenAI clients, preparation rejects schemas that OpenAI's strict
format cannot express. Each
object must name all its properties in `required` and set
`additionalProperties:false`; nested types may pair one type with `null`.
The subset allows `type`, `properties`, `required`, `additionalProperties`,
`items`, `enum`, and `description`, with at most five nesting levels, 100
properties, 250 enum values, and 32 KiB of schema. The validated reply is
limited to 256 KiB. `MustOutputSchema[T]` was designed for agent turns and can
emit optional fields that this route rejects; use a strict-compatible schema
here.
An empty `OutputSchema` keeps ordinary model-call behavior.

The OpenAI clients do not combine a schema with current-call tools; the Gemini
clients do. Neither applies to an agent turn, which uses its own output
contract. For other providers, native output is not yet qualified and
`Prepare` rejects the request. A custom Responses or Chat Completions endpoint, including the
OpenRouter, Mistral, and DeepInfra clients, requires matching
`Config.Models` evidence that explicitly supports structured output. Unknown
model support on the public OpenAI endpoint follows the capability policy;
check `RequestSnapshot.Unverified` when that matters. Refusals and output
limits retain their stop reason and leave `Output` empty. Failed local
validation returns an error plus the partial result and usage, when reported.

## Validation and model evidence

Requests work by default. With no `llm.ModelInfo` for a model, preparation
sends the request and records the features whose support is unknown in
`RequestSnapshot.Unverified`. When a value exceeds a known limit, such as an
effort level the API lacks, a temperature above its range, or `MaxTokens` above
the model's output limit, preparation sends the nearest accepted value instead.
An effort is never lowered to `none`, and `extra-high`, `extra_high`, and
`extra high` are treated as `xhigh` when fitting. An unset `MaxTokens` becomes
the model's documented output limit, or `llm.DefaultMaxTokens` (32,768) when
that is unknown, for every provider; this default is recorded as an
`Adjustment` but is not a warning. An agent turn uses less when a
[cost cap](budgets.md) or [active compaction](compaction.md) reserves the
allowance in advance.
Each such change is a typed `Adjustment` and appears as an `llm.Warning` on the
`Request`, its snapshot, and the `Result`, so an application can pass warnings
on in its own responses. Requests fail only where no safe substitute exists,
such as image input to a model known to lack vision; the error names the fix.

Set `Config.CapabilityPolicy` to `llm.CapabilityStrict` to reject unknown
support and out-of-range values instead. Dated `llm.ModelInfo` entries in
`Config.Models` supply known limits; each entry's `ModelEvidence` must match the
exact model, API, and endpoint and identify its source, owner, date, and method.
Local fixtures do not imply live qualification. See
[decision 4](../../design/decisions.md) for the rationale.

## Model catalog

The `catalog` package documents known models at public endpoints: context
window, output limit, reasoning efforts, temperature support, and a dated
list-price sheet. Clients for Anthropic, OpenAI (Responses and Chat
Completions), the Gemini API (both clients), xAI, Meta, and Mistral use it when
`Config.Models` has no entry for the model, so known limits are fitted with
warnings without setup. Its evidence uses the `documentation` method; an entry
in `Config.Models` replaces it. Custom endpoints, Vertex, Ollama, OpenRouter,
and DeepInfra get no catalog facts by default; bind an entry to your endpoint
with `catalog.Find` and `Entry.Bind` to adopt one. See the
[catalog design](../../design/model-catalog.md).

`llm.Input.Model` is always required; the llm layer never picks a model.
`catalog.Default(provider)` names a provider's general-purpose model, which a
`dashi.Runner` uses when a turn's agent names none, and
`catalog.Small(provider)` names an inexpensive one for examples and tests
(false where the catalog names none).

### U.S. endpoints and regional prices

Some providers charge more at endpoints that keep processing in one region. To
use OpenAI's or xAI's U.S. endpoint, set only `Endpoint`:

```go
openai, err := responses.New(responses.Config{Endpoint: responses.USEndpoint})
xai, err := grok.New(grok.Config{Endpoint: grok.USEndpoint})
```

The catalog applies there with the regional price, so Spend, budgets, and
`catalog.Cost` include the surcharge. A model the provider does not list in the
U.S. has no catalog facts there. OpenAI's endpoint needs a key whose project has
data residency on.

On Vertex AI, set `Location: "us"` and price the call with the same location:

```go
entry, _ := catalog.Find("google", "gemini-helium")
if pricing, ok := entry.PricingIn("us"); ok { // "global" gives the default price
	cost, ok := pricing.Estimate(result.Usage)
}
```

`PricingIn` covers OpenAI, xAI, Mistral, and Gemini on Vertex AI. It reports
false when the catalog has no regional price for the model. `Entry.Bind` adds
the same surcharge at a regional endpoint, but keeps the default price when the
catalog has no regional one. Use `Bind` for Mistral's `api.eu.mistral.ai` and
`api.us.mistral.ai`, and supply the result in `Config.Models`.

## Gemini on the Interactions API

`gemini.NewInteractions` is a second Gemini client, on Google's Interactions
API (`client.API()` is `google.interactions`). Choose it for features Google
ships only there; `gemini.New` (generateContent) serves everything else and
stays the CLI default. Switching is one change:

```go
client, err := gemini.NewInteractions(gemini.InteractionsConfig{}) // was gemini.New(gemini.Config{})
```

Every request is stateless: `store:false` with the whole history, each model
step sent back as Google returned it. Interactions has no temperature or
reasoning token budget, so temperature is omitted and a budget becomes a
thinking level, each recorded as an adjustment. The default endpoint is the beta (`/v1beta`)
route, which Google's tool search needs
([deferred tools](tools.md#deferred-tools-and-tool-search)); set `Endpoint`
for `/v1`.

On Vertex AI, set `Vertex: true` with `Project` (or `GOOGLE_CLOUD_PROJECT`).
The client sends an Application Default Credentials token, as `gemini.New`
does, and takes no API key. On both clients an empty `CredentialScope`, the
principal private replay is bound to, defaults to `project:<Project>`. Vertex runs Interactions only in the `global`,
`us`, and `eu` locations. A `us-*` or `europe-*` region, from `Location` or
`GOOGLE_CLOUD_LOCATION`, goes to `us` or `eu`, and each request records a
`location` adjustment with a warning; any other location fails
`NewInteractions`. The catalog has no Vertex facts, so without `Models` there
is no default model and Spend shows no cost, as with `gemini.New` on Vertex.
History from the API-key route is foreign on Vertex, and the reverse, so its
reasoning needs `ReasoningOmit` there, as with any other provider.

The Vertex path passes live tests in `global`, `us-central1`, and
`europe-west4`. To rerun them with Application Default Credentials, run this in
`providers/google/gemini`:
`DASHI_LIVE_VERTEX_TEST=1 GOOGLE_CLOUD_PROJECT=<project> go test -tags live
-run TestLiveInteractionsVertex .`

## Clients and keys

Each provider's `New` reads its key from the environment when `Config.APIKey`
is empty. Construction and `Prepare` work without a key, so tests, dry runs,
and cost estimates need none. `Send` then fails before dispatch with an
authentication `llm.Error` matching `llm.ErrNoAPIKey`, naming the variable to
set. A custom endpoint or `Config.Client` skips the check, since a proxy or
transport may supply credentials; Ollama and Gemini on Vertex need no key.

Constructors return concrete types. To choose a provider at runtime, assign
the result to an `llm.Client` variable and return it only when `err` is nil,
so a failed constructor's nil pointer never becomes a non-nil interface:

```go
var client llm.Client
var err error
switch name {
case "anthropic":
	client, err = messages.New(messages.Config{})
case "openai":
	client, err = responses.New(responses.Config{})
default:
	return nil, fmt.Errorf("unknown provider %q", name)
}
if err != nil {
	return nil, err
}
return client, nil
```

[`examples/providers`](../../examples/providers/main.go) covers every
provider this way.

## Prepare, Request, and RequestSnapshot

`Prepare` validates and encodes without network access. Its immutable `Request`
and recordable `RequestSnapshot` preserve the original input, effective
settings, typed adjustments and their warnings, content changes, model
evidence, and one exact body. Preparation does not prove the request was sent
or received.
The snapshot always records the resolved `capability_policy`, `adjust` or
`strict`.

## Images, documents, and citations

`llm.Image(source)` and `llm.Document(source, title)` build message content
from a `content.Source`: a URL the provider fetches, a provider file ID, or
inline bytes. Inline bytes may omit `MIMEType`; preparation detects it from a
document title's extension (`.pdf`, `.txt`, `.md`, `.csv`, and similar) and
then the bytes, and records a `detect_mime_type` content change. Bytes it
cannot identify are sent as `application/octet-stream` with a
`mime_type_unknown` warning. Anthropic receives text documents as text and
PDFs as base64, and rejects other document and image types at preparation.
Image and video generation detect the MIME type of inline inputs the same way.

Set `Settings.Citations` to have the model cite passages of the request's
documents. Citations arrive on the reply's text blocks, which a cited reply
splits one per passage; `Citation.Location` gives the page or character range.
Anthropic supports citations, and the catalog records that for its models, so
strict preparation accepts them; other APIs omit the setting with a warning
when the request carries a document. See the [documents
example](../../examples/documents/main.go) and
[document citations](../../design/document-citations.md).

## Task budgets

`MaxTokens` caps each response, but the model cannot see it, so a long
reasoning pass can use the whole cap and leave no answer. Set
`Settings.TaskBudget` to give the model a budget it can see for a whole Turn:
it counts down as the model reasons, calls tools, reads tool results, and
writes, and the model paces itself to finish within it.

```go
agent.Settings.Reasoning = &llm.ReasoningSettings{Effort: "medium"}
agent.Settings.TaskBudget = &llm.TaskBudget{Total: 40_000}
```

- **One budget per Turn.** Every ordinary model call of the Turn sends the
  same `Total`, and Anthropic counts the spend from the history. Summary calls
  send none. After active compaction replaces messages of the Turn, the runner
  also sends `Remaining`: your `Remaining` (or `Total`) less the replaced
  messages' tokens, computed from the recorded Turn. A BeforeModel hook that
  lowers `Total` below that `Remaining` has `Remaining` lowered to its
  `Total`, with a `task_budget_adjusted` warning.
- **Tool results and earlier turns count.** A Turn that reads 36,000 tokens of
  tool output under a 40,000-token budget has little left for its answer, and
  earlier turns' history in the context counts too. Size the budget from
  measured turns: `RunResult.Spend` reports what similar turns used.
- **Advisory.** The model can overrun it; `MaxTokens` stays the hard limit on
  each response. It is not `dashi.Budget`, which the runner enforces as a cap
  on a Turn's tokens and cost (see [Turn budgets](budgets.md)); set both when
  you want the model to pace itself and a cap behind it.
- **Models.** Claude Opus 4.7 and later, Sonnet 5.5, Haiku 5.5, Fable 5 and
  5.1, and Mythos 5 and 5.1, as the catalog records. Other models and APIs,
  Ollama included, omit the setting with a warning, and a `Total` below
  Anthropic's minimum of 20,000 is raised to it with a warning (a set
  `Remaining` rises by the same amount); both are errors under
  `CapabilityStrict`. The beta header is sent for you. See
  [task budgets](../../design/task-budget.md).

## Send, Stream, and Generate

`Send` takes an `llm.Call`: the prepared `Request`, an optional `Sink`, and an
`Identity` that a recording caller such as a Dashi turn sets and a direct call
leaves zero. `Input.Stream` selects streaming; a sink observes deltas without
changing the request. A nil sink still collects a streaming result. Each `Send`
is one model call: Dashi's HTTP clients resend a transient failure before any
delta reaches the sink (`Config.Retries`); the caller handles recording,
spending checks, and any retry after that.

`llm.Stream` sends that request when ranged, yields deltas with backpressure,
then yields one final result. Breaking the range cancels the request. The
sequence is single-use; ranging it again returns `llm.ErrStreamConsumed`.
`Send` remains available when one collected result is simpler.

For response-start, stream-idle, and total HTTP bounds, and for resends, see
[model HTTP timeouts and retries](model-http-timeouts.md).

`llm.Generate` combines preparation and sending for simple use.

## Custom endpoints and ModelRef

Custom endpoints require `Config.Provider`, the application's stable name for
the destination. That identity and the model form `llm.ModelRef`.

## Replay

Private replay also requires matching API, endpoint, and credential scope;
changing credentials conservatively invalidates old private artifacts.
Recognized portable history can be re-encoded for another model with each
replay strip recorded. Message source remains intact and file IDs require
origin. On a direct call, `Input.ContentPolicy` is strict by default: set
`UnreplayableReasoning` or `ForeignProviderToolActivity` to permit recorded
omission of reasoning or completed provider tool work the destination cannot
replay, and `UnreplayableCitations` to send cited text from another
destination without its citations. A Turn sets all three, so a conversation
can switch provider or model between calls; a `BeforeModel` hook can tighten the policy. Each omission is
recorded in the model call's `ContentChanges`. Other unsupported content
losses, including unknown opaque content, are rejected.
See [content replay](../../design/provider-content-replay.md) for supported
conversions and stored-record changes.

Anthropic binds each signed thinking block to the system prompt, tools, and
earlier messages before it. When compaction or a new tool changes them, its
prefix check fails the request with a 400, and every later call with it.
Messages requests to the Claude API that send thinking therefore set
`thinking.block_binding.prefix_mismatch_behavior` to `drop_block`, with its
beta header: the API drops the stale thinking and answers, at the cost of
that reasoning and a prompt cache miss from the first dropped block. Set
`messages.Config.PrefixMismatchBehavior` to `PrefixMismatchBehaviorError` to
get the 400 instead, or `PrefixMismatchBehaviorModelDefault` to send nothing.
A custom endpoint, which may reject the beta, gets the setting only when
`PrefixMismatchBehavior` names one. Claude 5 models think with no thinking
parameter (`ModelInfo` `ReasoningByDefault`), so a request to one without
`Reasoning` sends `{"type": "adaptive"}`, which they do anyway, to carry the
setting. Each response lists the blocks the API dropped, and the result
reports them as a `messages.WarningThinkingDropped` warning naming each
block's place in the sent body and the reason; a Turn records it in the
`model_call_finished` step's `Result.Warnings`. Dropping on every call means
code keeps changing the system prompt or tools: fix that rather than lose the
reasoning and cache each time.

## Tool ID remapping

Preparation deterministically remaps unsupported tool IDs and their paired
results, recording both original and outgoing IDs in `ContentChanges`. Saved
history and execution IDs remain unchanged; unsafe private replay edits fail.

## Tools, outcomes, and errors

Tool definitions use raw JSON Schema. `tool.Func` generates and validates a
schema before executing the callback; see [tools](tools.md) for its rules. A
tool's Go error is a failure the model sees; wrap it with `tool.Fatal` to stop
the turn instead. Only a panic or a lost result makes a call's result unknown.
Deltas are provisional: inspect the final result and stop kind before acting on
tool calls.

## Usage and cost

Missing usage is nil. `Result.Cost` holds a provider-reported amount when
available; display its `Source` and check `Partial()` before presenting its
`Total` as a complete charge; `Cost.String` does both. List-price estimates
require an explicitly qualified `llm.Pricing` sheet and sufficient usage.
`catalog.Cost(client, result)` returns the reported cost, or else an estimate
from a built-in catalog sheet only when it provably applies: the client's
`ModelInfo` for the requested model is the unmodified `catalog.Lookup` entry,
the provider served that model (`Entry.Serves`), and `Result.ServiceTier` is
a tier the catalog prices. Otherwise its error says why there is no cost. The
[provider example](../../examples/providers/main.go) prints either. With a
custom transport, proxy, or other destination, `llm.Client` does not prove
where the request actually ran; qualify that routing and its price
independently before using a catalog sheet.
Provider tool work is counted in `Usage.Requests` by meter
key, such as `llm.MeterWebSearch`, and priced by `Pricing.Requests`. When the
sheet lacks a rate for a key, `Estimate` still prices the rest and lists those
counts in `Cost.UnpricedRequests`; `Cost.Partial` reports that `Total` is then
a lower bound. Prices and costs are exact `money.Amount` values: rates per
million tokens and charges in nano-units, never binary floats.

## Further reading

See [foundation](../../design/foundation.md) for decisions, provenance, and
limits, and [terminology](../../design/terminology-proposal.md) for API and
record changes.
