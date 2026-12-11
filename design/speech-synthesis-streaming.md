# Streaming speech synthesis

| Field | Value |
| --- | --- |
| Status | Proposed, 2026-12-11 |
| Roadmap | [Item 8, speech transport](remaining-work.md): "streaming" |
| Related | [Streaming speech recognition](speech-streaming.md) (`speech.Listener`), [speech pricing](speech-pricing.md) |

## Problem

A voice agent speaks its reply while the model is still writing it, and
stops the moment the user talks. `speech.Synthesizer` takes complete text, so
the first sound waits for the whole reply. Providers now take text a few
words at a time and return audio in about 100 ms (ElevenLabs Flash, Cartesia
Sonic). The [media and speech proposal](media-and-speech-proposal.md) calls
this the **Stream** shape. `realtime` does not fit: a live model session
speaks its own words; synthesis speaks given text exactly, from any model.

## Proposal

### `speech.IncrementalSynthesizer`

A new interface in `speech`, beside `Synthesizer`, built like `Listener`:

```go
// IncrementalSynthesizer turns a live stream of text into a live stream of audio.
type IncrementalSynthesizer interface {
    // Speak validates in before any network work, then connects.
    Speak(ctx context.Context, in SpeakInput) (SpeakSession, error)
}

type SpeakInput struct {
    Model          string
    Voice          string              // "" = the adapter's default voice
    Language       string              // "" = provider default; else ISO 639-1
    Speed          *float64            // nil = provider default; as batch
    Format         content.AudioFormat // zero = adapter default (Info reports it)
    WordTimestamps bool                // refused if unsupported
}

type SpeakSession interface {
    Info() SpeakInfo                             // fixed for the session
    Send(ctx context.Context, text string) error // any fragment, in order
    Flush(ctx context.Context) error             // speak what was sent; don't wait for more
    Interrupt(ctx context.Context) error         // drop unspoken text and unread audio
    Finish(ctx context.Context) error            // no more text; speak the rest
    Receive(ctx context.Context) (SpeakEvent, error)
    Close() error
}

type SpeakInfo struct {
    Provider, Model, Voice string
    Format content.AudioFormat // the format of every audio event
    Origin content.Origin      // endpoint plus key hash, as batch
}

type SpeakEvent struct {
    Kind           SpeakEventKind // audio | word_timestamps | interrupted | usage | done
    Audio          []byte         // audio: raw frames in Info().Format
    WordTimestamps []Segment      // word_timestamps: one Segment per word
    Usage          *Usage         // usage only
    Cost           *llm.Cost      // usage only; nil when unpriced
}
```

Adapters report `SynthesisCapabilities.IncrementalText`;
`WordTimestamps` matches batch `TimestampWord`. Rules every adapter keeps:

- **Text passes through.** `Send` takes a fragment as the model wrote it,
  mid-word included: 1 to `MaxSpeakTextBytes` (16 KiB) of valid UTF-8, with
  no sentence splitting. Other text gets `ErrorInvalidRequest`; the session
  goes on.
- **Goroutines.** `Send`, `Flush` and `Finish` are called from one goroutine
  at a time; `Interrupt`, `Receive` and `Close` from any, even during `Send`.
- **Flush** speaks what was sent without ending the session, as before a
  tool call (the provider's `flush: true`).
- **Audio in order.** Audio arrives in text order. Word timestamps follow
  the audio they describe, timed on the session's delivered audio.
- **Interrupt.** `Interrupt` drops the text the provider has not spoken and
  the audio not yet read. `Receive` then returns one `interrupted` event, even
  when nothing was queued, and no audio for earlier text follows it; a player
  clears its queue there. The session stays open, so the next reply keeps
  its low first-audio latency.
- **Finish.** No more text: the session speaks the rest, then sends `usage`,
  then `done`, then `io.EOF`. `Interrupt` before `done` drops the rest:
  `interrupted`, `usage`, `done`.
- **Late calls never fail.** After `Finish`, `Flush` and `Finish` are
  no-ops; after `done` or `Close`, so is `Interrupt`. Only `Send` errs, since
  its text will not be spoken.
- **Bounded receiving.** At most 2 s of audio is queued; when full, the
  session stops reading the socket rather than growing memory. Keep-alives
  hold an idle session open while the agent waits on the user.
- **As `Listener`:** `*speech.Error`; validation before dialing; no
  reconnect; ending `ctx` closes the session; `Close` is idempotent.

Rejected, as for `Listener`: a `Synthesizer` method, a prepare step,
`realtime.Session`, and an `iter.Seq2` of events.

### Audio format

Raw mono frames only: `pcm_s16le` at the provider's rates, and 8 kHz μ-law
for telephony. The zero value skips `Format.Validate` and takes the adapter
default (PCM16 24 kHz). Formats the provider lacks are refused before
dialing; Dashi does not resample.

### Usage and cost

The session reports `speech.Usage` from [speech pricing](speech-pricing.md)
plus one new field, `AudioSeconds`: duration Dashi measured from bytes and
`Format`, as in `ListenUsage` (`ProviderAudioSeconds` and `ProviderTokens`
stay provider-reported). Sockets report no usage, so `TextRunes` counts every rune `Send`
accepted, including text `Interrupt` dropped (erring toward overstating
cost). The adapter's `speech.Pricing` (`PerTextRune`) prices it:
`Pricing.Estimate` gives the event's `Cost`. Counting it in a Turn's `Spend`
and `MaxCost` will come through [decide spend](../docs/design/decide-spend.md),
approved, not yet built.

### Pairing with a Turn

The root package does not know about speech. `examples/voice_agent` ranges
over `Runner.Stream`: it sends each `llm.DeltaText`, calls `Flush` on each
`model_call_finished` step (so text before a tool call is spoken while the
tool runs), and `Finish` on the final `RunResult`. A `Listener`'s
`ListenEventSpeechStarted` calls `Interrupt` and steers the turn; the example
drops late deltas with the cancelled `Event.ModelCallID` until the next
`model_call_started`. Spoken text cannot be unsaid if a call later fails; the
example speaks an apology rather than replay.

### First adapter: `providers/elevenlabs/speech`

ElevenLabs has two multi-context sockets with different protocols:
text to speech (`/v1/text-to-speech/{voice_id}/multi-stream-input`, Flash
and Multilingual) and text to dialogue
(`/v1/text-to-dialogue/multi-stream-input`, the only one serving
`eleven_v4_turbo`; it registers voices per context and takes `inputs[]`).
The first adapter uses the text-to-speech socket with **Flash v2.5**, since
only a multi-context socket interrupts without reconnecting. v4 Turbo over
the dialogue socket is a later step.

Both allow at most 5 contexts per connection. Text goes to one live context.
`Interrupt` sends `close_context` for it and drops its late chunks; the next
`Send` opens a new `context_id` (never reused). A closing context holds its
slot until its `is_final` message; if four are still closing, that `Send`
waits for the oldest (bounded by `ctx`), so the limit is never hit. `Finish`
closes the live context. The adapter sets `inactivity_timeout` to its 180 s
maximum and keeps the live context alive with empty text.

It uses `coder/websocket`, no vendor SDK, and the `realtime.DialFunc` seam
for fake-wire tests. A Cartesia adapter follows to prove the interface is not
ElevenLabs-shaped; its `context_id`, `flush` and `cancel` map directly.

### Not in scope

Sentence splitting; playback; compressed output; multi-voice dialogue;
resampling; OpenAI and Gemini (no incremental text input).

## Acceptance

On a fake ElevenLabs socket unless noted:

1. An `Example` sends three fragments, flushes, receives audio and word
   timestamps, calls `Finish`, and receives `usage` (with `Cost`) and `done`.
2. `Interrupt` mid-reply, or with nothing queued, yields `interrupted`; no
   old-context audio follows it; the next reply's audio does.
3. Ten `Interrupt`s in a row, the fake slow to send `is_final`: never more
   than 5 contexts open.
4. `Interrupt` racing `Send` (race detector on): no pre-`Interrupt` audio
   follows `interrupted`; later audio arrives in text order.
5. Unread, the adapter stops reading the socket at 2 s queued, and resumes
   when drained.
6. Refused before dialing: unknown model, `eleven_v4_turbo`, unsupported
   `Format` or `WordTimestamps`, bad language, missing key.
7. A dropped connection makes `Receive` and the next `Send` return
   `ErrorTransport`.
8. The voice-agent example speaks no delta of an interrupted model call.
9. An opt-in live probe reports time to first audio; it gates release, not
   merge.

## Open questions

1. **Names.** Decision needed: `IncrementalSynthesizer` passed the naming
   check; `Speaker` (taken by `Segment.Speaker`), `StreamSynthesizer` and
   `LiveSynthesizer` did not. `Speak`, `SpeakInput` and `SpeakSession` add a
   second word for synthesis; `Synthesize` would match batch, but
   `SynthesizeInput` is taken. Keep `Speak…`, or pick other names.
2. **Latency control.** Decision needed: keep provider buffering knobs in
   each adapter's `Config` (recommended), or add a portable `SpeakInput`
   field.
3. **Flush acknowledgement.** Cartesia reports `flush_done`; ElevenLabs does
   not. Decision needed: add a `flushed` event, or let word timestamps and
   `done` suffice.
