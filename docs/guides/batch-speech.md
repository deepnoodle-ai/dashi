# Batch speech

The `speech` package describes recognition and synthesis. Three batch
transports implement it:

- `providers/openai/speech` at OpenAI's public API endpoint. It transcribes
  with `gpt-transcribe`, or `gpt-4o-mini-transcribe` until OpenAI shuts that
  down on 2027-02-26. It synthesizes with `gpt-4o-mini-tts`, which OpenAI
  shuts down on 2027-01-06 with no replacement, so synthesis stops that day.
- `gemini.NewTranscription` in `providers/google/gemini` transcribes with
  `gemini-transcribe-1` (or the older `gemini-3.5-transcribe`) on the Gemini
  API or Vertex AI, with word timestamps, speakers, and vocabulary. See
  [Gemini Transcribe](#gemini-transcribe) below.
- `providers/elevenlabs/speech` synthesizes with ElevenLabs voices, including
  Eleven v4, and transcribes with Scribe. See [ElevenLabs](#elevenlabs) below.

For live audio, see [streaming speech](streaming-speech.md). A runnable
example is in `examples/batch_speech`; running it makes two billable calls.

```go
client, err := openaispeech.New(openaispeech.Config{}) // OPENAI_API_KEY
if err != nil { return err }

clip, err := os.ReadFile("recording.mp3")
if err != nil { return err }
recognition, err := client.PrepareTranscription(ctx, speech.TranscribeInput{
    Model: "gpt-transcribe",
    Audio: content.AudioBlock(content.Source{
        Data: clip, MIMEType: "audio/mpeg",
    }),
})
if err != nil { return err }
recordRequest(recognition.Summary()) // metadata only; does not include the clip
transcript, err := client.SendTranscription(ctx, recognition)
if err != nil { return err }
_ = transcript.Text // empty text can mean valid silence

synthesis, err := client.PrepareSynthesis(ctx, speech.SynthesizeInput{
    Model: "gpt-4o-mini-tts", Text: "Hello there.", Voice: "alloy",
})
if err != nil { return err }
recordRequest(synthesis.Summary()) // no spoken text or instructions
audio, err := client.SendSynthesis(ctx, synthesis)
if err != nil { return err }
_ = audio.Audio // inline MP3 content; the application owns storage/playback
```

`recordRequest` stands for an application function; the snippet assumes imports
for `context`, `os`, `content`, `speech`, and `openaispeech`.

Prepare does no network work. The request keeps its exact wire body privately;
`Summary()` returns detached metadata and cannot reconstruct or replay it.
Send makes one attempt. If a `*speech.Error` has `RemoteOutcomeUnknown`, a
lost or unusable response does not show whether the provider processed the
request. Do not automatically retry it.
An explicit HTTP rejection carries `Status`, a bounded provider `Code`, a
positive `RetryAfter` hint when sent, and advisory `Retryable`. OpenAI may use
429 for both temporary throttling and `insufficient_quota`; the latter has
`Retryable=false`. Error strings omit the provider response body; Gemini's
add a cleaned message (see below).

Transcription accepts inline MP3 or WAV up to 25,000,000 file bytes. Dashi
identifies the bytes, checks any declared MIME type, and makes an upload
filename. URLs and provider file references are not fetched. This slice
accepts an optional lowercase two-letter language hint and an 8192-byte prompt;
it checks the hint's shape but does not verify code membership. Dashi sends the
hint as `languages[]` to `gpt-transcribe` and as `language` to
`gpt-4o-mini-transcribe`. Timestamps and
diarization require a later model/response shape. Synthesis returns MP3 only:
text is at most 4096 Unicode code points, instructions at most 8192 bytes,
speed 0.25–4.0, and voice is one of the documented built-in names. An empty
voice selects Dashi's `alloy` default. `Served` and `ResponseID` remain empty
when OpenAI does not report them.

Wire fixtures run with `go test ./providers/openai/speech`. To exercise both
provider endpoints with a billable opt-in probe, set `OPENAI_API_KEY` and
`DASHI_LIVE_SPEECH=1`, then run
`go test ./providers/openai/speech -run TestLiveBatchSpeechEndpoints -count=1`.
The probe synthesizes a short clip and transcribes it. Fixture success does
not prove remote acceptance, transcription accuracy, or output quality.

## Gemini Transcribe

```go
client, err := gemini.NewTranscription(gemini.TranscriptionConfig{}) // GEMINI_API_KEY
// Vertex AI: gemini.TranscriptionConfig{Vertex: true, Project: "my-project"}
request, err := client.PrepareTranscription(ctx, speech.TranscribeInput{
    Model:       "gemini-transcribe-1",
    Audio:       content.AudioBlock(content.Source{Data: clip}),
    Language:    "en-US",                       // optional BCP-47 hint
    Vocabulary:  []string{"Dashi", "Kubernetes"}, // up to 1,000 terms
    Granularity: speech.TimestampSegment,
    Diarization: true,
})
result, err := client.SendTranscription(ctx, request)
for _, s := range result.Segments { fmt.Println(s.Start, s.Speaker, s.Text) }
```

- **Timing.** `TimestampWord` gives one segment per word. `TimestampSegment`,
  or `Diarization` alone, gives one segment per stretch of speech: Dashi
  starts a new one at each speaker change and at each pause of 500 ms or more.
  Japanese, Chinese, Thai, and similar languages join words without spaces;
  Dashi uses the language Google reports, then `Language`, then the words'
  script. Both ask Google for word timestamps. With neither, there are no segments.
- **Speakers.** Labels such as `spk:0` are local to one result. Google
  diarizes up to 8 speakers in recordings under 15 minutes; word timestamps
  work up to 8 hours.
- **Hints.** `Prompt` is refused with `ErrorUnsupported`: Gemini Transcribe
  has no prompt, so put names and jargon in `Vocabulary`. `Language` is sent
  as `languageCodes`; without it Google detects the language and reports it
  in `result.Language`.
- **Audio.** Inline WAV, MP3, FLAC, OGG, AIFF, or AAC, recognized from the
  bytes; other audio is sent when you declare an `audio/*` MIME type. Raw
  `pcm_s16le` with `Format` is wrapped as WAV. The request must fit Google's
  20 MB inline limit (about 15 MB of audio, roughly 8 minutes of 16 kHz WAV).
  On Vertex, a `gs://` URL with a MIME type is sent by reference instead.
- **Vertex location.** Gemini Transcribe runs only in the `us` and `eu`
  multi-regions. `Location` (or `GOOGLE_CLOUD_LOCATION`) of `global` or a
  `us-*` region becomes `us`, a `europe-*` region becomes `eu`, and other
  values fail at construction. `geminilive.Client.Listen` maps locations
  the same way.
- **Errors.** A rejection's text names Google's status, its reason, and its
  message with quoted values removed, such as `HTTP 400 INVALID_ARGUMENT:
  Transcription mode SMART is incompatible with word timestamps.`
- **Spend.** `result.Usage.ProviderTokens` holds Google's token counts. On the Gemini API,
  `result.Cost` is a list-price estimate: $1.25 per million input tokens and
  $7.50 per million output tokens for `gemini-transcribe-1` (about $0.19 an
  hour of audio), $2 and $12 for `gemini-3.5-transcribe`. Vertex prices are
  not applied, so `Cost` is nil there.

To run the paid probe (about $0.001 per destination), set `GEMINI_API_KEY`
and `DASHI_LIVE_SPEECH=1`, plus `DASHI_LIVE_VERTEX_TEST=1` and
`GOOGLE_CLOUD_PROJECT` for Vertex, then run
`go test -tags live -run TestLiveTranscription .` in `providers/google/gemini`.

## ElevenLabs

```go
client, err := elevenspeech.New(elevenspeech.Config{}) // ELEVENLABS_API_KEY
synthesis, err := client.PrepareSynthesis(ctx, speech.SynthesizeInput{
    Model: "eleven_v4", Text: "[warmly] Hello there.",
    Voice: "JBFqnCBsd6RMkjVDRZzb", // a voice ID; empty selects this one
})
audio, err := client.SendSynthesis(ctx, synthesis)
_ = audio.API // "elevenlabs.text_to_dialogue" for eleven_v4

request, err := client.PrepareTranscription(ctx, speech.TranscribeInput{
    Model: "scribe_v3", Audio: content.AudioBlock(content.Source{Data: clip}),
    Vocabulary: []string{"Dashi"}, Diarization: true,
})
```

- **Models.** Synthesis: `eleven_v4`, `eleven_v3`, `eleven_flash_v2_5`,
  `eleven_multilingual_v2`, and the deprecated `eleven_turbo_v2_5`.
  Transcription: `scribe_v3` and `scribe_v2`.
- **Eleven v4.** ElevenLabs serves `eleven_v4` only through Text to Dialogue,
  so Dashi sends it there as a one-speaker dialogue; the input is the same as
  for other models, capped at 10,000 characters. ElevenLabs advises: "For
  reliable generation, keep the total character count … at or below 2,000
  characters per request. Longer requests can terminate early in streaming
  responses or return a validation error." `eleven_v4_turbo` is served only
  over a websocket and is refused.
- **Refused, not ignored.** `Instructions` (v3 and v4 read audio tags such as
  `[whispers]` in `Text`); `Speed` other than 1.0 on v3 and v4; speed outside
  0.7–1.2; `Language` on `eleven_multilingual_v2`; and transcription
  `Prompt` (use `Vocabulary`, sent as keyterms: up to 1,000 terms of at most
  50 characters and 5 words).
- **Audio.** Synthesis returns MP3 at 44.1 kHz, or raw `audio/pcm` when
  `Format` asks for mono `pcm_s16le` at 8–48 kHz. Transcription takes inline
  audio or video that Dashi recognizes or that has a declared MIME type, or
  16 kHz mono `pcm_s16le` with `Format`. The whole reply is held in memory:
  long PCM at high sample rates can reach several hundred MB per call
  (about 380 MB for 40,000 characters of `eleven_flash_v2_5` at 48 kHz), so
  prefer MP3 or split long texts.
- **Timing.** `Granularity` and `Diarization` work as for Gemini: one segment
  per word, or segments split at each speaker change and each pause of 500 ms
  or more. Speakers are labeled `speaker_0`, `speaker_1`, and so on.
- **Spend.** `result.Cost` is a list-price estimate from ElevenLabs' API
  prices (read 2026-12-11; the same on every plan). Synthesis bills input
  text: `Usage.TextRunes` counts it, at $0.08 per 1,000 characters for v4, v3,
  and Multilingual v2 and $0.04 for Flash and Turbo v2.5. Transcription bills
  audio: `Usage.ProviderAudioSeconds` is Scribe's reported duration, at $0.20
  an hour, or $0.25 with `Vocabulary` (keyterm prompting). Both are nil when
  Scribe reports no duration.
- **Timeout.** The default one-hour timeout covers upload plus processing;
  shorten it with a `ctx` deadline or your own `Config.Client`, and note that
  a timeout after the upload leaves the outcome (and billing) unknown.

To run the paid probe, set `ELEVENLABS_API_KEY` and `DASHI_LIVE_SPEECH=1`,
then run `go test ./providers/elevenlabs/speech -run TestLive -count=1`.
