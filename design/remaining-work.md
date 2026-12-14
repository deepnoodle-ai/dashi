# Roadmap status

Implementation snapshot: 2026-09-28, `main` at `efcec37` (through PR #70).
Hooks, live delivery, and steering parts 1–3 have landed; see their
[design](hooks.md), [design](live-delivery.md), and [PRD](steering.md).
This inventory covers other
gaps against Dive and the temporary framework survey in
`tmp/research/comparison/README.md`.
The older [gap reports](gap-analysis.md) describe discovery-time code. A
delivered first slice does not imply every provider route is qualified.

Of the 24 items below, **2 are resolved** (9, 10), **7 have a first
slice with work remaining** (1, 4, 8, 11, 12, 20, 22; item 11 awaits its PR), and
**15 remain open** (2, 3, 5–7, 13–19, 21, 23, 24). Thus 22 still have some work, including
qualification and measurement as well as implementation. The separate hooks
and steering follow-ups at the end are outside this count. At this snapshot,
no roadmap-item implementation PR is open.

**Size** estimates implementation scope: S = focused change, M = package or
adapter, L = several packages or a new layer. **Difficulty** estimates design
and how unsure qualification is, independently of size. An existing reference is
not an approved design unless stated. Items are grouped for reading, not ranked.

## Model and provider behavior

### 1. Native structured output for model calls

**Status:** First slice merged in
[PR #64](https://github.com/deepnoodle-ai/dashi/pull/64). It added strict-schema
output to direct OpenAI Responses calls; turns still use
`dashi_submit_output`. Live provider acceptance is unverified. **Size:** M.
**Difficulty:** Medium. **Reference:** [structured output](structured-output.md)
describes the turn contract; [provider gaps](gaps/E-providers-cost-budgets.md)
compare Dive. **Next:** Run a dated OpenAI live probe, then qualify other
provider routes without changing the turn's recorded output fact.

**Packet:** [source research](roadmap-research/01-native-structured-output-research.md) · [PRD](roadmap-research/01-native-structured-output-prd.md).

### 2. Generation controls and provider options

**Status:** Open. `llm.Settings` covers tokens, temperature, reasoning, tool
choice, parallel tools, and citations; stop sequences, `top_p`, seed, service tier, and
typed provider options are absent. **Size:** L. **Difficulty:** High.
**Reference:** [provider gaps](gaps/E-providers-cost-budgets.md) and
[model controls](model-controls.md); a draft PRD is linked below.
**Next:** Choose portable fields versus route-specific options, then implement
and record their effective values in prepared requests.

**Packet:** [source research](roadmap-research/02-generation-controls-research.md) · [draft PRD](roadmap-research/02-generation-controls-prd.md).

### 3. Prompt-cache controls

**Status:** Built, 2026-09-29, pending review; not live-qualified. One
`llm.Settings.PromptCache` setting (`Disable`, `TTL`, `Key`); Anthropic cache
points on by default; OpenAI key and retention; a one-hour write bucket and
rate; decision 41 keeps the prefix stable. **Size:** M. **Difficulty:** High.
**Spec:** [prompt-cache.md](prompt-cache.md). **Guide:**
[prompt caching](../docs/guides/prompt-caching.md). **Next:** live
qualification, including the GPT-5.6 key check.

**Packet:** [source research](roadmap-research/03-prompt-cache-research.md) · [PRD](roadmap-research/03-prompt-cache-prd.md).

### 4. Provider dialect conformance

**Status:** First slice merged in
[PR #60](https://github.com/deepnoodle-ai/dashi/pull/60). It added a Chat
Completions wire corpus and cross-route replay checks. All-pairs replay
and other compatible dialects remain incomplete. **Size:** M.
**Difficulty:** Medium. **Reference:** [adjacent-library findings](gaps/C-adjacent-libraries.md)
and [provider content replay](provider-content-replay.md). **Next:** Extend
the corpus to other routes and real provider captures; keep fixture results
separate from live qualification.

**Packet:** [source research](roadmap-research/04-provider-dialect-research.md) · [PRD](roadmap-research/04-provider-dialect-prd.md).

### 5. Live provider qualification

**Status:** Open. Selected Anthropic, OpenAI, and Gemini routes passed dated live
checks; many provider-tool routes, Vertex, and the Gemini error probes remain
unqualified. **Size:** M. **Difficulty:** High because external services vary.
**Reference:** [live-test record](../docs/dev/live-tests.md) and
[provider-tool plan](2026-09-27-resources-and-hosted-tools.md). **Next:** Build
an exact route/model/feature matrix and run the missing paid probes when keys
are available; label fixture-only support separately.

**Packet:** [source research](roadmap-research/05-live-qualification-research.md) · [draft PRD](roadmap-research/05-live-qualification-prd.md).

## Tools and integrations

### 6. Local MCP client

**Status:** Implemented in the `mcp` module (PR pending): config loading and
merge, stdio and streamable HTTP, hash-pinned approval of project servers,
stable tool names, result mapping, `Refresh`, and `Close`. See the
[guide](../docs/guides/mcp.md). **Size:** M.
**Next:** The CLI wires `Open`, the approval prompt, and a `/mcp` status screen.
Deferred: OAuth and token store, an `OnChange` callback, legacy SSE, and a
runner marker for calls whose effect is unknown.

**Packet:** [source research](roadmap-research/06-local-mcp-research.md) · [PRD](roadmap-research/06-local-mcp-prd.md).

### 7. Authenticated provider-tool MCP

**Status:** Open. Authentication is disabled because exact request snapshots
could persist credentials.
**Size:** M. **Difficulty:** High. **Reference:** [resource and provider-tool
plan](2026-09-27-resources-and-hosted-tools.md), especially its credential
boundary. **Next:** Separate exact in-memory dispatch bytes from a redacted,
verifiable recordable snapshot before adding auth headers or OAuth flows.

**Packet:** [source research](roadmap-research/07-hosted-mcp-auth-research.md) · [draft PRD](roadmap-research/07-hosted-mcp-auth-prd.md).

### 8. Speech transport

**Status:** First slice merged in
[PR #63](https://github.com/deepnoodle-ai/dashi/pull/63). It added prepared
batch transcription and synthesis for two named OpenAI models.
Streaming, other providers, and paid live qualification remain open. **Size:** M.
**Difficulty:** Medium. **Reference:** [media and speech proposal](media-and-speech-proposal.md)
and [batch guide](../docs/guides/batch-speech.md). **Next:** Run the opt-in
live probes and qualify additional providers; streaming synthesis is
proposed in [its design](speech-synthesis-streaming.md).

**Packet:** [source research](roadmap-research/08-speech-transport-research.md) · [PRD](roadmap-research/08-speech-transport-prd.md).

**Streaming:** [recognition](speech-streaming.md) (implemented) · [synthesis](speech-synthesis-streaming.md) (proposed).

### 9. Nullable typed-tool arguments

**Status:** Resolved by [PR #57](https://github.com/deepnoodle-ai/dashi/pull/57):
pointer nullability uses draft 2020-12-compatible schema and agrees with
Go decoding. **Size:** S. **Difficulty:** Low. **Reference:**
[example-port follow-ups](gaps/F-example-ports.md).

**Packet:** [source research](roadmap-research/09-nullable-tool-args-research.md) · [PRD](roadmap-research/09-nullable-tool-args-prd.md).

### 10. Tolerance of extra tool arguments

**Status:** Resolved by [PR #66](https://github.com/deepnoodle-ai/dashi/pull/66):
typed tools ignore extra keys by default, with `WithStrictArguments` for a
closed schema. Typed decoding matches recorded last-key JSON meaning. **Size:**
S. **Difficulty:** Medium. **Reference:** [adjacent-library findings](gaps/C-adjacent-libraries.md)
and [recorded-value decision 27](decisions.md).

**Packet:** [source research](roadmap-research/10-extra-tool-args-research.md) · [PRD](roadmap-research/10-extra-tool-args-prd.md).

### 11. Tool-result size in the model's messages

**Status:** First slice implemented on branch `tools/result-bounds`; PR
pending. `Limits.ToolResultBytes` (default 64 KiB) shortens the text of each
tool result in the messages the model sees, after `AfterTool`. The record keeps the
full outcome and stores the shortened result with `ToolFact.Shortened`. **Size:** M.
**Difficulty:** High. **Reference:** [adjacent-library
findings](gaps/C-adjacent-libraries.md) and [design pitfalls](design-pitfalls.md).
**Next:** Add a marker that points at a `content.Resource`, per-tool limits, a
request-byte ceiling, and CLI display of `Shortened`; see the PRD.

**Packet:** [source research](roadmap-research/11-tool-result-projection-research.md) · [PRD](roadmap-research/11-tool-result-projection-prd.md) · [guide](../docs/guides/tools.md#large-results).

### 12. Skills

**Status:** Second slice implemented on branch `skills/filesystem`, ready for
review. The first slice ([PR #59](https://github.com/deepnoodle-ai/dashi/pull/59))
added the in-memory catalog. The second adds `skill.LoadDirs`, `DefaultDirs`,
`Set.Expand` for `/name` use, and `Bundle.Hooks` to add the catalog to the turn, with a
guide and example. **Size:** M. **Difficulty:** Medium. **Reference:**
[example-port gaps](gaps/F-example-ports.md), Dive's skill guide, and
[functional areas](functional-areas.md). **Next:** wire the CLI: load in
`main`, join `bundle.Hooks()`, and route `/name` to `Expand`. Later: reload,
namespaced commands, and `load_skill` arguments.

**Packet:** [source research](roadmap-research/12-skills-research.md) · [PRD](roadmap-research/12-skills-prd.md).

### 13. Child turns and delegation

**Status:** First slice merged in PR #77: immutable parent link
(`Start.Parent`, `TurnView.Parent`), `CurrentCall`, `Spend.Add`, and the
`delegate` package. Second slice built on branch `turns/background-subagents`
([PRD](background-subagents.md)): background is the only mode. A host-owned
`delegate.Tasks` runs the children; the tools are `task`, `task_status`, and
`task_stop`; results reach the agent as notices with one rule for adding them; and
`Recover` resumes unfinished children after a reopen. **Size:** L.
**Difficulty:** High. **Guide:**
[Delegating to subagents](../docs/guides/delegation.md). **Next:** the CLI
wiring (`/tasks`, follow-up rule, approval prompt that names the subagent,
`-p` waiting); then the third slice, messages between a parent and its tasks
([PRD](roadmap-research/13-subagent-messages-prd.md),
[spec](subagent-messages.md), decisions 42–44): each task becomes a child
session, `task_send` and `message_parent` steer or queue, and mail is
delivered once from the sender's record, in four tracks. Later: durable
external resolve, a family budget cap over a host ledger, and a child index.

**Packet:** [source research](roadmap-research/13-child-turns-research.md) · [PRD](roadmap-research/13-child-turns-prd.md) · [messages PRD](roadmap-research/13-subagent-messages-prd.md).

## Context and record health

### 14. Sessions

**Status:** Designed, 2026-09-29; not built. `session.Session` is a handle over
the unchanged engine: turn records are the only truth (turn IDs `S-n`), a new
message refuses only on a busy turn (live, possibly live when neither
`WorkerChecker` nor `Session.Exclusive` proves it stopped, waiting, or holding an
unfinished call with an unknown result whatever its worker status, until the
host resolves it or cancels the turn) and closes other stopped turns, a lost worker's turn
is taken over with `Continue{}` rather than replaced, sends are idempotent,
input is steered or queued, compaction is a
turn, and the agent moves to `Start`. Decisions 35–40. The `dashi` CLI's own
`cmd/dashi/sessionstore` store is the working prototype it replaces. **Size:** L.
**Difficulty:** High. **Reference:**
[PRD](roadmap-research/14-session-continuity-prd.md); tech spec
[sessions.md](sessions.md), [session-engine.md](session-engine.md),
[session-input.md](session-input.md). **Next:** five stacked tracks.

1. Stop meanings and ended turns (M): `TurnView.Next()`, the messages of an ended turn,
   the crash-resume reminder.
2. `Agent` on `Start` (L): tool selection, `CurrentTurn`, `TurnView.Origin`, one
   runner in the CLI.
3. Session core (L): `Session`, `S-n` IDs, `session.Index`, `WorkerChecker`,
   `Exclusive`, idempotency; a keyless `chat` example on `dashitest`.
4. Steering, the in-memory queue, and the CLI (M): dispatch on idle; port
   `examples/delegate` to `RunUntilQuiet`; port `cmd/dashi`.
5. Compaction turns (L): port `examples/compaction`; see item 15. Built on
   `feat/compaction-turns`.

Later, each with its own note: the durable queue (first), mid-turn compaction,
fork, rewind, deletion and retention, replacing a running turn
across processes, and a `session.Index` lookup by `CommandID`. When a caller
needs them: `KeepStopped`, `Withdraw`, and `FollowSession`. Child sessions
moved to item 13's third slice.

**Packet:** [source
research](roadmap-research/14-session-continuity-research.md) ·
[PRD](roadmap-research/14-session-continuity-prd.md).

### 15. Context compaction

**Status:** Compaction turns built (item 14, track 5, [decision
39](decisions.md)). `Session.Compactor` runs a compaction turn before a new
turn when the last call reached the due count (20% of the window since
[durable summarization](durable-summarization.md)); the turn records the
replacement history, which every reader honors. `compaction.Compactor`
implements `session.Compactor` and makes no model call; `Compact`, `TurnMessagesFull`, and
`Record` stay for hosts that drive the engine directly. `examples/compaction`
runs keyless on a session. **Size:** L. **Difficulty:** High. **Reference:**
[guide](../docs/guides/compaction.md),
[spec](session-input.md#compaction-turns), [history
storage](history-storage.md), and [runtime reminders](runtime-reminders.md). **Next:** the CLI wires the due-count check and
`/compact` through the session (a follow-up issue; a manual compaction needs a
session call to request one). Later: compaction inside a turn (its own note,
needed by the CLI for long turns) and compact-and-retry on overflow.

**Packet:** [source research](roadmap-research/15-context-compaction-research.md) · [draft PRD](roadmap-research/15-context-compaction-prd.md).

### 16. Turn-owned attachment references

**Status:** First slice ready for review, on two branches. Part B,
`content/mention`, turns `@file` mentions and image or PDF paths into content.
Part A adds `content.Ref`, `Runner.ContentLoader`, and `Runner.ContentLimits`:
the record holds an ID, hash, and size, and the runner verifies loaded
bytes before every model request. **Size:** M. **Difficulty:** High.
**Reference:** [decision 19](decisions.md), [history storage](history-storage.md),
and the [guide](../docs/guides/attachments.md). **Next:** Store CLI attachments
by reference; signed-URL results.

**Packet:** [source research](roadmap-research/16-attachment-references-research.md) · [draft PRD](roadmap-research/16-attachment-references-prd.md).

### 17. Incremental message building

**Status:** Open, measurement gated. `TurnMessagesFull` and `Turn.View` rebuild state
from the first step; there is no cache of built messages for long turns. **Size:** M.
**Difficulty:** Medium.
**Reference:** [adjacent-library findings](gaps/C-adjacent-libraries.md) and
[design principles](design-principles.md); a gated draft PRD is linked below.
**Next:** Measure long tool-heavy turns; add a private in-run cache only if
building messages is a material local cost.

**Packet:** [source research](roadmap-research/17-incremental-projection-research.md) · [draft PRD](roadmap-research/17-incremental-projection-prd.md).

### 18. Inspecting newer record versions

**Status:** Open. An unknown step kind prevents `Turn.View` and `TurnMessagesFull` on that Turn.
**Size:** M. **Difficulty:** High. **Reference:** [Turn record](turn.md),
[protocol gaps](gaps/D-protocols-streaming.md), and [adjacent-library
findings](gaps/C-adjacent-libraries.md); no approved design. **Next:** Separate
inspect-only reading from reading for execution; block continuation on unknown
semantics while retaining the facts.

**Packet:** [source research](roadmap-research/18-newer-record-versions-research.md) · [draft PRD](roadmap-research/18-newer-record-versions-prd.md).

## Recovery, limits, and accounting

### 19. Durable retries after proven rejection

**Status:** Open. Typed send status and retry hints exist; a proven 429
rejection stops the run. A generic 503 still leaves it unknown whether the
request was sent, even when retryable. **Size:** M. **Difficulty:** High. **Reference:**
[adjacent-library findings](gaps/C-adjacent-libraries.md), [provider gaps](gaps/E-providers-cost-budgets.md),
and [interruption design](turn-interruption.md); a draft PRD is linked below.
**Next:** Design a recorded retry wait that counts retries and rechecks budget
and hooks.
A send with an unknown result must still require the host to resolve it.

**Packet:** [source research](roadmap-research/19-durable-retries-research.md) · [draft PRD](roadmap-research/19-durable-retries-prd.md).

### 20. Connection and idle-stream timeouts

**Status:** First slice merged in
[PR #61](https://github.com/deepnoodle-ai/dashi/pull/61). It added opt-in
response-start, stream-idle, and total-call timeouts for supported HTTP
model clients. Gemini and media clients remain outside this slice. **Size:** M.
**Difficulty:** Medium.
**Reference:** [adjacent-library findings](gaps/C-adjacent-libraries.md) and
[interruption design](turn-interruption.md). **Next:** Qualify other transports
only with their own timeout and interruption semantics.

**Packet:** [source research](roadmap-research/20-stream-timeouts-research.md) · [PRD](roadmap-research/20-stream-timeouts-prd.md).

### 21. Provider tools under a cost cap

**Status:** Open. A call declaring unbounded provider tool work stops before
dispatch under `MaxCost`; reporting its finished partial cost works. **Size:** M.
**Difficulty:** High. **Reference:** [provider tool pricing](hosted-tool-pricing.md)
and [finding 11.2](gaps/F-example-ports.md). **Next:** Qualify a provider-enforced
pass bound and its full rebilling behavior before allowing that route under a
hard cap. Other routes may remain excluded.

**Packet:** [source research](roadmap-research/21-hosted-tools-cost-cap-research.md) · [draft PRD](roadmap-research/21-hosted-tools-cost-cap-prd.md).

### 22. Remaining provider price gaps

**Status:** First slice merged in
[PR #58](https://github.com/deepnoodle-ai/dashi/pull/58). It made the provider
example label partial/unknown estimates accurately. OpenAI provider-tool
image-generation image tokens remain unpriced; other models and tiers need
ongoing evidence checks. **Size:** S per route. **Difficulty:** Medium.
**Reference:** [example-port follow-ups](gaps/F-example-ports.md),
[model catalog](model-catalog.md), and [pricing contract](pricing-proposal.md).
**Next:** Add a rate only when billed units and served-model evidence are
qualified; otherwise preserve partial cost.

**Packet:** [source research](roadmap-research/22-provider-price-gaps-research.md) · [first-slice PRD](roadmap-research/22-provider-price-gaps-prd.md).

## Protocol surfaces

### 23. ACP adapter

**Status:** Open. Dashi has no ACP server or client adapter. **Size:** L.
**Difficulty:** High. **Reference:** [protocol gaps](gaps/D-protocols-streaming.md)
and [Dive ACP research](https://github.com/deepnoodle-ai/dive/blob/65c393f221f1/docs/acpresearch/README.md);
a v1-first draft PRD is linked below.
**Next:** Build on committed-step `Follow` and the local MCP client in item 6;
qualify v1 reconnect and approval behavior with a real editor client. Treat v2
as a later, separate adapter.

**Packet:** [source research](roadmap-research/23-acp-adapter-research.md) · [draft PRD](roadmap-research/23-acp-adapter-prd.md).

### 24. A2A and OpenTelemetry adapters

**Status:** Open. Dive ships optional modules; Dashi has neither. **Size:** M each.
**Difficulty:** Medium. **Reference:** [example-port gaps](gaps/F-example-ports.md),
Dive's `a2a` and `otel` modules; no approved Dashi design. **Next:** Pilot OTel
with a real host, then qualify A2A with its own host; preserve the Turn record
as the source of execution facts.

**Packet:** [source research](roadmap-research/24-a2a-otel-adapters-research.md) · [draft PRD](roadmap-research/24-a2a-otel-adapters-prd.md).

## Coding tools and approval policy

**Status:** First slice implemented in package `workspace` on branch
`tools/coding`; no roadmap item. It has eight tools, a symlink-safe path scope,
and an approval `Policy`. One `workspace.New(dir)` value owns the directory
for tools and policy. Live test: an OpenAI agent fixed a failing test in a
temporary repository. **Next:** Wire it into `cmd/dashi`; see the
[PRD](coding-tools.md) for later work (read roots, bash prefix rules, Windows
kill).

## Follow-ups from hooks and steering

Small known gaps, recorded so they are not lost. None is counted among the 24
items above; hook state has a deferred design in the linked document.

- **Hook state (hooks part 2c).** Deferred from decision 31; see
  [AfterTool hooks](hooks-after-tool.md).
- **Tool-argument deltas** carry no byte offset or call ID.
- **Messages after a paused provider tool call.** A `BeforeModel` hook's
  `AddMessages`, or a host `AddMessages` while paused, can land after an
  unfinished paused provider tool search; steers already wait
  (`pausedMidHostedCall`).
- **Urgent steer during `BeforeSend`** of a paused continuation cancels the
  call before sending, and hooks run again: wasted work only.
- **Non-text tool results** (images, cited text) stop the turn on Chat
  Completions and Gemini; send a text placeholder instead. PR #65 addressed
  error-flagged text results, not this case.
- **Flaky live test.** `TestLiveUrgentSteerCutsStream` once failed on OpenAI
  with no cut; cause unknown.
- **Steer skips in a parallel batch** omit running tools' output from the
  `MaxCost` fit estimate; the pre-send check still enforces the cap.
- **Resume without a binding.** An allowed call whose tool binding has
  disappeared fails the turn rather than being skipped.

## Follow-ups from the example review

Small developer-experience items from the 2026-09-29 review of `examples/`,
recorded so they are not lost. The larger items (the session, the chat and
string start, stop meanings, approvals, and the delegation loop) are item 14.
None is counted among the 24 items above.

- **`tool.ReadOnly()` and `tool.Idempotent()` options** (done in
  [PR #86](https://github.com/deepnoodle-ai/dashi/pull/86)). The flags decide
  resume reruns (decision 11) and subagent access, and setting them by mutation after construction is easy to forget.
- **Hooks example durability bug** (done in PR #86): its
  `BeforeFinish` hook keeps `nudged` in a closure, so a resume in another
  process nudges again. Read the turn record instead.
- **`tool.MustFunc`** (done, #87) for static tools, so a tool needs no `if err`
  block. Skip a handler without `tool.Call` and a `string` return: each is a
  second way to write a tool, to save a few characters.
- **Terminal prompt helper** (done, #88) for examples
  (`examples/internal/prompt`); the approval examples copy about 25 lines of
  stdin handling.
- **Example boilerplate** (done, #89): drop the hand-prefixed error strings.
- **Hook helpers** (done, #90): `SeedContext` seeds context once per turn,
  `TurnView.HookActed` reads "have I acted in this turn?" from the record, and
  `JoinHooks` takes any `HookSet`, so `JoinHooks(onCall, guard)` works.
- **LLM-judge tool gate** (#91): investigation resolved with
  [composition guidance](../docs/guides/approvals.md#using-a-models-advice).
  Use a separately recorded advisory judge turn and required host approval.
  The host owns call/hash linkage and any shared budget ledger. No reusable
  helper is planned without a concrete consumer and reviewed recovery,
  accounting, and authorization contracts.
- **MCP example with no setup:** a runnable variant that starts its own stdio
  server. #92
- **`Spend.String()`**, so examples stop looping over currencies. #93
- **Name collisions:** `Stop` in both `llm` and `dashi` (`dashi.Outcome`, which
  clashed with `tool.Outcome`, is now `RunResult`); check against the
  glossary. #94
- **README order:** show the `agent` example before `basic`. #95
