# Streaming speech

`speech.Listener` recognizes speech from a live stream of audio frames. Text
arrives while the speaker talks, as partials that grow, then finals that
settle. The OpenAI adapter in `providers/openai/speech` implements it with
OpenAI's realtime transcription session, and `providers/google/geminilive`
with Gemini Live (see [Gemini](#gemini)). For a complete recording, use
[batch speech](batch-speech.md) instead.

```go
client, err := openaispeech.New(openaispeech.Config{}) // OPENAI_API_KEY
if err != nil { return err }
session, err := client.Listen(ctx, speech.ListenInput{
    Model:  "gpt-live-transcribe",
    Format: content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 1},
})
if err != nil { return err }
defer session.Close()

go func() {
    defer session.Finish(ctx) // no more audio; settle the rest
    for frame := range microphone { // 24 kHz PCM16 mono, about 100 ms each
        err := session.Send(ctx, frame)
        var failure *speech.Error
        if errors.As(err, &failure) && failure.Category == speech.ErrorInvalidRequest {
            continue // Send refused this frame; the session goes on
        }
        if err != nil { return }
    }
}()

for {
    event, err := session.Receive(ctx)
    if err == io.EOF { break }
    if err != nil { return err }
    switch event.Kind {
    case speech.ListenEventPartial: showDraft(event.Utterance, event.Text)
    case speech.ListenEventFinal:   commitText(event.Utterance, event.Text)
    case speech.ListenEventUsage:   record(event.Usage)
    }
}
```

`microphone`, `showDraft`, `commitText` and `record` stand for application
code.

## Models

Use `gpt-live-transcribe` for dictation. It streams words while the speaker
talks: in live probes the first text came about 0.7 s after speech began and
trailed it by about half a second. The whole take is one utterance, which
`Finish` settles. `Config.ListenDelay` trades latency for accuracy:
`"minimal"`, `"low"` (the default), `"medium"`, `"high"` or `"xhigh"`.

`gpt-transcribe` costs less and also takes the whole take as one utterance,
but starts transcribing only once `Finish` commits it; partials then arrive
quickly, before the final. In a live probe a 2-minute take had its first
partial 1.1 s after `Finish` and its final 3.3 s after. `Receive` waits for
that final for a quarter of the take's length, and at least 15 s.

`gpt-4o-mini-transcribe` and `gpt-4o-transcribe` send text only once OpenAI's
voice detection cuts an utterance at a pause, so a speaker who doesn't pause
sees nothing for seconds. They report `speech_started` and `speech_stopped`;
the other two don't. OpenAI shuts both down on 2027-02-26.

## Gemini

`geminilive.Client.Listen` streams to `gemini-transcribe-live-1` (or the
older, costlier `gemini-3.5-transcribe-live`) on the Gemini API or on Vertex
AI in the `us` or `eu` multi-region (a `global` or `us-*` location becomes
`us`, a `europe-*` location `eu`). Frames are 16 kHz PCM16 mono. `Vocabulary`
(up to 1,000 terms) biases recognition; `Prompt` is `ErrorUnsupported`.

```go
client, err := geminilive.New(geminilive.Config{}) // GEMINI_API_KEY
session, err := client.Listen(ctx, speech.ListenInput{
    Model:      "gemini-transcribe-live-1",
    Vocabulary: []string{"Dashi"},
    Format:     content.AudioFormat{Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1},
})
```

Gemini's voice detection cuts utterances at pauses and reports
`speech_started` and `speech_stopped`. In live probes partials trailed
speech by about 0.3 s, and each final came within 0.3 s of the pause.
Gemini sends nothing to confirm the end of the stream, so after `Finish`
the session waits until the connection has been quiet for 1 s, adding that
second before `usage`. An utterance with no final 15 s after `Finish`
becomes a final with `Failed` that keeps the last partial text.

Gemini ends a connection after 10 minutes. After 9 minutes the session
opens a new one and moves the audio to it at the next pause (at 9 min 40 s,
or when Gemini warns it will close, even mid-utterance); no audio is sent
twice, so no text repeats, and events stay in order.

Vertex reports tokens with each final, summed into `usage.ProviderTokens`; the
Gemini API reports none, so `ProviderTokens` is nil there. Price
`usage.AudioSeconds` instead: on 2026-12-10 `gemini-transcribe-live-1`
listed $0.0038 per minute of audio plus about $0.0026 per minute of text
output (25 audio tokens per second at $2.50 per million; text at $15).

## Events

- The provider cuts the audio into utterances at pauses. `Utterance` numbers
  them 0, 1, 2 … in the order the audio was cut.
- A partial carries the utterance's whole text so far. Replace the previous
  partial; never append to it.
- Finals arrive in utterance order, even when the provider completes them out
  of order. No partial follows its utterance's final. A final with `Failed`
  means the provider could not transcribe that utterance; its `Text` holds
  the last partial, if any, and may be incomplete.
- `speech_started` and `speech_stopped` report the provider's voice
  detection for the utterance being cut. Models without voice detection,
  such as `gpt-live-transcribe`, never send them.
- After `Finish`, the session commits the rest of the audio and delivers
  every outstanding final, one `usage` event, then `done`. `Receive` then
  returns `io.EOF`. Join the finals for the whole text. OpenAI does not
  transcribe a tail under 100 ms after the last cut.

`usage.AudioSeconds` is the audio sent, computed from bytes and format.
`usage.ProviderTokens` sums the token counts OpenAI reports per utterance for the
gpt-4o models, or is nil when OpenAI reported none it could read.
`gpt-live-transcribe` and `gpt-transcribe` are priced by duration instead:
`usage.ProviderAudioSeconds`
is the seconds OpenAI reported billing, which it rounds up to whole seconds.

## Sending

`Send` takes one frame: 1 to `speech.MaxListenFrameBytes` (64 KiB) bytes, an
even length. It refuses any other frame with `ErrorInvalidRequest`, and the
session goes on. `Send` blocks only while 1 s of audio or more waits to be
written, until there is room or its context ends. `Send` and `Receive` may run
on different goroutines; do not call `Send` from two goroutines at once.

## Errors

Failures are `*speech.Error`. `Listen` checks the input before it dials: a
model other than `gpt-live-transcribe`, `gpt-transcribe`,
`gpt-4o-mini-transcribe` or `gpt-4o-transcribe`, or a format
other than 24 kHz PCM16 mono, is `ErrorUnsupported`; a bad language code or a
prompt over 8 KiB is `ErrorInvalidRequest`; a missing key is
`ErrorAuthentication`. A dropped socket, a provider error or a final missing
15 s after `Finish` (longer for a long `gpt-transcribe` take) ends the
session: `Receive` returns the error and `Send` returns it after that. The
OpenAI session never reconnects, since a replay could duplicate or lose
text. On Gemini the same input checks apply (16 kHz, two-letter language,
1,000 vocabulary terms); a close from Gemini keeps its status as `Code`
(`close_1007`) and its reason in the error. Ending the context given to `Listen` closes the
session; `Close` is safe to call at any time and more than once.

## Testing

`Config.Dial` replaces the websocket dialer in both adapters, so tests can
run on a fake `realtime.Connection`. For Gemini, `DASHI_LIVE_SPEECH=1` and
`GEMINI_API_KEY` run `go test -tags live ./providers/google/geminilive -run
TestLiveListen`. To stream synthesized speech to each model with a
billable opt-in probe, set `OPENAI_API_KEY` and `DASHI_LIVE_SPEECH=1`, then run
`go test ./providers/openai/speech -run TestLiveListen -count=1`. Add
`DASHI_LIVE_RECORD=1` to rewrite the recorded fixtures in `testdata/`.
