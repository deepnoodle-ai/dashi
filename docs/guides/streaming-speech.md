# Streaming speech

`speech.Listener` recognizes speech from a live stream of audio frames. Text
arrives while the speaker talks, as partials that grow, then finals that
settle. The OpenAI adapter in `providers/openai/speech` implements it with
OpenAI's realtime transcription session. For a complete recording, use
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

## Events

- The provider cuts the audio into utterances at pauses. `Utterance` numbers
  them 0, 1, 2 … in the order the audio was cut.
- A partial carries the utterance's whole text so far. Replace the previous
  partial; never append to it.
- Finals arrive in utterance order, even when the provider completes them out
  of order. No partial follows its utterance's final. A final with `Failed`
  means the provider could not transcribe that utterance.
- `speech_started` and `speech_stopped` report the provider's voice
  detection for the utterance being cut. Models without voice detection,
  such as `gpt-live-transcribe`, never send them.
- After `Finish`, the session commits the rest of the audio and delivers
  every outstanding final, one `usage` event, then `done`. `Receive` then
  returns `io.EOF`. Join the finals for the whole text. OpenAI does not
  transcribe a tail under 100 ms after the last cut.

`usage.AudioSeconds` is the audio sent, computed from bytes and format.
`usage.Provider` sums the token counts OpenAI reports per utterance for the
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
session: `Receive` returns the error and `Send` returns it after that. The session never reconnects, since a replay could
duplicate or lose text. Ending the context given to `Listen` closes the
session; `Close` is safe to call at any time and more than once.

## Testing

`Config.Dial` replaces the websocket dialer, so tests can run on a fake
`realtime.Connection`. To stream synthesized speech to each model with a
billable opt-in probe, set `OPENAI_API_KEY` and `DASHI_LIVE_SPEECH=1`, then run
`go test ./providers/openai/speech -run TestLiveListen -count=1`. Add
`DASHI_LIVE_RECORD=1` to rewrite the recorded fixtures in `testdata/`.
