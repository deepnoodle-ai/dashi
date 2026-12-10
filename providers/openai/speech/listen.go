package speech

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/model"
	"github.com/deepnoodle-ai/dashi/realtime"
	"github.com/deepnoodle-ai/dashi/speech"
)

// ListenAPI names OpenAI's realtime transcription session, the wire format
// behind Listen.
const ListenAPI = "openai.realtime.transcription"

const (
	listenURL = "wss://api.openai.com/v1/realtime?intent=transcription"
	// listenEvidenceEndpoint names the route Listen dials. Model evidence
	// takes an HTTP(S) URL, and the websocket opens with an HTTPS request to
	// this URL.
	listenEvidenceEndpoint = "https://api.openai.com/v1/realtime?intent=transcription"
	// listenBytesPerSecond is the rate of 24 kHz PCM16 mono.
	listenBytesPerSecond = 24000 * 2
	// listenQueueBytes is 1 s of audio. Send blocks only while this much
	// audio or more waits to be written.
	listenQueueBytes = listenBytesPerSecond
	// maxListenTextBytes bounds one utterance's text.
	maxListenTextBytes = 64 << 10
	// maxListenOutstanding bounds utterances committed and not yet final.
	maxListenOutstanding = 1024
	// maxListenItems bounds the item_id → utterance map of one session.
	maxListenItems   = 1 << 16
	maxListenIDBytes = 256
	// maxListenSetupMessages bounds the messages read before the session
	// update is acknowledged.
	maxListenSetupMessages = 32
	finishCommitID         = "dashi_finish_commit"
	finishFenceID          = "dashi_finish_clear"
	commitEmptyCode        = "input_audio_buffer_commit_empty"
)

// listenFormat is the only frame format the realtime API takes.
var listenFormat = content.AudioFormat{
	Encoding: "pcm_s16le", SampleRateHz: 24000, Channels: 1,
}

// listenModels are the models Listen streams. gpt-4o-mini-transcribe and
// gpt-4o-transcribe shut down on 2027-02-26.
var listenModels = []string{"gpt-4o-mini-transcribe", "gpt-4o-transcribe",
	transcribeModel, liveModel}

// liveModel streams words while the speaker talks. It takes no voice
// detection: the whole take is one utterance, which Finish commits.
const liveModel = "gpt-live-transcribe"

// voiceDetection reports whether Listen asks OpenAI to cut utterances. OpenAI
// documents gpt-live-transcribe and gpt-transcribe sessions without it: the
// whole take is one utterance, which Finish commits.
func voiceDetection(name string) bool {
	return name != liveModel && name != transcribeModel
}

// listenDelays are the values of Config.ListenDelay. OpenAI documents them
// for gpt-live-transcribe: lower gives earlier partial text, higher gives
// more context and accuracy.
var listenDelays = []string{"minimal", "low", "medium", "high", "xhigh"}

var listenDocumentationDate = time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

// listenFinishWait caps the wait for outstanding finals after Finish (see
// finishWait for gpt-transcribe), and listenSetupWait the wait for the
// session update to be acknowledged. Tests shorten them.
var (
	listenFinishWait = 15 * time.Second
	listenSetupWait  = 20 * time.Second
)

var errListenClosed = errors.New("listen session closed")

var _ speech.Listener = (*Client)(nil)

// ListenModelInfo returns documentation evidence for the models Listen
// streams. Evidence.API is ListenAPI; ModelInfo covers batch calls.
func (*Client) ListenModelInfo(name string) (speech.ModelInfo, bool) {
	if !slices.Contains(listenModels, name) {
		return speech.ModelInfo{}, false
	}
	return speech.ModelInfo{
		Recognition: &speech.RecognitionCapabilities{
			Streaming:    model.SupportSupported,
			FrameFormats: []content.AudioFormat{listenFormat},
		},
		Evidence: model.ModelEvidence{
			Model: name, API: ListenAPI, Endpoint: listenEvidenceEndpoint,
			Owner: "Dashi", Method: model.EvidenceDocumentation,
			Source:      listenSource(name),
			QualifiedAt: listenQualifiedAt(name),
		},
	}, true
}

// Listen opens an OpenAI realtime transcription session. Server voice
// activity detection cuts utterances, except on gpt-live-transcribe and
// gpt-transcribe, where the whole take is one utterance. Everything in in is
// checked before dialing, and Listen returns once OpenAI acknowledges the
// session's configuration. The session never reconnects.
func (c *Client) Listen(ctx context.Context,
	in speech.ListenInput) (speech.ListenSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, fail(speech.ErrorCanceled, err)
	}
	if err := in.Validate(); err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	if !slices.Contains(listenModels, in.Model) {
		return nil, fail(speech.ErrorUnsupported,
			fmt.Errorf("model %q does not stream on this route", in.Model))
	}
	if len(in.Vocabulary) > 0 {
		return nil, fail(speech.ErrorUnsupported,
			errors.New("vocabulary is unsupported on this route; put terms in Prompt"))
	}
	if in.Format != listenFormat {
		return nil, fail(speech.ErrorUnsupported,
			errors.New("listen takes only PCM16 little-endian mono at 24 kHz"))
	}
	if in.Language != "" && !validLanguage(in.Language) {
		return nil, fail(speech.ErrorInvalidRequest,
			errors.New("language must be a lowercase two-letter code"))
	}
	if !utf8.ValidString(in.Prompt) || len(in.Prompt) > maxPromptBytes {
		return nil, fail(speech.ErrorInvalidRequest,
			errors.New("listen prompt must be UTF-8 and at most 8192 bytes"))
	}
	if c.apiKey == "" {
		return nil, fail(speech.ErrorAuthentication,
			errors.New("OPENAI_API_KEY or Config.APIKey is required"))
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+c.apiKey)
	conn, err := c.dial(ctx, listenURL, header, c.dialHTTP)
	if err != nil {
		return nil, dialError(ctx, err)
	}
	if conn == nil {
		return nil, fail(speech.ErrorTransport, errors.New("dialer returned no connection"))
	}
	s := &listenSession{
		conn: conn,
		ctx:  ctx,
		info: speech.ListenInfo{
			Provider: "openai", Model: in.Model, Format: listenFormat,
			Origin: c.origin(ListenAPI, in.Model),
		},
		delay: c.listenDelay,
		done:  make(chan struct{}),
		work:  make(chan struct{}, 1),
		room:  make(chan struct{}, 1),
		items: map[string]int{},
		texts: map[int]string{},
		held:  map[int]speech.ListenEvent{},
	}
	if err := s.setup(in); err != nil {
		conn.Close()
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		s.fail(fail(speech.ErrorCanceled, context.Cause(ctx)))
	})
	s.mu.Lock()
	s.stop = stop
	s.mu.Unlock()
	go s.writeLoop()
	return s, nil
}

func dialError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fail(speech.ErrorCanceled, ctx.Err())
	}
	var realtimeErr *realtime.Error
	if errors.As(err, &realtimeErr) {
		return &speech.Error{
			Category: speech.ErrorCategory(realtimeErr.Category),
			Code:     safeProviderCode(realtimeErr.Code),
			Cause:    errors.New("realtime transcription connect failed"),
		}
	}
	return fail(speech.ErrorTransport,
		errors.New("realtime transcription connect failed"))
}

type listenWrite struct {
	pcm    []byte
	finish bool
}

type listenSession struct {
	conn  realtime.Connection
	ctx   context.Context
	info  speech.ListenInfo
	delay string
	stop  func() bool // guarded by mu
	// done closes when the session ends for any reason.
	done      chan struct{}
	closeOnce sync.Once
	// work wakes the writer; room wakes a Send waiting for queue space.
	work, room chan struct{}

	mu       sync.Mutex
	err      error
	queue    []listenWrite
	queued   int
	finished bool
	finishAt time.Time
	// sentBytes counts audio written to the connection.
	sentBytes int64
	// commitSent marks Finish's commit as written.
	commitSent bool

	// Receive's state, guarded by readMu.
	readMu    sync.Mutex
	events    []speech.ListenEvent
	ended     bool
	items     map[string]int
	texts     map[int]string
	held      map[int]speech.ListenEvent
	committed int
	// open is the item whose deltas arrived before its commit. It is the
	// utterance numbered committed, until its committed event arrives.
	open         string
	nextFinal    int
	fenced       bool
	ignoredEmpty bool
	usage        listenUsage
}

func (s *listenSession) Info() speech.ListenInfo { return s.info }

func (s *listenSession) setup(in speech.ListenInput) error {
	transcription := map[string]any{"model": in.Model}
	var turnDetection any = map[string]any{"type": "server_vad"}
	if !voiceDetection(in.Model) {
		// gpt-live-transcribe and gpt-transcribe refuse the singular
		// language field; OpenAI documents both without voice detection.
		turnDetection = nil
		if in.Model == liveModel {
			transcription["delay"] = s.delay
		}
		if in.Language != "" {
			transcription["languages"] = []string{in.Language}
		}
	} else if in.Language != "" {
		transcription["language"] = in.Language
	}
	if in.Prompt != "" {
		transcription["prompt"] = in.Prompt
	}
	update := map[string]any{
		"type": "session.update",
		"session": map[string]any{
			"type": "transcription",
			"audio": map[string]any{"input": map[string]any{
				"format":         map[string]any{"type": "audio/pcm", "rate": 24000},
				"transcription":  transcription,
				"turn_detection": turnDetection,
			}},
		},
	}
	ctx, cancel := context.WithTimeout(s.ctx, listenSetupWait)
	defer cancel()
	if err := s.write(ctx, update); err != nil {
		return setupError(s.ctx, ctx, err)
	}
	for range maxListenSetupMessages {
		b, err := s.conn.Read(ctx)
		if err != nil {
			return setupError(s.ctx, ctx, err)
		}
		var m struct {
			Type    string `json:"type"`
			Session *struct {
				Audio struct {
					Input struct {
						Format *struct {
							Type string `json:"type"`
							Rate int    `json:"rate"`
						} `json:"format"`
						Transcription *struct {
							Model string `json:"model"`
						} `json:"transcription"`
					} `json:"input"`
				} `json:"audio"`
			} `json:"session"`
			Error *wireError `json:"error"`
		}
		if json.Unmarshal(b, &m) != nil {
			return fail(speech.ErrorProtocol, errors.New("message is not a JSON object"))
		}
		switch m.Type {
		case "session.updated":
			if m.Session != nil {
				input := m.Session.Audio.Input
				if f := input.Format; f != nil &&
					(f.Type != "audio/pcm" || f.Rate != 24000) {
					return fail(speech.ErrorProtocol,
						errors.New("session updated with another audio format"))
				}
				if t := input.Transcription; t != nil && t.Model != in.Model {
					return fail(speech.ErrorProtocol,
						errors.New("session updated with another model"))
				}
			}
			return nil
		case "error":
			return providerEventError(m.Error)
		}
	}
	return fail(speech.ErrorProtocol,
		fmt.Errorf("no session.updated among the first %d messages", maxListenSetupMessages))
}

func setupError(parent, ctx context.Context, err error) error {
	if parent.Err() != nil {
		return fail(speech.ErrorCanceled, parent.Err())
	}
	if ctx.Err() != nil {
		return fail(speech.ErrorTransport,
			fmt.Errorf("no session.updated within %v", listenSetupWait))
	}
	var speechErr *speech.Error
	if errors.As(err, &speechErr) {
		return err
	}
	return fail(speech.ErrorTransport, err)
}

// write encodes value without HTML escaping and writes it as one message.
func (s *listenSession) write(ctx context.Context, value any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fail(speech.ErrorInvalidRequest, err)
	}
	if err := s.conn.Write(ctx, bytes.TrimSuffix(buf.Bytes(), []byte("\n"))); err != nil {
		if ctx.Err() != nil {
			return fail(speech.ErrorCanceled, ctx.Err())
		}
		return fail(speech.ErrorTransport, err)
	}
	return nil
}

// fail ends the session with err unless it already ended, and returns the
// error the session ended with.
func (s *listenSession) fail(err error) error {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	err, stop := s.err, s.stop
	s.mu.Unlock()
	s.closeOnce.Do(func() {
		close(s.done)
		s.conn.Close()
	})
	if stop != nil {
		stop()
	}
	return err
}

func (s *listenSession) Close() error {
	s.fail(fail(speech.ErrorCanceled, errListenClosed))
	return nil
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *listenSession) Send(ctx context.Context, pcm []byte) error {
	if len(pcm) == 0 || len(pcm) > speech.MaxListenFrameBytes || len(pcm)%2 != 0 {
		return fail(speech.ErrorInvalidRequest, fmt.Errorf(
			"frame is %d bytes; want 1 to %d bytes of whole PCM16 samples",
			len(pcm), speech.MaxListenFrameBytes))
	}
	frame := slices.Clone(pcm)
	for {
		if err := ctx.Err(); err != nil {
			return fail(speech.ErrorCanceled, err)
		}
		s.mu.Lock()
		if s.err != nil {
			err := s.err
			s.mu.Unlock()
			return err
		}
		if s.finished {
			s.mu.Unlock()
			return fail(speech.ErrorInvalidRequest, errors.New("send after Finish"))
		}
		if s.queued < listenQueueBytes {
			s.queue = append(s.queue, listenWrite{pcm: frame})
			s.queued += len(frame)
			s.mu.Unlock()
			notify(s.work)
			return nil
		}
		s.mu.Unlock()
		select {
		case <-s.room:
		case <-s.done:
		case <-ctx.Done():
		}
	}
}

func (s *listenSession) Finish(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fail(speech.ErrorCanceled, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if s.finished {
		return nil
	}
	s.finished = true
	s.finishAt = time.Now()
	s.queue = append(s.queue, listenWrite{finish: true})
	notify(s.work)
	return nil
}

// writeLoop writes queued frames in order. Finish's marker becomes a commit,
// always, then a clear. The client cannot tell whether audio after the last
// server cut is still in the buffer, since a committed event can be read
// after later audio was written; a commit with nothing (or under 100 ms) to
// commit answers input_audio_buffer_commit_empty, which Receive ignores once
// after Finish. OpenAI handles client messages in order, so
// input_audio_buffer.cleared arrives after every committed event the audio
// and the commit cause; the buffer is empty by then, so the clear discards
// nothing.
func (s *listenSession) writeLoop() {
	for {
		select {
		case <-s.work:
		case <-s.done:
			return
		}
		for {
			s.mu.Lock()
			if s.err != nil || len(s.queue) == 0 {
				s.mu.Unlock()
				break
			}
			w := s.queue[0]
			var messages []any
			if w.finish {
				s.commitSent = true
				messages = append(messages, map[string]any{
					"type": "input_audio_buffer.commit", "event_id": finishCommitID,
				}, map[string]any{
					"type": "input_audio_buffer.clear", "event_id": finishFenceID,
				})
			} else {
				messages = append(messages, map[string]any{
					"type":  "input_audio_buffer.append",
					"audio": base64.StdEncoding.EncodeToString(w.pcm),
				})
			}
			s.mu.Unlock()
			var err error
			for _, m := range messages {
				if err = s.write(s.ctx, m); err != nil {
					break
				}
			}
			s.mu.Lock()
			s.queue[0] = listenWrite{}
			s.queue = s.queue[1:]
			if !w.finish {
				s.queued -= len(w.pcm)
				if err == nil {
					s.sentBytes += int64(len(w.pcm))
				}
			}
			s.mu.Unlock()
			notify(s.room)
			if err != nil {
				s.fail(err)
				return
			}
		}
	}
}

func (s *listenSession) Receive(ctx context.Context) (speech.ListenEvent, error) {
	if err := ctx.Err(); err != nil {
		return speech.ListenEvent{}, fail(speech.ErrorCanceled, err)
	}
	s.readMu.Lock()
	defer s.readMu.Unlock()
	for {
		if s.ended {
			return speech.ListenEvent{}, io.EOF
		}
		s.mu.Lock()
		err, finished, finishAt := s.err, s.finished, s.finishAt
		s.mu.Unlock()
		if err != nil {
			return speech.ListenEvent{}, err
		}
		if len(s.events) > 0 {
			event := s.events[0]
			s.events[0] = speech.ListenEvent{}
			s.events = s.events[1:]
			if event.Kind == speech.ListenEventDone {
				s.ended = true
				s.Close()
			}
			return event, nil
		}
		if finished && s.fenced && s.nextFinal == s.committed {
			s.mu.Lock()
			sent := s.sentBytes
			s.mu.Unlock()
			provider, seconds := s.usage.result()
			s.events = append(s.events,
				speech.ListenEvent{Kind: speech.ListenEventUsage, Usage: &speech.ListenUsage{
					AudioSeconds:         float64(sent) / listenBytesPerSecond,
					Provider:             provider,
					ProviderAudioSeconds: seconds,
				}},
				speech.ListenEvent{Kind: speech.ListenEventDone})
			continue
		}
		readCtx, cancel := ctx, context.CancelFunc(func() {})
		var wait time.Duration
		if finished {
			wait = s.finishWait()
			readCtx, cancel = context.WithDeadline(ctx, finishAt.Add(wait))
		}
		b, err := s.conn.Read(readCtx)
		cancel()
		if err != nil {
			switch {
			case ctx.Err() != nil:
				err = fail(speech.ErrorCanceled, ctx.Err())
			case readCtx.Err() != nil:
				err = fail(speech.ErrorProvider, fmt.Errorf(
					"%d utterances not final %v after Finish",
					s.committed-s.nextFinal, wait))
			default:
				err = fail(speech.ErrorTransport, err)
			}
			return speech.ListenEvent{}, s.fail(err)
		}
		if err := s.handle(b); err != nil {
			return speech.ListenEvent{}, s.fail(err)
		}
	}
}

// finishWait is how long Receive waits for outstanding finals after Finish.
// gpt-transcribe starts on the take only once Finish commits it, so its
// final waits for all of the audio. On 2026-12-08 a 126 s take was final
// 3.3 s after Finish, about 0.026 s per second of audio. gpt-transcribe
// waits a quarter of the audio's length, about ten times that rate, and
// never less than listenFinishWait (a 1 minute take or shorter; a 10 minute
// take waits 150 s). The other models transcribe as audio arrives.
func (s *listenSession) finishWait() time.Duration {
	if s.info.Model != transcribeModel {
		return listenFinishWait
	}
	s.mu.Lock()
	sent := s.sentBytes + int64(s.queued)
	s.mu.Unlock()
	seconds := float64(sent) / listenBytesPerSecond
	return max(listenFinishWait, time.Duration(seconds/4*float64(time.Second)))
}

type wireError struct {
	Type    string  `json:"type"`
	Code    *string `json:"code"`
	EventID *string `json:"event_id"`
}

type wireUsage struct {
	Type              string   `json:"type"`
	Seconds           *float64 `json:"seconds"`
	InputTokens       *int     `json:"input_tokens"`
	OutputTokens      *int     `json:"output_tokens"`
	TotalTokens       *int     `json:"total_tokens"`
	InputTokenDetails *struct {
		TextTokens  *int `json:"text_tokens"`
		AudioTokens *int `json:"audio_tokens"`
	} `json:"input_token_details"`
}

type wireListenEvent struct {
	Type           string     `json:"type"`
	ItemID         string     `json:"item_id"`
	PreviousItemID *string    `json:"previous_item_id"`
	Delta          string     `json:"delta"`
	Transcript     *string    `json:"transcript"`
	Usage          *wireUsage `json:"usage"`
	Error          *wireError `json:"error"`
}

// handle applies one server message to the session's state and queues the
// events it produces.
func (s *listenSession) handle(b []byte) error {
	var m wireListenEvent
	if json.Unmarshal(b, &m) != nil {
		return fail(speech.ErrorProtocol, errors.New("message is not a JSON object"))
	}
	switch m.Type {
	case "input_audio_buffer.committed":
		return s.commit(m)
	case "conversation.item.input_audio_transcription.delta":
		// gpt-live-transcribe sends deltas before the commit. Models with
		// voice detection send them after it, so there an uncommitted item
		// is unknown.
		utterance := s.utterance
		if !voiceDetection(s.info.Model) {
			utterance = s.partialUtterance
		}
		n, err := utterance(m.ItemID)
		if err != nil {
			return err
		}
		if _, final := s.held[n]; final || n < s.nextFinal || m.Delta == "" {
			return nil
		}
		text := s.texts[n] + m.Delta
		if len(text) > maxListenTextBytes {
			return fail(speech.ErrorProtocol, errors.New("utterance text exceeds 64 KiB"))
		}
		s.texts[n] = text
		// gpt-live-transcribe starts the take with a space; its final
		// doesn't.
		s.events = append(s.events, speech.ListenEvent{Kind: speech.ListenEventPartial,
			Utterance: n, Text: strings.TrimLeft(text, " ")})
	case "conversation.item.input_audio_transcription.completed":
		n, err := s.utterance(m.ItemID)
		if err != nil {
			return err
		}
		if m.Transcript == nil || len(*m.Transcript) > maxListenTextBytes {
			return fail(speech.ErrorProtocol, errors.New("completed event has no usable transcript"))
		}
		if s.isFinal(n) {
			return nil
		}
		s.usage.add(m.Usage)
		s.final(speech.ListenEvent{Kind: speech.ListenEventFinal, Utterance: n,
			Text: *m.Transcript})
	case "conversation.item.input_audio_transcription.failed":
		n, err := s.utterance(m.ItemID)
		if err != nil {
			return err
		}
		if s.isFinal(n) {
			return nil
		}
		s.final(speech.ListenEvent{Kind: speech.ListenEventFinal, Utterance: n,
			Failed: true})
	case "input_audio_buffer.speech_started":
		s.events = append(s.events, speech.ListenEvent{
			Kind: speech.ListenEventSpeechStarted, Utterance: s.committed})
	case "input_audio_buffer.speech_stopped":
		s.events = append(s.events, speech.ListenEvent{
			Kind: speech.ListenEventSpeechStopped, Utterance: s.committed})
	case "input_audio_buffer.cleared":
		s.mu.Lock()
		s.fenced = s.finished
		s.mu.Unlock()
	case "error":
		s.mu.Lock()
		ignore := s.finished && s.commitSent && !s.ignoredEmpty &&
			m.Error != nil && m.Error.Code != nil && *m.Error.Code == commitEmptyCode
		s.mu.Unlock()
		if ignore {
			// Voice detection committed the buffer at the moment of Finish.
			s.ignoredEmpty = true
			return nil
		}
		return providerEventError(m.Error)
	}
	return nil
}

func (s *listenSession) commit(m wireListenEvent) error {
	if m.ItemID == "" || len(m.ItemID) > maxListenIDBytes {
		return fail(speech.ErrorProtocol, errors.New("committed event has no usable item_id"))
	}
	if _, seen := s.items[m.ItemID]; seen {
		return fail(speech.ErrorProvider, errors.New("item committed twice"))
	}
	n := 0
	if m.PreviousItemID != nil && *m.PreviousItemID != "" {
		previous, ok := s.items[*m.PreviousItemID]
		if !ok {
			return fail(speech.ErrorProvider,
				errors.New("committed event follows an item never committed"))
		}
		n = previous + 1
	}
	if n != s.committed {
		return fail(speech.ErrorProvider, fmt.Errorf(
			"committed event would be utterance %d; want %d", n, s.committed))
	}
	if len(s.items) >= maxListenItems || s.committed-s.nextFinal >= maxListenOutstanding {
		return fail(speech.ErrorProvider, errors.New("too many utterances"))
	}
	if s.open != "" && s.open != m.ItemID {
		return fail(speech.ErrorProvider,
			errors.New("another item committed while one is open"))
	}
	s.open = ""
	s.items[m.ItemID] = n
	s.committed++
	return nil
}

// partialUtterance is utterance for a gpt-live-transcribe delta, which
// comes before its item's commit: the model streams the whole take before
// Finish commits it. The first such item becomes the open utterance, numbered
// after every committed one. A delta for a second uncommitted item ends the
// session, as an unknown item does.
func (s *listenSession) partialUtterance(item string) (int, error) {
	if n, ok := s.items[item]; ok {
		return n, nil
	}
	if item == "" || len(item) > maxListenIDBytes {
		return 0, fail(speech.ErrorProtocol, errors.New("delta has no usable item_id"))
	}
	if s.open == "" {
		s.open = item
	}
	if s.open != item {
		return 0, fail(speech.ErrorProvider,
			errors.New("delta for a second item before the first was committed"))
	}
	return s.committed, nil
}

// utterance looks up the utterance an item was committed as. An unknown item
// ends the session: dropping it would lose text, and guessing could file a
// final under the wrong utterance.
func (s *listenSession) utterance(item string) (int, error) {
	n, ok := s.items[item]
	if !ok {
		return 0, fail(speech.ErrorProvider,
			errors.New("transcription event for an item never committed"))
	}
	return n, nil
}

func (s *listenSession) isFinal(n int) bool {
	_, held := s.held[n]
	return held || n < s.nextFinal
}

// final holds a final until every earlier utterance is final, then queues
// the run that is ready.
func (s *listenSession) final(event speech.ListenEvent) {
	delete(s.texts, event.Utterance)
	s.held[event.Utterance] = event
	for {
		next, ok := s.held[s.nextFinal]
		if !ok {
			return
		}
		delete(s.held, s.nextFinal)
		s.events = append(s.events, next)
		s.nextFinal++
	}
}

func providerEventError(e *wireError) error {
	code := ""
	if e != nil && e.Code != nil {
		code = safeProviderCode(*e.Code)
	}
	category := speech.ErrorProvider
	switch {
	case strings.HasPrefix(code, "rate_limit"), code == "insufficient_quota":
		category = speech.ErrorRateLimited
	case code == "invalid_api_key":
		category = speech.ErrorAuthentication
	}
	cause := errors.New("realtime error event")
	if code != "" {
		cause = fmt.Errorf("realtime error event %s", code)
	}
	return &speech.Error{Category: category, Code: code, Cause: cause}
}

// listenUsage sums the usage OpenAI reports on each completed utterance:
// tokens for the gpt-4o models, billed seconds of audio ("duration") for
// gpt-live-transcribe and gpt-transcribe. Failed utterances report none.
type listenUsage struct {
	usage            llm.Usage
	text, audio      int
	seconds          float64
	tokens, duration bool
	unreadable       bool
}

// maxListenUsageTokens bounds one count, so sums cannot overflow.
const maxListenUsageTokens = 1e9

// maxListenUsageSeconds bounds one duration report.
const maxListenUsageSeconds = 1e7

func (u *listenUsage) add(w *wireUsage) {
	valid := func(n *int) bool { return n != nil && *n >= 0 && *n <= maxListenUsageTokens }
	if w != nil && w.Type == "duration" && w.Seconds != nil &&
		*w.Seconds >= 0 && *w.Seconds <= maxListenUsageSeconds {
		u.duration = true
		u.seconds += *w.Seconds
		return
	}
	if w == nil || w.Type != "tokens" || !valid(w.InputTokens) || !valid(w.OutputTokens) {
		u.unreadable = true
		return
	}
	u.tokens = true
	u.usage.InputTokens += *w.InputTokens
	u.usage.OutputTokens += *w.OutputTokens
	if w.TotalTokens != nil && *w.TotalTokens != *w.InputTokens+*w.OutputTokens {
		u.usage.TotalTokenCountMismatch = true
	}
	d := w.InputTokenDetails
	if d != nil && valid(d.TextTokens) && valid(d.AudioTokens) &&
		*d.TextTokens+*d.AudioTokens == *w.InputTokens {
		u.text += *d.TextTokens
		u.audio += *d.AudioTokens
	} else {
		u.usage.InputModalityTokenDetailsIncomplete = true
	}
}

// result returns the token sum, or the billed seconds when every report was
// a duration. A sum is reported only when every completed utterance
// reported in the same readable shape, since a partial sum would undercount.
func (u *listenUsage) result() (*llm.Usage, float64) {
	if u.unreadable || u.tokens == u.duration {
		return nil, 0
	}
	if u.duration {
		return nil, u.seconds
	}
	usage := u.usage
	if !usage.InputModalityTokenDetailsIncomplete {
		usage.ModalityTokens = map[string]llm.ModalityTokenUsage{
			"text":  {InputTokens: u.text, OutputTokens: usage.OutputTokens},
			"audio": {InputTokens: u.audio},
		}
	} else {
		usage.OutputModalityTokenDetailsIncomplete = usage.OutputTokens > 0
	}
	return &usage, 0
}

func listenSource(name string) string {
	switch name {
	case liveModel, transcribeModel:
		return "https://developers.openai.com/api/docs/models/" + name
	}
	return "https://developers.openai.com/api/docs/guides/realtime-transcription"
}

func listenQualifiedAt(name string) time.Time {
	if name == transcribeModel {
		return transcribeDocumentationDate
	}
	return listenDocumentationDate
}
