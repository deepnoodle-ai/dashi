package geminilive

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/realtimewire"
	"github.com/deepnoodle-ai/dashi/internal/transcribelocation"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/model"
	"github.com/deepnoodle-ai/dashi/realtime"
	"github.com/deepnoodle-ai/dashi/speech"
)

// ListenAPI names Gemini Live's BidiGenerateContent session with input
// transcription only, the wire format behind Listen.
const ListenAPI = "google.bidi_generate_content"

const (
	// listenBytesPerSecond is the rate of 16 kHz PCM16 mono.
	listenBytesPerSecond = 16000 * 2
	// listenQueueBytes is 1 s of audio. Send blocks only while this much
	// audio or more waits to be written.
	listenQueueBytes = listenBytesPerSecond
	// maxListenTextBytes bounds one utterance's text.
	maxListenTextBytes = 64 << 10
	// maxListenSetupMessages bounds the messages read before setupComplete.
	maxListenSetupMessages = 32
	// maxVocabularyTerms is Google's limit; maxVocabularyTermBytes is
	// Dashi's bound on one term.
	maxVocabularyTerms     = 1000
	maxVocabularyTermBytes = 1024
	listenEvidenceEndpoint = "https://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	listenSource           = "https://docs.cloud.google.com/gemini/platform/models/gemini/transcribe-1"
)

// listenFormat is the only frame format Gemini Live takes.
var listenFormat = content.AudioFormat{
	Encoding: "pcm_s16le", SampleRateHz: 16000, Channels: 1,
}

// listenModels are the models Listen streams. gemini-3.5-transcribe-live is
// the previous generation; it behaved the same in a live probe on
// 2026-12-10 and costs more.
var listenModels = []string{"gemini-transcribe-live-1", "gemini-3.5-transcribe-live"}

var listenQualifiedAt = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

// Timings. Tests shorten them; each session copies them when it opens.
var (
	// listenSetupWait caps the wait for setupComplete.
	listenSetupWait = 20 * time.Second
	// listenSettle is how long a connection must stay quiet after its
	// stream end and last final before Listen treats it as having said
	// everything. Gemini sends nothing to confirm a stream end; in live
	// probes the last final came within 0.3 s of it, and open utterances
	// still wait up to listenFinishWait.
	listenSettle = 350 * time.Millisecond
	// listenFinishWait caps the wait for a connection's last final after
	// its stream end.
	listenFinishWait = 15 * time.Second
	// Gemini closes a connection after 10 minutes. From rotateAfter, Listen
	// opens the next connection and moves the audio to it at the next
	// pause; at rotateBy it moves the audio even mid-utterance.
	rotateAfter = 9 * time.Minute
	rotateBy    = 9*time.Minute + 40*time.Second
	// rotateRetry spaces attempts to open the next connection.
	rotateRetry = 5 * time.Second
	// goAwayMargin is moved off a connection before its goAway time ends.
	goAwayMargin = 2 * time.Second
	// writerTick wakes the writer to rotate while no audio arrives.
	writerTick = time.Second
)

// listenTimings is a session's copy of the timings.
type listenTimings struct {
	setupWait, settle, finishWait, rotateAfter, rotateBy, rotateRetry, goAwayMargin, writerTick time.Duration
}

func currentTimings() listenTimings {
	return listenTimings{listenSetupWait, listenSettle, listenFinishWait, rotateAfter, rotateBy,
		rotateRetry, goAwayMargin, writerTick}
}

var errListenClosed = errors.New("listen session closed")

var _ speech.Listener = (*Client)(nil)

// ListenModelInfo returns evidence for the models Listen streams.
func (*Client) ListenModelInfo(name string) (speech.ModelInfo, bool) {
	if !slices.Contains(listenModels, name) {
		return speech.ModelInfo{}, false
	}
	return speech.ModelInfo{
		Recognition: &speech.RecognitionCapabilities{
			Streaming:    model.SupportSupported,
			Diarization:  model.SupportUnsupported,
			FrameFormats: []content.AudioFormat{listenFormat},
		},
		Evidence: model.ModelEvidence{
			Model: name, API: ListenAPI, Endpoint: listenEvidenceEndpoint,
			Owner: "Dashi", Method: model.EvidenceLiveProbe,
			Source: listenSource, QualifiedAt: listenQualifiedAt,
		},
	}, true
}

// Listen opens a Gemini Live transcription session. Gemini's voice
// detection cuts utterances at pauses. Everything in in is checked before
// dialing, and Listen returns once Gemini acknowledges the setup.
//
// Gemini ends a connection after 10 minutes, so a longer session moves to a
// new connection after 9 minutes, at a pause between utterances (or at
// 9 min 40 s, or when Gemini warns it will close, if the speaker never
// pauses). No audio is sent twice, so no text repeats.
func (c *Client) Listen(ctx context.Context, in speech.ListenInput) (speech.ListenSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, fail(speech.ErrorCanceled, err)
	}
	if err := in.Validate(); err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	if !slices.Contains(listenModels, in.Model) {
		return nil, fail(speech.ErrorUnsupported,
			fmt.Errorf("model %q does not stream on Gemini Live", in.Model))
	}
	if in.Prompt != "" {
		return nil, fail(speech.ErrorUnsupported,
			errors.New("prompt is unsupported on Gemini Live; put terms in Vocabulary"))
	}
	if in.Format != listenFormat {
		return nil, fail(speech.ErrorUnsupported,
			errors.New("listen takes only PCM16 little-endian mono at 16 kHz"))
	}
	if in.Language != "" && !validLanguage(in.Language) {
		return nil, fail(speech.ErrorInvalidRequest,
			errors.New("language must be a lowercase two-letter code"))
	}
	if err := validVocabulary(in.Vocabulary); err != nil {
		return nil, fail(speech.ErrorInvalidRequest, err)
	}
	// Gemini Transcribe runs only in the us and eu multi-regions; map the
	// client's location the way the batch client does.
	wire := c.Client
	if loc := realtimewire.VertexLocation(wire); loc != "" {
		region, ok := transcribelocation.MultiRegion(loc)
		if !ok {
			return nil, fail(speech.ErrorUnsupported, fmt.Errorf(
				"Gemini Transcribe Live runs only in the us and eu locations; Location is %q", loc))
		}
		wire = realtimewire.WithVertexLocation(wire, region)
	}
	transcription := map[string]any{}
	if in.Language != "" {
		transcription["languageCodes"] = []string{in.Language}
	}
	if len(in.Vocabulary) > 0 {
		transcription["customVocabulary"] = in.Vocabulary
	}
	timings := currentTimings()
	if c.listenSettle > 0 {
		timings.settle = c.listenSettle
	}
	s := &listenSession{
		wire:    wire,
		ctx:     ctx,
		timings: timings,
		setup: map[string]any{"setup": map[string]any{
			"model":                   realtimewire.GoogleModelName(wire, in.Model),
			"generationConfig":        map[string]any{"responseModalities": []string{"TEXT"}},
			"inputAudioTranscription": transcription,
		}},
		info: speech.ListenInfo{
			Provider: "google", Model: in.Model, Format: listenFormat,
			Origin: content.Origin{Provider: "google", API: ListenAPI, Model: in.Model, Scope: realtimewire.CredentialHash(wire)},
		},
		done:     make(chan struct{}),
		work:     make(chan struct{}, 1),
		room:     make(chan struct{}, 1),
		ending:   make(chan struct{}, 1),
		incoming: make(chan incoming, 64),
	}
	conn, err := s.open(ctx)
	if err != nil {
		return nil, err
	}
	s.current = conn
	s.conns = []*liveConn{conn}
	go s.read(conn)
	stop := context.AfterFunc(ctx, func() {
		s.fail(fail(speech.ErrorCanceled, context.Cause(ctx)))
	})
	s.mu.Lock()
	s.stop = stop
	s.mu.Unlock()
	go s.writeLoop()
	return s, nil
}

func fail(category speech.ErrorCategory, err error) error {
	return &speech.Error{Category: category, Cause: err}
}

func validLanguage(language string) bool {
	if len(language) != 2 {
		return false
	}
	for _, c := range language {
		if c < 'a' || c > 'z' {
			return false
		}
	}
	return true
}

func validVocabulary(terms []string) error {
	if len(terms) > maxVocabularyTerms {
		return fmt.Errorf("vocabulary has %d terms; Gemini takes at most %d",
			len(terms), maxVocabularyTerms)
	}
	for _, t := range terms {
		if strings.TrimSpace(t) == "" || !utf8.ValidString(t) || len(t) > maxVocabularyTermBytes {
			return fmt.Errorf("vocabulary terms must be non-blank UTF-8 of at most %d bytes",
				maxVocabularyTermBytes)
		}
	}
	return nil
}

// speechError turns a realtimewire failure into a *speech.Error. The cause
// is kept only for a provider close, whose reason says what Gemini refused,
// and for a missing API key, which names the variables to set; it never
// holds a credential or audio.
func speechError(ctx context.Context, err error, what string) error {
	if ctx.Err() != nil {
		return fail(speech.ErrorCanceled, ctx.Err())
	}
	var speechErr *speech.Error
	if errors.As(err, &speechErr) {
		return err
	}
	if err == io.EOF {
		return fail(speech.ErrorTransport, fmt.Errorf("%s: Gemini closed the connection", what))
	}
	var r *realtime.Error
	if !errors.As(err, &r) {
		return fail(speech.ErrorTransport, errors.New(what))
	}
	cause := errors.New(what)
	if r.Cause != nil && (strings.HasPrefix(r.Code, "close_") || errors.Is(r.Cause, llm.ErrNoAPIKey)) {
		cause = fmt.Errorf("%s: %w", what, r.Cause)
	}
	category := speech.ErrorCategory(r.Category)
	if reason := fmt.Sprint(r.Cause); category == speech.ErrorProvider &&
		(strings.Contains(reason, "RESOURCE_EXHAUSTED") || strings.Contains(strings.ToLower(reason), "quota")) {
		category = speech.ErrorRateLimited
	}
	return &speech.Error{Category: category, Code: r.Code, Cause: cause}
}

// liveConn is one Gemini Live connection. A session has one, or two while
// it moves to a new one.
type liveConn struct {
	conn   realtime.Connection
	opened time.Time

	// Guarded by listenSession.mu.
	// active marks Gemini's voice detection inside speech.
	active bool
	// speech is the utterance number speech_started reported.
	speech int
	// partial marks interim text shown with no final yet.
	partial bool
	// ended marks the stream end written, at endedAt; quietAt is the later
	// of that and the last message read.
	ended            bool
	endedAt, quietAt time.Time
	// forceAt is when the writer moves off this connection even
	// mid-utterance; goAway marks Gemini's warning that it will close.
	forceAt time.Time
	goAway  bool
	// retired marks the connection closed by the session.
	retired bool
}

type incoming struct {
	conn *liveConn
	b    []byte
	err  error
}

type listenWrite struct {
	pcm    []byte
	finish bool
}

type listenSession struct {
	// wire is the client at the location Listen dials.
	wire    *realtimewire.Client
	ctx     context.Context
	timings listenTimings
	setup   any
	info    speech.ListenInfo
	stop    func() bool // guarded by mu
	// done closes when the session ends for any reason.
	done      chan struct{}
	closeOnce sync.Once
	// work wakes the writer; room wakes a Send waiting for queue space;
	// ending wakes Receive when the writer ends a connection's stream.
	work, room, ending chan struct{}
	incoming           chan incoming

	mu       sync.Mutex
	err      error
	queue    []listenWrite
	queued   int
	finished bool
	finishAt time.Time
	// sentBytes counts audio written to a connection.
	sentBytes int64
	// conns are the open connections, oldest first; current takes audio.
	// next is opened and set up, waiting to take over.
	conns         []*liveConn
	current, next *liveConn
	dialing       bool
	retryAt       time.Time

	// Receive's state, guarded by readMu.
	readMu    sync.Mutex
	events    []speech.ListenEvent
	held      []incoming
	ended     bool
	utterance int
	text      string
	usage     llm.Usage
	reported  bool
	// unreadable marks a usage report Listen could not read; a partial sum
	// would undercount, so none is reported.
	unreadable bool
}

func (s *listenSession) Info() speech.ListenInfo { return s.info }

// open dials a connection and waits for setupComplete.
func (s *listenSession) open(ctx context.Context) (*liveConn, error) {
	conn, err := realtimewire.DialGoogle(ctx, s.wire)
	if err != nil {
		return nil, speechError(ctx, err, "gemini live connect failed")
	}
	c := &liveConn{conn: conn, opened: time.Now()}
	setupCtx, cancel := context.WithTimeout(ctx, s.timings.setupWait)
	defer cancel()
	if err := s.awaitSetup(setupCtx, c); err != nil {
		conn.Close()
		if ctx.Err() == nil && setupCtx.Err() != nil {
			return nil, fail(speech.ErrorTransport,
				fmt.Errorf("no setupComplete within %v", s.timings.setupWait))
		}
		return nil, err
	}
	c.forceAt = c.opened.Add(s.timings.rotateBy)
	return c, nil
}

func (s *listenSession) awaitSetup(ctx context.Context, c *liveConn) error {
	if err := writeJSON(ctx, c.conn, s.setup); err != nil {
		return speechError(ctx, err, "gemini live setup failed")
	}
	for range maxListenSetupMessages {
		b, err := c.conn.Read(ctx)
		if err != nil {
			return speechError(ctx, realtimewire.ReadError(ctx, err), "gemini live setup failed")
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(b, &m) != nil {
			return fail(speech.ErrorProtocol, errors.New("message is not a JSON object"))
		}
		if _, ok := m["setupComplete"]; ok {
			return nil
		}
	}
	return fail(speech.ErrorProtocol,
		fmt.Errorf("no setupComplete among the first %d messages", maxListenSetupMessages))
}

// writeJSON encodes value without HTML escaping and writes it as one
// message.
func writeJSON(ctx context.Context, conn realtime.Connection, value any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fail(speech.ErrorInvalidRequest, err)
	}
	if err := conn.Write(ctx, bytes.TrimSuffix(buf.Bytes(), []byte("\n"))); err != nil {
		return realtimewire.ReadError(ctx, err)
	}
	return nil
}

// read forwards one connection's messages to Receive.
func (s *listenSession) read(c *liveConn) {
	for {
		b, err := c.conn.Read(s.ctx)
		select {
		case s.incoming <- incoming{conn: c, b: b, err: err}:
		case <-s.done:
			return
		}
		if err != nil {
			return
		}
	}
}

// fail ends the session with err unless it already ended, and returns the
// error the session ended with.
func (s *listenSession) fail(err error) error {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	err, stop, conns := s.err, s.stop, slices.Clone(s.conns)
	s.mu.Unlock()
	s.closeOnce.Do(func() {
		close(s.done)
		for _, c := range conns {
			c.conn.Close()
		}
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

// writeLoop writes queued frames in order to the current connection, and
// moves to a new connection when the current one nears Gemini's limit.
// Finish's marker becomes an audioStreamEnd on every open connection.
func (s *listenSession) writeLoop() {
	tick := time.NewTicker(s.timings.writerTick)
	defer tick.Stop()
	for {
		select {
		case <-s.work:
		case <-tick.C:
		case <-s.done:
			return
		}
		for {
			s.rotate(time.Now())
			s.mu.Lock()
			if s.err != nil || len(s.queue) == 0 {
				s.mu.Unlock()
				break
			}
			w, c := s.queue[0], s.current
			var ending []*liveConn
			if w.finish {
				now := time.Now()
				for _, open := range s.conns {
					if !open.ended {
						open.ended, open.endedAt, open.quietAt = true, now, now
						ending = append(ending, open)
					}
				}
			}
			s.mu.Unlock()
			var err error
			if w.finish {
				for _, open := range ending {
					// A failed stream end shows up as a read error.
					writeJSON(s.ctx, open.conn, streamEnd)
				}
				notify(s.ending)
			} else {
				err = writeJSON(s.ctx, c.conn, map[string]any{"realtimeInput": map[string]any{
					"audio": map[string]any{
						"mimeType": "audio/pcm;rate=16000",
						"data":     base64.StdEncoding.EncodeToString(w.pcm),
					},
				}})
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
				s.fail(speechError(s.ctx, err, "audio write failed"))
				return
			}
		}
	}
}

var streamEnd = map[string]any{"realtimeInput": map[string]any{"audioStreamEnd": true}}

// rotate starts opening the next connection once the current one is old or
// warned, and moves the audio to it at a pause, or at once when the current
// one must be left. The old connection gets a stream end, which makes
// Gemini settle the utterance in progress; Receive delivers the rest of its
// events before the new connection's.
func (s *listenSession) rotate(now time.Time) {
	s.mu.Lock()
	c := s.current
	if s.err != nil || s.finished || c == nil ||
		(now.Before(c.opened.Add(s.timings.rotateAfter)) && !c.goAway) {
		s.mu.Unlock()
		return
	}
	if s.next == nil {
		if !s.dialing && !now.Before(s.retryAt) {
			s.dialing = true
			go s.dialNext()
		}
		s.mu.Unlock()
		return
	}
	if c.active && now.Before(c.forceAt) {
		s.mu.Unlock()
		return
	}
	s.current, s.next = s.next, nil
	c.ended, c.endedAt, c.quietAt = true, now, now
	s.mu.Unlock()
	writeJSON(s.ctx, c.conn, streamEnd)
	notify(s.ending)
}

func (s *listenSession) dialNext() {
	c, err := s.open(s.ctx)
	s.mu.Lock()
	s.dialing = false
	if err != nil || s.err != nil || s.finished {
		s.retryAt = time.Now().Add(s.timings.rotateRetry)
		s.mu.Unlock()
		if c != nil {
			c.conn.Close()
		}
		return
	}
	s.next = c
	s.conns = append(s.conns, c)
	s.mu.Unlock()
	go s.read(c)
	notify(s.work)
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
		err := s.err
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
		wake, err := s.settle(time.Now())
		if err != nil {
			return speech.ListenEvent{}, s.fail(err)
		}
		if len(s.events) > 0 {
			continue
		}
		var timer <-chan time.Time
		var t *time.Timer
		if !wake.IsZero() {
			t = time.NewTimer(time.Until(wake))
			timer = t.C
		}
		select {
		case in := <-s.incoming:
			err = s.handle(in)
		case <-timer:
		case <-s.ending:
		case <-s.done:
		case <-ctx.Done():
			err = fail(speech.ErrorCanceled, ctx.Err())
		}
		if t != nil {
			t.Stop()
		}
		if err != nil {
			return speech.ListenEvent{}, s.fail(err)
		}
	}
}

// settle retires the oldest connections that have said everything, then
// queues usage and done once Finish has retired them all. It returns when
// to look again.
func (s *listenSession) settle(now time.Time) (time.Time, error) {
	for {
		s.mu.Lock()
		if len(s.conns) == 0 {
			finished := s.finished
			s.mu.Unlock()
			if !finished {
				return time.Time{}, fail(speech.ErrorProtocol, errors.New("no connection left"))
			}
			s.queueEnd()
			return time.Time{}, nil
		}
		c := s.conns[0]
		if !c.ended {
			s.mu.Unlock()
			return time.Time{}, nil
		}
		quiet := c.quietAt.Add(s.timings.settle)
		giveUp := c.endedAt.Add(s.timings.finishWait)
		drained := !c.active && !c.partial && !now.Before(quiet)
		s.mu.Unlock()
		if !drained && now.Before(giveUp) {
			if c.active || c.partial {
				return giveUp, nil
			}
			return quiet, nil
		}
		// After finishWait an utterance still open becomes a failed
		// final rather than an error: the rest of the session stands.
		if err := s.retire(c); err != nil {
			return time.Time{}, err
		}
	}
}

func (s *listenSession) queueEnd() {
	s.mu.Lock()
	sent := s.sentBytes
	s.mu.Unlock()
	var provider *llm.Usage
	if s.reported && !s.unreadable {
		provider = s.usage.Clone()
	}
	s.events = append(s.events,
		speech.ListenEvent{Kind: speech.ListenEventUsage, Usage: &speech.ListenUsage{
			AudioSeconds:   float64(sent) / listenBytesPerSecond,
			ProviderTokens: provider,
		}},
		speech.ListenEvent{Kind: speech.ListenEventDone})
}

// retire closes c, the oldest connection. It stops speech c left started,
// settles an utterance c left open as a failed final that keeps the last
// partial text, then handles the messages held for the next one.
func (s *listenSession) retire(c *liveConn) error {
	s.mu.Lock()
	c.retired = true
	s.conns = slices.DeleteFunc(s.conns, func(o *liveConn) bool { return o == c })
	if s.current == c {
		s.current = nil
	}
	partial, active, speaking := c.partial, c.active, c.speech
	c.partial, c.active = false, false
	s.mu.Unlock()
	c.conn.Close()
	if active {
		s.events = append(s.events, speech.ListenEvent{
			Kind: speech.ListenEventSpeechStopped, Utterance: speaking})
	}
	if partial {
		s.events = append(s.events, speech.ListenEvent{
			Kind: speech.ListenEventFinal, Utterance: s.utterance, Text: s.text, Failed: true})
		s.utterance++
		s.text = ""
	}
	held := s.held
	s.held = nil
	for i, in := range held {
		if err := s.handle(in); err != nil {
			s.held = append(held[i+1:], s.held...)
			return err
		}
	}
	return nil
}

// handle applies one message from a connection. Messages from a newer
// connection wait until the older ones are retired, so text keeps the order
// the audio was spoken in.
func (s *listenSession) handle(in incoming) error {
	s.mu.Lock()
	if in.conn.retired {
		s.mu.Unlock()
		return nil
	}
	if in.err != nil && in.conn == s.next {
		// The next connection failed before taking audio: drop it and let
		// the writer open another.
		s.next = nil
		in.conn.retired = true
		s.conns = slices.DeleteFunc(s.conns, func(o *liveConn) bool { return o == in.conn })
		s.retryAt = time.Now().Add(s.timings.rotateRetry)
		s.mu.Unlock()
		in.conn.conn.Close()
		return nil
	}
	if s.conns[0] != in.conn {
		s.mu.Unlock()
		s.held = append(s.held, in)
		return nil
	}
	c := in.conn
	c.quietAt = time.Now()
	s.mu.Unlock()
	if in.err != nil {
		return s.lost(c, in.err)
	}
	var m struct {
		ServerContent *struct {
			InterimInputTranscription *struct {
				Text string `json:"text"`
			} `json:"interimInputTranscription"`
			InputTranscription *struct {
				Text string `json:"text"`
			} `json:"inputTranscription"`
		} `json:"serverContent"`
		VoiceActivity *struct {
			Type string `json:"type"`
		} `json:"voiceActivity"`
		UsageMetadata map[string]any `json:"usageMetadata"`
		GoAway        *struct {
			TimeLeft string `json:"timeLeft"`
		} `json:"goAway"`
	}
	if json.Unmarshal(in.b, &m) != nil {
		return fail(speech.ErrorProtocol, errors.New("message is not a JSON object"))
	}
	if m.VoiceActivity != nil && m.VoiceActivity.Type == "ACTIVITY_START" {
		s.mu.Lock()
		c.active, c.speech = true, s.utterance
		s.mu.Unlock()
		s.events = append(s.events, speech.ListenEvent{
			Kind: speech.ListenEventSpeechStarted, Utterance: s.utterance})
	}
	if sc := m.ServerContent; sc != nil {
		if t := sc.InterimInputTranscription; t != nil {
			if err := s.partial(c, t.Text); err != nil {
				return err
			}
		}
		if t := sc.InputTranscription; t != nil {
			if err := s.final(c, t.Text); err != nil {
				return err
			}
		}
	}
	if m.UsageMetadata != nil {
		u, err := realtimewire.GoogleUsage(m.UsageMetadata)
		if err != nil || u == nil || s.usage.Add(u) != nil {
			s.unreadable = true
		}
		s.reported = true
	}
	if m.VoiceActivity != nil && m.VoiceActivity.Type == "ACTIVITY_END" {
		s.mu.Lock()
		c.active = false
		n := c.speech
		s.mu.Unlock()
		s.events = append(s.events, speech.ListenEvent{
			Kind: speech.ListenEventSpeechStopped, Utterance: n})
	}
	if m.GoAway != nil {
		left, err := time.ParseDuration(m.GoAway.TimeLeft)
		if err != nil || left < 0 {
			left = 0
		}
		s.mu.Lock()
		c.goAway = true
		c.forceAt = minTime(c.forceAt, time.Now().Add(left-s.timings.goAwayMargin))
		s.mu.Unlock()
		notify(s.work)
	}
	return nil
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// lost handles a connection's read error. A connection whose stream has
// ended is retired, an open utterance becoming a failed final; the
// connection taking audio failing ends the session.
func (s *listenSession) lost(c *liveConn, err error) error {
	s.mu.Lock()
	ended := c.ended
	s.mu.Unlock()
	if ended {
		return s.retire(c)
	}
	err = speechError(s.ctx, realtimewire.ReadError(s.ctx, err), "gemini live connection lost")
	var speechErr *speech.Error
	if time.Since(c.opened) >= s.timings.rotateAfter && errors.As(err, &speechErr) {
		wrapped := *speechErr
		wrapped.Cause = fmt.Errorf("%w (Gemini's 10 minute connection limit; no next connection opened)", speechErr.Cause)
		return &wrapped
	}
	return err
}

// partial shows interim text for the utterance in progress. Gemini repeats
// unchanged text; Listen drops the repeats.
func (s *listenSession) partial(c *liveConn, text string) error {
	text = strings.TrimSpace(text)
	if len(text) > maxListenTextBytes {
		return fail(speech.ErrorProtocol, errors.New("utterance text exceeds 64 KiB"))
	}
	if text == "" || text == s.text {
		return nil
	}
	s.text = text
	s.mu.Lock()
	c.partial = true
	s.mu.Unlock()
	s.events = append(s.events, speech.ListenEvent{
		Kind: speech.ListenEventPartial, Utterance: s.utterance, Text: text})
	return nil
}

// final settles the utterance in progress. An empty final with no partial
// shown is not an utterance.
func (s *listenSession) final(c *liveConn, text string) error {
	text = strings.TrimSpace(text)
	if len(text) > maxListenTextBytes {
		return fail(speech.ErrorProtocol, errors.New("utterance text exceeds 64 KiB"))
	}
	s.mu.Lock()
	shown := c.partial
	c.partial = false
	s.mu.Unlock()
	if text == "" && !shown {
		return nil
	}
	s.events = append(s.events, speech.ListenEvent{
		Kind: speech.ListenEventFinal, Utterance: s.utterance, Text: text})
	s.utterance++
	s.text = ""
	return nil
}
