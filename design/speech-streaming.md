# Streaming speech recognition

| Field | Value |
| --- | --- |
| Status | Implemented, 2026-12-03 |
| Roadmap | [Item 8, speech transport](remaining-work.md): "streaming" |
| Consumers | Mobius Developer dictation, own-key route (`mobius-developer` `docs/design/dictation.md`); Mobius Cloud dictation relay (`mobius-cloud` `docs/design/desktop-dictation.md`) |

## Problem

Dictation must show text while the operator speaks, and insert it the moment
they stop. `speech.Recognizer` only takes a complete recording, so the text
arrives after the whole take has uploaded and been transcribed. That is
seconds of dead time after every take, and nothing to look at during it.

The [media and speech proposal](media-and-speech-proposal.md) plans
`Listen`: a stream of audio frames in, partial and final transcripts out.
Nothing implements it yet. `realtime` serves model conversations (it speaks
back, calls tools, keeps history). Recognition needs none of that, and its
events are different: utterances that grow, then settle.

## Proposal

### `speech.Listener`

A new interface in `speech`, beside `Recognizer`:

```go
// Listener recognizes speech from a live stream of audio frames.
type Listener interface {
    // Listen validates in before any network work, then connects.
    Listen(ctx context.Context, in ListenInput) (ListenSession, error)
}

type ListenInput struct {
    Model    string
    Language string              // "" = detect; else ISO 639-1, as batch
    Prompt   string              // vocabulary hint, ≤ 8 KiB, as batch
    Format   content.AudioFormat // raw frames; the adapter lists what it takes
}

type ListenSession interface {
    Info() ListenInfo                        // fixed for the session
    Send(ctx context.Context, pcm []byte) error
    Finish(ctx context.Context) error        // no more audio; settle the rest
    Receive(ctx context.Context) (ListenEvent, error)
    Close() error
}

type ListenInfo struct {
    Provider string              // "openai"
    Model    string              // the model in ListenInput
    Format   content.AudioFormat // the frame format Send takes
    Origin   content.Origin      // same Scope as batch: endpoint plus key hash
}

type ListenEvent struct {
    Kind      ListenEventKind // partial | final | speech_started | speech_stopped | usage | done
    Utterance int           // 0, 1, 2 … in the order the audio was cut
    Text      string        // partial: the utterance's whole text so far; final: its text
    Failed    bool            // final only: the provider could not transcribe it
    Usage     *ListenUsage    // usage only
}

type ListenUsage struct {
    AudioSeconds         float64    // audio sent, computed from bytes and Format
    Provider             *llm.Usage // tokens the provider reported, if any
    ProviderAudioSeconds float64    // seconds it reported billing, for duration-priced models
}
```

Rules every `Listener` keeps:

- **Utterances, in order.** The provider cuts the audio into utterances
  (at pauses). This is not `TimestampSegment`, a batch timestamp
  granularity. A partial carries the utterance's whole text so far, so a
  consumer replaces, never appends. Finals arrive in utterance order, even when the
  provider completes them out of order: the adapter holds a later final
  until the earlier ones arrive. No partial follows its utterance's final.
- **Finish.** `Finish` says no more audio comes. The session cuts the last
  utterance, delivers every outstanding final, sends one `usage` event, then
  `done`. After `done`, `Receive` returns `io.EOF`. A consumer that needs
  the whole text joins the finals.
- **Bounded sending.** `Send` takes one frame in `Format`: 1 to
  `MaxListenFrameBytes` (64 KiB) bytes, a whole number of samples (an even
  length for PCM16 mono). `Send` refuses any other frame with
  `ErrorInvalidRequest` before it queues anything, and the session goes on.
  `Send` blocks only while the queue already holds 1 s of audio or more,
  until there is room or `ctx` ends. A frame that takes the queue past 1 s
  is accepted, so a 64 KiB frame (about 1.4 s at 24 kHz) never blocks
  forever. The queue holds at most 1 s plus one frame. `Send` and `Receive`
  may run on different goroutines. `Send` is not called concurrently with
  itself.
- **Errors.** Failures are `*speech.Error` with the existing categories.
  Validation fails before dialing (`ErrorInvalidRequest`,
  `ErrorUnsupported`). A failed connect, a dropped socket or a provider
  error ends the session: `Receive` returns the error, and `Send` returns
  it after that. No reconnect: a replay could duplicate or lose text, and
  the caller is better placed to decide.
- **Cancellation.** Ending `ctx` given to `Listen` closes the session.
  `Close` is safe to call at any time and more than once.
- **Capabilities.** An adapter that implements `Listener` reports
  `RecognitionCapabilities.Streaming: SupportSupported` for the models it
  streams, with evidence, the same way batch reports `Batch`.

Rejected: a `Listen` method on `Recognizer`, as the proposal sketched. It
would break every existing `Recognizer` and force batch-only adapters to
stub it. A separate interface lets a caller ask for exactly what it needs.

Rejected: a prepare step, as batch has (`PrepareListen`, then `Listen`).
Batch freezes request bytes so a send can be replayed safely. A live stream
has nothing to freeze or replay, so validation simply runs before dialing.

Rejected: reuse `realtime.Session`. Its commands and events are a model
conversation (responses, tools, playback). A recognizer would leave most of
them unused and still lack utterance ordering.

### OpenAI adapter: `providers/openai/speech`

The existing package implements `Listener` with the same `Config` and key
rules as batch (no new key handling). It uses OpenAI's realtime transcription
session:

- **Connect** to `wss://api.openai.com/v1/realtime?intent=transcription`
  with the bearer key, through the dialer seam `realtime.DialFunc` (a new
  `Config.Dial` field; nil means the default dialer), so tests run on a
  fake connection. Then configure the session: model, language, prompt,
  input format, and server voice activity detection to cut utterances.
- **Models.** `gpt-4o-mini-transcribe` and `gpt-4o-transcribe`, with
  documentation evidence for streaming, and `gpt-transcribe` (added
  2026-12-08), which runs without voice detection like
  `gpt-live-transcribe` below. Other models are refused before dialing.
- **Live words: `gpt-live-transcribe`**, the recommended dictation model.
  The models above send text only once an utterance is committed, so a
  speaker who doesn't pause sees nothing for seconds (3 s and more in live
  probes). `gpt-live-transcribe` streams deltas while the speaker talks
  (first text in about 0.7 s at `delay: "low"`). It refuses voice
  detection, so the adapter sends `turn_detection: null`: the whole take is
  one utterance, and the commit that `Finish` sends produces its final. It
  takes the language as `languages: ["en"]`, never the singular field.
  `Config.ListenDelay` sets its `delay` (default `"low"`). It sends no
  `speech_started` or `speech_stopped`.
- **Format.** PCM16 little-endian mono at 24 kHz only, which is what the
  realtime API takes. Any other `Format` is refused before dialing. The
  caller resamples.
- **Mapping:**

  | OpenAI event | `ListenEvent` |
  | --- | --- |
  | `input_audio_buffer.committed` | starts an utterance; records `item_id` → utterance number (see below) |
  | `…input_audio_transcription.delta` | `partial` (the adapter appends the delta, sends the whole text) |
  | `…input_audio_transcription.completed` | `final` (held until earlier utterances are final) |
  | `…input_audio_transcription.failed` | `final` with `Failed` |
  | `input_audio_buffer.speech_started` / `speech_stopped` | same kinds |
  | `error` | ends the session with a `*speech.Error` |

- **Item to utterance.** Each `committed` event carries `item_id` and
  `previous_item_id`. The adapter gives the utterance the number after the
  utterance of `previous_item_id` (0 when that is empty or the first commit),
  and records `item_id` → number in a map for the session. `delta`,
  `completed` and `failed` carry only `item_id`, and the adapter looks the
  utterance up in that map. On the models without voice detection
  (`gpt-live-transcribe` and `gpt-transcribe`), a `delta` may arrive before
  its item's `committed` (`gpt-live-transcribe` streams the whole take that
  way; `gpt-transcribe` was seen sending deltas only after it): the first
  such item becomes the open utterance, numbered after every committed one,
  and its `committed` confirms it. Any other event whose `item_id` is not in
  the map (a delta for an uncommitted item with the voice-detection models,
  a delta for a second uncommitted item, a `completed` or `failed`
  for an uncommitted item, a `committed` for another item while one is
  open), or a `committed` whose `previous_item_id` is not in it, ends the
  session with `ErrorProvider`. Dropping the event would lose text, and guessing a
  number could put a final under the wrong utterance.

- **Finish** always commits the buffer. The adapter cannot tell whether
  audio after the last voice-detection cut is still in the buffer: a
  `committed` event can be read after later audio was written. When there
  is nothing to commit, or less than 100 ms, OpenAI answers
  `input_audio_buffer_commit_empty` (measured live; no other code came
  back), and the adapter ignores that one error after `Finish`. After the
  commit it sends `input_audio_buffer.clear`. OpenAI handles client
  messages in order, so `input_audio_buffer.cleared` arrives after every
  `committed` event the audio and the commit cause, and tells the adapter it
  has seen the last utterance. The buffer is empty by then, so the clear
  discards nothing. The adapter then waits for every committed utterance to
  be final, with a 15 s cap (`ErrorProvider` past it). For `gpt-transcribe`,
  which starts on the take only at the commit, the cap is a quarter of the
  audio sent when that is longer.
- **Wire shape.** OpenAI has changed the session message shapes before.
  The adapter lands with fixtures written from OpenAI's documented event
  shapes, so the live probe does not gate the merge. The opt-in live probe
  then records real fixtures that replace them, and it must pass before a
  release ships the adapter.

`Info().Origin` uses the same `Scope` as a batch `TranscriptionSummary`
(endpoint plus key hash), so evidence and file scoping stay consistent. The streaming evidence names the route
`Listen` dials, written as `https://api.openai.com/v1/realtime?intent=transcription`,
since model evidence takes an HTTP(S) URL and the websocket opens with an
HTTPS request there.

### Not in scope

- **Custom endpoints for streaming.** [Speech endpoints](speech-endpoints.md)
  stays batch only. Mobius Cloud relays dictation with its own small
  protocol (see its spec), so it needs no OpenAI-compatible socket, and
  whisper.cpp has no streaming server to target.
- **Other providers.** Deepgram, AssemblyAI or Gemini adapters follow once
  this contract has run in production.

## Acceptance

1. An `Example` test runs a fake OpenAI realtime connection: it sends three
   frames, receives growing partials and a final for utterance 0, calls
   `Finish`, and receives the last final, `usage` and `done`.
2. Out-of-order completion: completed events for utterances 1 then 0 are
   delivered as finals 0 then 1. A `completed` event for an item that was
   never committed ends the session with `ErrorProvider`.
3. Refused before dialing: an unknown model, a 16 kHz `Format`, a prompt over
   8 KiB, a bad language code, and a missing key. The fake dialer is never
   called.
4. `Finish` commits audio written after a cut whose `committed` event was
   read later. A `commit_empty` error after `Finish` is ignored; the same
   error before `Finish` ends the session.
5. A dropped connection makes `Receive` return `ErrorTransport`, and the
   next `Send` returns the same error. `Close` twice is fine.
6. `Send` blocks once 1 s of audio is queued and returns when `ctx` ends.
   A 50,000-byte frame sent into an empty queue is accepted at once. An
   odd-length frame, an empty frame and a frame over 64 KiB return
   `ErrorInvalidRequest`, nothing reaches the fake connection, and the next
   valid frame is sent.
7. `usage.AudioSeconds` equals the bytes sent divided by 48,000 (24 kHz
   PCM16 mono).
8. An opt-in live probe streams a 3-second WAV to both models and records
   the fixtures the fake connection replays. It runs before release, not
   before merge (see "Wire shape").
