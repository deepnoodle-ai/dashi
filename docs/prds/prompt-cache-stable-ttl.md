# A longer cache lifetime for the tools and system prompt

Status: Draft\
PRD PR: #449 · Implementation PR: #451 · Issue: #397 · Updated: 2026-12-03\
Spec: [`design/prompt-cache.md`](../../design/prompt-cache.md#anthropic-messages)

## Problem

`llm.PromptCache.TTL` sets one lifetime for every cache point Dashi places
on Anthropic. A host has two poor choices:

- **1 hour everywhere.** The moving end of the conversation changes on every
  call, so each call writes its new tokens at 2x input instead of 1.25x.
- **The default 5 minutes.** Any pause longer than 5 minutes loses the whole
  cache, so the next call writes the tools and system prompt again.

The tools and system prompt are the same for every conversation of one
agent, not only within one conversation. A routine that starts a fresh run
every 20 minutes with 30,000 tokens of tools and instructions writes those
tokens at 1.25x on every run. So does each user of a chat agent who starts a
conversation after the last one went quiet. With one shared 1-hour entry,
every run and every new conversation reads them at 0.1x. On Dive a host
gets that; on Dashi it pays more.

**Users.** Primary: a Go developer whose agents start many runs or
conversations with a large, fixed set of tools and instructions, such as
scheduled routines or a chat agent with many users. Secondary: a host that
bills turns and must see what a call may cost.

**Not reached:** keeping the history of one long chat that pauses. Such a
host sets `TTL: time.Hour`, which is the only placement that keeps the
history across a pause. Dive's history anchors do not; live probes showed
they make a paused chat cost more (see Not in scope).

## Context

Anthropic docs, read 2026-12-03
([prompt caching](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)):

- One request can mix `"ttl": "1h"` and 5-minute cache points. A 1-hour point
  must come before every 5-minute point.
- Writes cost 1.25x input for 5 minutes and 2x for 1 hour; reads cost 0.1x
  (0.05x on Opus 5.5). Each request pays reads up to its last hit, 1-hour
  writes up to its last 1-hour point, and 5-minute writes for the rest.
- The 1-hour lifetime needs no beta header. The issue's `extended-cache-ttl`
  beta is no longer required.

Dashi places two points on Anthropic ([spec](../../design/prompt-cache.md)):
a **fixed point** on the system prompt (or the last tool that is not deferred,
when there is no system prompt), and the **automatic point**, which moves
with the end of the conversation. The fixed point comes first, so it can take
the longer lifetime.

## Concepts

- **Stable part:** the tools and system prompt, which stay the same for every
  call of an agent. The fixed point covers it. It is the one term for this:
  the glossary (`design/ubiquitous-language.md`) gains it, and the issue's
  "stable prefix" and the spec's "tools-and-system prefix" become it.
- **Requirement:** the stable part pays only when the host sends the same
  bytes each time. A per-user or per-day line in the system prompt, or a tool
  set that changes, makes a new entry each time. Such text goes in reminders
  or messages; see "Keeping the prefix stable" in
  [`design/prompt-cache.md`](../../design/prompt-cache.md#keeping-the-prefix-stable).
- **StableTTL:** the shortest lifetime wanted for the stable part. On
  Anthropic it never covers history; history anchors (#448) need their own
  decision. OpenAI Responses has one retention per request, so there the
  longer lifetime covers history too. That is acceptable: OpenAI's guide
  (read 2026-12-03) lists "No additional cache-write charge" for the models
  that offer 24h, and Dashi sends 24h only to them.

## API

```go
type PromptCache struct {
	Disable bool
	// TTL is the shortest lifetime wanted for unused entries: those at the
	// changing end of the conversation, and the stable part when StableTTL
	// is zero.
	TTL time.Duration
	// StableTTL is the shortest lifetime wanted for the stable part of the
	// request: the tools and system prompt, which stay the same between
	// calls. Zero uses TTL, and a value at or below TTL changes nothing.
	StableTTL time.Duration
	Key string
}
```

JSON key: `stable_ttl`, a duration string like `ttl`. Adjustments name it
`prompt_cache.stable_ttl`. `PromptCache.StableLifetime()` returns the longer
of the two, which providers send for the stable part.

## Behavior

| Route | Stable part | End of conversation |
|---|---|---|
| Anthropic Messages | lifetime for the longer of `StableTTL` and `TTL` | lifetime for `TTL` (5m when zero) |
| OpenAI Responses (one retention per request) | the longer of the two | same |
| Gemini, Chat Completions, others | omitted with a warning, like `TTL` | |

- **Fitting** treats `StableTTL` as it treats `TTL`: above the longest
  lifetime offered it is clamped with a warning; where no lifetime can be
  requested it is omitted with a warning; under `CapabilityStrict` both are
  errors. A nonzero `StableTTL` requests `FeaturePromptCache`.
- **A nonzero `StableTTL` is an explicit request**, as a nonzero `TTL` is: it
  turns Anthropic caching on even where the catalog does not turn it on by
  default. With `TTL` zero, the end of the conversation gets the provider's
  default lifetime and `Effective` keeps `TTL` zero.
- **Validation:** a negative `StableTTL`, or `StableTTL` with `Disable`, is
  rejected, as for `TTL`.
- **No stable part:** a request with no system prompt and no tool that can
  carry a point sends no fixed point. `StableTTL` then has nothing to keep;
  `Effective` keeps it as asked, with no warning, since a warning on every
  such call would be noise.
- **Cost bound:** when only `StableTTL` may be 1 hour, a `MaxCost` turn
  reserves the 1-hour write rate for an estimate of the stable part and the
  usual rate for the rest. `llm/risk.go` estimates it from the system prompt
  and the tools' JSON, plus about 1,000 tokens for what the provider adds
  (such as a tool search tool). Like `WorstCaseCost`'s input side, it is an
  estimate. A price sheet without `CacheWrite1h` cannot bound the call, as
  for `TTL`.

## Spec changes

The implementation PR (#451) updates `design/prompt-cache.md`, which this PRD
supersedes where they differ: "Anthropic Messages" (both points shared one
lifetime; now each point has its own) and "Usage, pricing, and budgets" (the
bound priced all input at the 1-hour rate; now only the stable part when only
`StableTTL` is 1 hour).

## Use cases and acceptance

**UC-1: Keep the stable part across pauses.** The developer sets
`PromptCache{StableTTL: time.Hour}`.

- [ ] Anthropic requests carry `"ttl":"1h"` on the fixed point and no `ttl` on
  the automatic point.
- [ ] A live call with a long system prompt reports the system prompt in
  `CacheCreation1hInputTokens` and the messages as 5-minute writes; a second
  call reads it.
- [ ] Without a system prompt, the 1-hour point goes on the last tool that is
  not deferred, as tool search requires.
- [ ] `Effective.PromptCache.StableTTL` records the lifetime met; a 2h value
  is clamped to 1h with a `prompt_cache.stable_ttl` warning, and strict
  refuses it.
- [ ] `WorstCaseCost` prices only the stable part at `CacheWrite1h`.
- [ ] The guide says the stable part must be the same bytes each time, and
  where per-user text goes instead.

**UC-2: Nothing changes for others.** A request without `StableTTL` produces
the same bytes and records as before.

**UC-3: Other routes.** OpenAI Responses sends `24h` retention when either
lifetime needs it on the models that offer it. Chat Completions and Gemini
omit `StableTTL` with a `setting_omitted` warning on
`prompt_cache.stable_ttl`, and strict refuses it.

## Not in scope

- **History anchors** (#448). Dive puts 1-hour points inside long
  histories. Live probes on 2026-12-03 measured them: a 1-hour point inside
  a prefix that a 5-minute entry covers writes nothing, so it misses after a
  pause and the rewrite costs 2x. Rejected; see the spec's Alternatives.
- **The `dashi` CLI default.** The CLI could set `StableTTL: time.Hour` for
  its large system prompt and toolset. Other work is changing the CLI now; a
  follow-up can decide.
- Per-message lifetimes, or more than two lifetimes in one request.
