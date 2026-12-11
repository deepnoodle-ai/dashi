# Speech pricing

Status: built, 2026-12-11. Related: [pricing](pricing-proposal.md),
[media and speech](media-and-speech-proposal.md),
[decide spend](../docs/design/decide-spend.md).

## Problem

`speech.Transcription` carried token `Usage` and an `llm.Cost`, and
`speech.Synthesis` carried neither. Token-billed speech (Gemini Transcribe)
worked; speech billed by text length or audio duration (ElevenLabs) had no
place for its units and so no cost.

## Types

- **`speech.Usage`** measures one call: `TextRunes` (input text in Unicode
  code points, counted by Dashi), `ProviderAudioSeconds` (duration the
  provider reported), and `ProviderTokens` (reported tokens, `*llm.Usage`).
  `Synthesis.Usage` and `Transcription.Usage` are `*speech.Usage`. The names
  follow `ListenUsage` and the planned streaming `SpeakUsage`: a `Provider`
  prefix marks a value the provider reported; others are measured by Dashi.
- **`speech.Pricing`** is a price sheet: `Currency`, `UpdatedAt`,
  `Reference`, `PerTextRune`, `PerAudioHour`. A nil rate is unknown, never
  free; zero is free. `Validate`, `Clone`, and strict `UnmarshalJSON` follow
  `llm.Pricing`. The caller qualifies the sheet for the model, endpoint, and
  options, as with `llm.Pricing`; ElevenLabs picks the keyterm rate this way.
- **`Pricing.Estimate(*Usage) (llm.Cost, bool)`** returns a `list_price_estimate`
  with `Total` and `Currency`. It refuses (false) on nil usage, a nonzero
  unit the sheet does not price, or any reported tokens.

## Where and why

The types live in `speech`, not `llm`. The media proposal keeps metered usage
and pricing task-specific until a second operation proves a shared contract;
text runes and audio hours are speech units, and `media` measures video in
its own `VideoUsage`. The output is a plain `llm.Cost`, so later spend
wiring needs no speech-specific type.

## Units

- **Runes, not provider characters.** ElevenLabs' `character-cost` header
  counts plan credits (live: 17 for 39 characters on Multilingual v2), not
  billed characters, so Dashi counts runes. A provider may count some text,
  such as emoji, differently.
- **Per audio hour, not per second.** Providers quote per hour or minute;
  `$0.20 / hour` is exact in nanos, per second it is not. Seconds are read
  as their shortest decimal form, so a reported `2.8` stays exact.

## Cost breakdown and rounding

Token categories (`Input`, `Output`, cache) do not apply. They stay zero
with `BreakdownUnavailable` set; only `Total` is meaningful. `Total` is the
exact sum of every unit times its rate, rounded half to even at the nano
once per call, as Dashi rounds every final cost.

## Out of scope

- Counting speech cost in a Turn's `Spend` and `MaxCost`: decide spend's
  `SideModelCall` will carry the `llm.Cost`.
- Token-and-unit mixed sheets; token-billed speech keeps `llm.Pricing` on
  `Usage.ProviderTokens`.
- Plan credits, subscription discounts, and the streaming `SpeakUsage` (it
  can reuse `speech.Usage`, adding a Dashi-measured `AudioSeconds`).
