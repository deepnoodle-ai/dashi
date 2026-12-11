# Streaming speech synthesis

| Field | Value |
| --- | --- |
| Status | Proposed, 2026-12-11 |
| Roadmap | [Item 8, speech transport](remaining-work.md): "streaming" |
| Sibling | [Streaming speech recognition](speech-streaming.md) (`speech.Listener`) |

## Problem

A voice agent speaks its reply while the model is still writing it. Today
`speech.Synthesizer` takes complete text, so the first sound waits for the
whole reply and its whole synthesis. Providers now take text a few words at a
time and return audio in about 100 ms (ElevenLabs Flash and v4 Turbo,
Cartesia Sonic). The agent must also stop talking the moment the user does.

The [media and speech proposal](media-and-speech-proposal.md) plans this as
the **Stream** shape: text in, audio chunks out. `realtime` does not fit: a
live model session speaks its own words, while synthesis must speak the given
text exactly, from any model.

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
    Model       string
    Voice       string              // "" = the adapter's default voice
    Language    string              // "" = provider default; else ISO 639-1
    Speed       *float64            // nil = provider default; as batch
    Format      content.AudioFormat // zero = adapter default (Info reports it)
    WordTimings bool                // ask for word timings; refused if unsupported
}

type SpeakSession interface {
    Info() SpeakInfo                            // fixed for the session
    Send(ctx context.Context, text string) error // any fragment, in order
    Flush(ctx context.Context) error            // speak what was sent; don't wait for more
    Interrupt(ctx context.Context) error        // drop unspoken text and unread audio
    Finish(ctx context.Context) error           // no more text; speak the rest
    Receive(ctx context.Context) (SpeakEvent, error)
    Close() error
}

type SpeakInfo struct {
    Provider, Model, Voice string
    Format content.AudioFormat // the format of every audio event
    Origin content.Origin      // endpoint plus key hash, as batch
}

type SpeakEvent struct {
    Kind  SpeakEventKind // audio | word_timings | interrupted | usage | done
    Audio       []byte      // audio: raw frames in Info().Format
    WordTimings []Segment   // word_timings: one Segment per word, times on the session's audio
    Usage       *SpeakUsage // usage only
}

type SpeakUsage struct {
    TextRunes    int        // text accepted by Send, as SynthesisSummary counts it
    AudioSeconds float64    // audio delivered, from bytes and Format
    Provider     *llm.Usage // tokens the provider reported, if any
}
```

The name reuses the `SynthesisCapabilities.IncrementalText` flag.

Rules every `IncrementalSynthesizer` keeps:

- **Text passes through.** `Send` takes a fragment as the model wrote it,
  mid-word included: 1 to `MaxSpeakTextBytes` (16 KiB) of valid UTF-8. The
  adapter does no sentence splitting; the provider buffers until the text
  sounds natural. `Send` refuses other text with `ErrorInvalidRequest` and
  the session goes on.
- **Goroutines.** `Send`, `Flush` and `Finish` are called from one goroutine
  at a time. `Interrupt`, `Receive` and `Close` are safe from any goroutine,
  during `Send` included.
- **Flush** says "speak what you have now" without ending the session, as
  before a tool call. It maps to each provider's `flush: true`.
- **Audio in order.** Audio events arrive in text order, in `Info().Format`.
  Word timings, when asked for, follow the audio they describe; their
  `Start` and `End` are positions in the audio this session has delivered.
- **Interrupt.** `Interrupt` drops the text the provider has not spoken and
  the audio not yet read. `Receive` then returns one `interrupted` event, even
  when nothing was queued, and no audio for text sent before `Interrupt`
  follows it. A player clears its queue on `interrupted`. The session stays
  open: the adapter cancels the provider context and starts a new
  `context_id` on the same connection, so the next reply keeps the low
  first-audio latency. Late chunks for the old context are dropped.
- **Finish.** `Finish` says no more text comes. The session speaks the rest,
  then sends one `usage` event, then `done`. After `done`, `Receive` returns
  `io.EOF`. `Interrupt` after `Finish` but before `done` drops the rest:
  `interrupted`, `usage`, `done`.
- **Late calls never fail the caller.** After `Finish`, `Flush` and `Finish`
  are no-ops; after `done` or `Close`, so is `Interrupt`. Only `Send` errs,
  since its text will not be spoken: `ErrorInvalidRequest`, or the
  `ErrorTransport` that ended the session.
- **Bounded receiving.** The session queues at most 2 s of audio. When the
  queue is full it stops reading the socket, so a slow consumer slows the
  provider rather than growing memory. Adapters send keep-alives so an idle
  session stays open while the agent waits on the user.
- **Errors, cancellation, no reconnect, capabilities** are as `Listener`:
  `*speech.Error`; validation before dialing; a dropped socket ends the
  session; ending `ctx` closes it; `Close` is safe at any time and more than
  once. An adapter reports `SynthesisCapabilities.IncrementalText` for the
  models it streams; `Streaming` alone (audio out of complete text) stays on
  `Synthesizer`.

Rejected, as for `Listener`: a method on `Synthesizer`, a prepare step,
reusing `realtime.Session`, and an `iter.Seq2` of events.

### Audio format

`Format` is raw mono frames only: `pcm_s16le` at the provider's rates, and
μ-law at 8 kHz for telephony. The zero value takes the adapter's default
(PCM16 24 kHz), reported in `Info().Format`. A format the provider cannot
produce is refused before dialing; Dashi does not resample.

### Usage and cost

Streaming providers bill characters and their sockets report no usage, so
the session measures. `TextRunes` counts every rune `Send` accepted,
including text `Interrupt` later dropped (erring toward overstating cost).
`llm.Pricing` has no per-character rate, and a speech session is not a model
call in a Turn, so nothing reaches `Spend` or `MaxCost`; an application
prices `TextRunes` itself. See open question 2.

### Pairing with a Turn

No engine coupling: the root package does not know about speech. An example,
`examples/voice_agent`, ranges over `Runner.Stream`, sends each
`llm.DeltaText` delta's text, calls `Flush` when a `model_call_finished`
step arrives (so text before a tool call is spoken while the tool runs), and
`Finish` when the final `RunResult` arrives. With a `Listener` beside it,
`ListenEventSpeechStarted` calls `Interrupt` and steers the turn. Deltas of
the cancelled model call can still arrive before the steer takes effect, so
the example drops deltas with that `Event.ModelCallID` until the next
`model_call_started` step. Text already spoken cannot be unsaid if a model
call later fails; the example speaks an apology rather than replay.

### First adapter: `providers/elevenlabs/speech`

ElevenLabs' `multi-stream-input` socket, even for one voice, because only
it can interrupt without reconnecting. It uses the `realtime.DialFunc` seam
for fake-wire tests, as the OpenAI `Listener` does, and the existing
`coder/websocket` dependency, with no vendor SDK. A Cartesia adapter follows
to prove the interface is not ElevenLabs-shaped; its `context_id`, `flush`,
`cancel` and `chunk`/`timestamps`/`done` events map onto the rules above.

### Not in scope

Sentence splitting and endpointing; playback; compressed output (MP3,
Opus); multi-voice dialogue; resampling; OpenAI and Gemini, which stream
audio only from complete text or through a live model session.

## Acceptance

All on a fake ElevenLabs socket unless noted.

1. An `Example` sends three fragments, flushes, receives audio and word
   timings, calls `Finish`, and receives `usage` and `done`.
2. `Interrupt` mid-reply: old-context audio after `interrupted` never
   reaches `Receive`; the next reply's audio does. `Interrupt` with nothing
   queued still yields `interrupted`.
3. `Interrupt` from one goroutine while another calls `Send` (race
   detector on): no audio for pre-`Interrupt` text follows `interrupted`,
   and post-`Interrupt` audio arrives in text order.
4. With `Receive` not called, the adapter stops reading the socket once 2 s
   of audio is queued, and resumes when `Receive` drains it.
5. Refused before dialing: unknown model, unsupported `Format`, unsupported
   `WordTimings`, bad language, missing key. Bad `Send` text returns
   `ErrorInvalidRequest` and the next fragment is sent.
6. A dropped connection makes `Receive` and the next `Send` return
   `ErrorTransport`; late calls follow the rule above; `Close` twice is fine.
7. The voice-agent example speaks no delta of an interrupted model call.
8. An opt-in live probe records fixtures and reports time to first audio.
   It gates release, not merge.

## Open questions

1. **Names.** Decision needed: `IncrementalSynthesizer` passed the naming
   check; `Speaker` (taken by `Segment.Speaker`), `StreamSynthesizer` and
   `LiveSynthesizer` did not. Review noted that `Speak`, `SpeakInput` and
   `SpeakSession` add a second word for synthesis; `Synthesize` would match
   the batch side but its `SynthesizeInput` is taken. Keep `Speak…`, or pick
   other method and type names.
2. **Cost into Spend.** Decision needed: ship measure-only (recommended), or
   first add a per-character rate to `llm.Pricing` and a way for an
   application to charge speech cost against a Turn's `MaxCost`, as Decide's
   spend now counts.
3. **Latency control.** Decision needed: keep provider buffering knobs in
   each adapter's `Config` (recommended), or add a portable `SpeakInput`
   field.
4. **Flush acknowledgement.** Cartesia reports `flush_done`; ElevenLabs does
   not. Decision needed: whether players need a `flushed` event to know a
   sentence's audio is complete, or whether `WordTimings` and `done` suffice.
5. **First models.** Review needed: the ElevenLabs model list for the first
   release (Flash v2.5 and v4 Turbo), confirmed by the live probe.
