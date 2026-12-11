# Streaming speech synthesis

| Field | Value |
| --- | --- |
| Status | Proposed, 2026-12-11 |
| Roadmap | [Item 8, speech transport](remaining-work.md): "streaming" |
| Sibling | [Streaming speech recognition](speech-streaming.md) (`speech.Listener`) |

## Problem

A voice agent speaks its reply while the model is still writing it. Today
`speech.Synthesizer` takes complete text, so the first sound waits for the
whole reply, then for the whole synthesis. Providers now take text a few
words at a time and return audio in about 100 ms (ElevenLabs Flash and v4
Turbo, Cartesia Sonic). The agent also needs to stop talking the moment the
user does, and drop audio it has not played.

The [media and speech proposal](media-and-speech-proposal.md) plans this as
the **Stream** shape: text in, audio chunks out. `realtime` does not fit. A
live model session speaks words it generates itself, with tools and history.
Synthesis must speak the given text exactly, from any model, with none of
that.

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

The name reuses `SynthesisCapabilities.IncrementalText`, the flag adapters
already report. `Speaker` would pair with `Listener` but is taken:
`Segment.Speaker` means the person talking.

Rules every `IncrementalSynthesizer` keeps:

- **Text passes through.** `Send` takes a fragment as the model wrote it,
  mid-word included: 1 to `MaxSpeakTextBytes` (16 KiB) of valid UTF-8. The
  adapter does no sentence splitting; the provider buffers until it has
  enough text to sound natural (ElevenLabs: `chunk_length_schedule`, default
  120 characters before the first audio; Cartesia: `max_buffer_delay_ms`,
  default 3 s). `Send` refuses other text with `ErrorInvalidRequest` and the
  session goes on. `Send` is not called concurrently with itself; `Send`
  and `Receive` may run on different goroutines.
- **Flush** says "speak what you have now", without ending the session: at
  the end of a sentence, before a tool call, or when the model pauses. It
  maps to ElevenLabs `flush: true` and Cartesia `flush: true`. Where the
  provider has no flush (Google `StreamingSynthesize` speaks as text arrives),
  it is a no-op, not an error.
- **Audio in order.** Audio events arrive in text order, in `Info().Format`.
  Word timings (`Speaker` empty), when asked for, follow the audio they
  describe. Their `Start` and `End` are positions in the audio this session
  has delivered, so a player maps them to its playback clock. Adapters convert:
  ElevenLabs gives per-character times per chunk; Cartesia gives words in
  seconds.
- **Interrupt.** `Interrupt` drops the text the provider has not spoken and
  the audio not yet read. `Receive` then returns one `interrupted` event, and
  no audio for text sent before `Interrupt` follows it. A player clears its
  queue on `interrupted`, whichever goroutine read the stale chunks. The
  session stays open for the next reply. ElevenLabs uses its multi-context
  socket (`close_context`, then a new `context_id`), Cartesia `cancel: true`
  and a new `context_id`. Both keep the connection, so the next reply keeps
  the low first-audio latency. Late chunks for the old context are dropped
  by context ID.
- **Finish.** `Finish` says no more text comes. The session speaks the rest,
  then sends one `usage` event, then `done`. After `done`, `Receive` returns
  `io.EOF`.
- **Bounded receiving.** The session queues at most 2 s of audio. When the
  queue is full it stops reading the socket, so a slow consumer slows the
  provider rather than growing memory. Adapters keep an idle session open
  (ElevenLabs closes after 20 s without text; the adapter sends its
  keep-alive) so an agent waiting on the user does not lose its connection.
- **Errors, cancellation, no reconnect, capabilities** are as `Listener`:
  `*speech.Error`; validation before dialing; a dropped socket ends the
  session; ending `ctx` closes it; `Close` is safe at any time and more than
  once. An adapter reports `SynthesisCapabilities.IncrementalText:
  SupportSupported` with evidence for the models it streams. `Streaming`
  alone already means "audio streams out of complete text" (OpenAI
  `gpt-4o-mini-tts`), which stays on `Synthesizer`.

Rejected: a method on `Synthesizer`, a prepare step, and reusing
`realtime.Session`, for the reasons `Listener` gives. Rejected: an
`iter.Seq2` of events. `Receive` matches `ListenSession`, and the loop runs
beside `Send` on its own goroutine, where an iterator adds nothing.

### Audio format

`Format` is raw frames only: `pcm_s16le` at the rates the provider serves,
mono, and μ-law at 8 kHz for telephony. The zero value takes the adapter's
default (PCM16 mono 24 kHz for ElevenLabs and Cartesia), reported in
`Info().Format`; a zero-value `SpeakInput{Model: m}` works. A format the
provider cannot produce is refused before dialing; Dashi does not resample.

### Usage and cost

Streaming providers bill characters of text, not tokens, and their sockets
report no usage. The session therefore measures: `TextRunes` counts every
rune `Send` accepted, including text later dropped by `Interrupt` (the
provider may have started on it, so this errs toward overstating cost).
`AudioSeconds` is what was delivered. `Provider` is set only by a provider
that reports token usage.

`llm.Pricing` has no per-character rate, and a speech session is not a model
call in a Turn, so this proposal adds no `Cost` and nothing reaches `Spend`
or `MaxCost` on its own. An application prices `TextRunes` itself and checks
its own budget. See open question 2.

### Pairing with a Turn

No engine coupling: the root package does not know about speech. An example,
`examples/voice_agent`, ranges over `Runner.Stream`, sends each
`llm.DeltaText` delta's text, calls `Flush` when a `model_call_finished`
step arrives (so text before a tool call is spoken while the tool runs), and
`Finish` when the final `RunResult` arrives. With a `Listener` beside it,
`ListenEventSpeechStarted` calls `Interrupt` and steers the turn. Deltas are
previews: text already spoken cannot be unsaid if the model call later
fails, which the example handles by speaking an apology, not by replay.

### First adapter: `providers/elevenlabs/speech`

ElevenLabs' `/v1/text-to-speech/{voice_id}/multi-stream-input` socket, even
for one voice, because only the multi-context socket can interrupt without
reconnecting. It uses the `realtime.DialFunc` seam for fake-wire tests, as
the OpenAI `Listener` does, and the `coder/websocket` dependency Dashi
already has, with no vendor SDK. Text-to-dialogue (several voices in one
stream) is out of scope. A Cartesia adapter follows to prove the interface
is not ElevenLabs-shaped; its `context_id`, `continue`, `flush`, `cancel`
and `chunk`/`timestamps`/`done` events map onto the rules above unchanged.

### Not in scope

Sentence splitting and endpointing (the voice-agent runtime's job, per the
media proposal); playback and devices; compressed stream output (MP3, Opus);
multi-voice dialogue; resampling; OpenAI and Gemini, which stream audio only
from complete text or speak through a live model session.

## Acceptance

1. An `Example` test on a fake ElevenLabs socket sends three fragments,
   flushes, receives audio and word timings, calls `Finish`, and receives
   `usage` and `done`.
2. `Interrupt` mid-reply: audio the fake sends for the old context after the
   `interrupted` event never reaches `Receive`; the next reply's audio does.
3. Refused before dialing: an unknown model, an unsupported `Format`,
   `WordTimings` on a model without them, a bad language, a missing key.
4. Empty, invalid UTF-8 and oversized `Send` text return
   `ErrorInvalidRequest`, and the next valid fragment is sent.
5. A dropped connection makes `Receive` return `ErrorTransport`, and the
   next `Send` returns it. `Close` twice is fine.
6. An opt-in live probe streams model-like deltas, records fixtures, and
   reports time to first audio. It gates release, not merge.

## Open questions

1. **Interface name.** Review needed: `IncrementalSynthesizer` passed the
   naming check; `Speaker` (taken by `Segment.Speaker`), `Talker`,
   `StreamSynthesizer` and `LiveSynthesizer` ("stream" and "live" already
   mean other things) did not. Confirm, or pick a shorter name.
2. **Cost into Spend.** Decision needed: ship measure-only (recommended), or
   first add a per-character rate to `llm.Pricing` and a way for an
   application to charge speech cost against a Turn's `MaxCost`, as Decide's
   spend now counts.
3. **Latency control.** Decision needed: keep provider buffering knobs
   (`chunk_length_schedule`, `auto_mode`, `max_buffer_delay_ms`) in each
   adapter's `Config` (recommended, defaults tuned for first audio), or add a
   portable `SpeakInput` field.
4. **Flush acknowledgement.** Cartesia reports `flush_done`; ElevenLabs does
   not. Decision needed: whether players need a `flushed` event to know a
   sentence's audio is complete, or whether `WordTimings` and `done` suffice.
5. **First models.** Review needed: the ElevenLabs model list for the first
   release (Flash v2.5 and v4 Turbo), confirmed by the live probe.
