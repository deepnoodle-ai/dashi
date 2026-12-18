package live

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/deepnoodle-ai/dashi/internal/realtimewire"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/realtime"
)

type pendingKind int

const (
	pendingClientDelegation pendingKind = iota + 1
	pendingResponsesFunction
)

type pendingCall struct {
	name       string
	kind       pendingKind
	responseID string
}

type session struct {
	conn                  realtime.Connection
	info                  realtime.SessionInfo
	mode                  DelegationType
	mu                    sync.Mutex
	readMu                sync.Mutex
	writeSem              chan struct{}
	pending               map[string]pendingCall
	seen                  map[string]bool
	allowed               map[string]bool
	events                []realtime.Event
	responseID            string
	responseOpen          bool
	responseRequested     bool
	queuedAfterResponse   bool
	queuedAfterResponseID string
	nextEventID           int
	started               bool
	eof                   bool
	closed                bool
	stop                  func() bool
}

func newSession(ctx context.Context, conn realtime.Connection, info realtime.SessionInfo, mode DelegationType, allowed map[string]bool) *session {
	s := &session{
		conn:     conn,
		info:     info,
		mode:     mode,
		writeSem: make(chan struct{}, 1),
		pending:  map[string]pendingCall{},
		seen:     map[string]bool{},
		allowed:  allowed,
	}
	s.stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
	return s
}

func (s *session) Info() realtime.SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

func (s *session) Close() error {
	s.mu.Lock()
	alreadyClosed := s.closed
	sendClose := s.started && !s.eof
	s.closed = true
	s.events = nil // A closed session yields ErrClosed, not queued events.
	s.mu.Unlock()
	if alreadyClosed {
		return nil
	}
	if sendClose {
		deadline := time.Now().Add(closeWriteTimeout)
		timer := time.NewTimer(closeWriteTimeout)
		select {
		case s.writeSem <- struct{}{}:
			timer.Stop()
			if time.Until(deadline) > 0 {
				ctx, cancel := context.WithDeadline(context.Background(), deadline)
				_ = s.write(ctx, map[string]any{"type": "session.close"})
				cancel()
			}
			<-s.writeSem
		case <-timer.C:
		}
	}
	if s.stop != nil {
		s.stop()
	}
	return s.conn.Close()
}

func (s *session) setup(ctx context.Context, start map[string]any) error {
	if err := s.write(ctx, start); err != nil {
		_ = s.Close()
		return err
	}
	for i := 0; i < 32; i++ {
		m, err := s.read(ctx)
		if err != nil {
			_ = s.Close()
			return err
		}
		switch str(m, "type") {
		case "session.started":
			if sess := object(m, "session"); sess != nil {
				if id := str(sess, "id"); id != "" {
					if len(id) > 256 {
						_ = s.Close()
						return realtime.Failf(realtime.ErrorProtocol, "session id is %d bytes", len(id))
					}
					s.info.SessionID = id
				}
				if model := str(sess, "model"); model != "" {
					if len(model) > 256 {
						_ = s.Close()
						return realtime.Failf(realtime.ErrorProtocol, "model is %d bytes", len(model))
					}
					s.info.Model = model
				}
				if format := object(object(sess, "audio"), "format"); format != nil {
					rate, ok := format["rate"].(float64)
					if str(format, "type") != "audio/pcm" || !ok || rate != float64(s.info.InputFormat.SampleRateHz) {
						_ = s.Close()
						return realtime.Fail(realtime.ErrorUnsupported)
					}
				}
			}
			s.started = true
			return nil
		case "error":
			_ = s.Close()
			return &realtime.Error{
				Category: realtime.ErrorProvider,
				Code:     providerErrorCode(m),
				Cause:    providerErrorCause(m),
			}
		case "session.closed":
			_ = s.Close()
			reason := str(m, "reason")
			if reason != "" {
				return &realtime.Error{
					Category: realtime.ErrorProvider,
					Code:     truncate(reason, 128),
					Cause:    fmt.Errorf("session closed before session.started (%s)", clip(reason)),
				}
			}
			return realtime.Failf(realtime.ErrorProvider, "session closed before session.started")
		}
		if _, ok := m["error"]; ok {
			_ = s.Close()
			return &realtime.Error{
				Category: realtime.ErrorProvider,
				Code:     providerErrorCode(m),
				Cause:    providerErrorCause(m),
			}
		}
	}
	_ = s.Close()
	return realtime.Failf(realtime.ErrorProtocol, "no %q among the first 32 messages", "session.started")
}

func (s *session) Send(ctx context.Context, c realtime.Command) error {
	if ctx.Err() != nil {
		return realtime.Fail(realtime.ErrorCanceled)
	}
	select {
	case s.writeSem <- struct{}{}:
	case <-ctx.Done():
		return realtime.Fail(realtime.ErrorCanceled)
	}
	defer func() { <-s.writeSem }()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.eof {
		return realtime.ErrClosed
	}
	if ctx.Err() != nil {
		return realtime.Fail(realtime.ErrorCanceled)
	}
	if err := c.Validate(s.info.InputFormat); err != nil {
		return err
	}

	var wire any
	var deletePendingID string
	var setRequested bool

	switch c.Kind {
	case realtime.CommandAudio:
		wire = map[string]any{
			"type":  "session.input_audio.append",
			"audio": base64.StdEncoding.EncodeToString(c.Audio.Data),
		}
	case realtime.CommandText:
		// OpenAI requires delegation_id to be present (null for session-wide context).
		wire = map[string]any{
			"type":          "session.thinking.append",
			"event_id":      s.allocEventID(),
			"delegation_id": nil,
			"content":       c.Text,
		}
	case realtime.CommandToolResult:
		p, ok := s.pending[c.ToolResult.CallID]
		if !ok || p.name != c.ToolResult.Name {
			return realtime.Fail(realtime.ErrorInvalidRequest)
		}
		switch p.kind {
		case pendingClientDelegation:
			eventType, contentText, keepPending, err := decodeClientDelegationResult(c.ToolResult.Output)
			if err != nil {
				return err
			}
			wire = map[string]any{
				"type":          eventType,
				"event_id":      s.allocEventID(),
				"delegation_id": c.ToolResult.CallID,
				"content":       contentText,
			}
			if !keepPending {
				deletePendingID = c.ToolResult.CallID
			}
		case pendingResponsesFunction:
			wire = map[string]any{
				"type":     "response.item.create",
				"event_id": s.allocEventID(),
				"item": map[string]any{
					"type":    "function_call_output",
					"call_id": c.ToolResult.CallID,
					"output":  string(c.ToolResult.Output),
				},
			}
			deletePendingID = c.ToolResult.CallID
		default:
			return realtime.Fail(realtime.ErrorInvalidRequest)
		}
	case realtime.CommandRespond:
		if s.mode != DelegationTypeResponses {
			return realtime.Failf(realtime.ErrorUnsupported, "CommandRespond requires Responses delegation")
		}
		if len(s.pending) != 0 || s.responseRequested {
			return realtime.Fail(realtime.ErrorInvalidRequest)
		}
		wire = map[string]any{
			"type":     "response.create",
			"event_id": s.allocEventID(),
		}
		setRequested = true
	case realtime.CommandVideo:
		return realtime.Failf(realtime.ErrorUnsupported, "OpenAI GPT-Live over WebSockets does not accept video frames (video requires WebRTC)")
	case realtime.CommandAudioEnd:
		return realtime.Failf(realtime.ErrorUnsupported, "OpenAI GPT-Live expects continuous audio; do not send audio end")
	case realtime.CommandInterrupt:
		return realtime.Failf(realtime.ErrorUnsupported, "OpenAI GPT-Live handles full-duplex interruption automatically")
	default:
		return realtime.Fail(realtime.ErrorUnsupported)
	}

	if setRequested {
		// Set before releasing s.mu so a fast response.created handled by
		// Receive clears it instead of being overwritten after write returns.
		s.responseRequested = true
		s.queuedAfterResponse = s.responseOpen
		if s.responseOpen {
			s.queuedAfterResponseID = s.responseID
		} else {
			s.queuedAfterResponseID = ""
		}
	}
	s.mu.Unlock()
	err := s.write(ctx, wire)
	s.mu.Lock()
	if err != nil {
		s.closed = true
		s.events = nil
		if s.stop != nil {
			s.stop()
		}
		_ = s.conn.Close()
		return err
	}
	if deletePendingID != "" {
		delete(s.pending, deletePendingID)
	}
	return nil
}

func (s *session) Receive(ctx context.Context) (realtime.Event, error) {
	if ctx.Err() != nil {
		return realtime.Event{}, realtime.Fail(realtime.ErrorCanceled)
	}
	s.readMu.Lock()
	defer s.readMu.Unlock()
	for {
		s.mu.Lock()
		if len(s.events) > 0 {
			ev := s.events[0]
			s.events[0] = realtime.Event{}
			s.events = s.events[1:]
			s.mu.Unlock()
			return ev, nil
		}
		closed := s.closed
		eof := s.eof
		s.mu.Unlock()
		if closed {
			return realtime.Event{}, realtime.ErrClosed
		}
		if eof {
			_ = s.Close()
			return realtime.Event{}, io.EOF
		}
		if ctx.Err() != nil {
			return realtime.Event{}, realtime.Fail(realtime.ErrorCanceled)
		}
		m, err := s.read(ctx)
		if err != nil {
			_ = s.Close()
			return realtime.Event{}, err
		}
		s.mu.Lock()
		err = s.handleEvent(m)
		s.mu.Unlock()
		if err != nil {
			_ = s.Close()
			return realtime.Event{}, err
		}
	}
}

func (s *session) handleEvent(m map[string]any) error {
	eventID := str(m, "event_id")
	switch str(m, "type") {
	case "session.output_audio.delta":
		return s.handleOutputAudio(str(m, "delta"), eventID)
	case "session.input_transcript.delta":
		return s.handleTranscript(str(m, "delta"), realtime.SpeakerUser, eventID)
	case "session.output_transcript.delta":
		return s.handleTranscript(str(m, "delta"), realtime.SpeakerAssistant, eventID)
	case "session.delegation.created":
		return s.handleDelegationCreated(m, eventID)
	case "response.event":
		return s.handleResponseEvent(m, eventID)
	case "error":
		s.responseRequested = false
		s.queuedAfterResponse = false
		s.queuedAfterResponseID = ""
		return s.enqueue(realtime.Event{
			Kind: realtime.EventError,
			ID:   eventID,
			Error: &realtime.Error{
				Category: realtime.ErrorProvider,
				Code:     providerErrorCode(m),
				Cause:    providerErrorCause(m),
			},
		})
	case "session.closed":
		if s.responseOpen {
			id := s.responseID
			s.responseOpen = false
			s.responseID = ""
			if err := s.enqueue(realtime.Event{
				Kind:       realtime.EventResponseCompleted,
				ID:         eventID,
				ResponseID: id,
			}); err != nil {
				return err
			}
		}
		s.eof = true
		return nil
	default:
		// Ignore informational events (session.updated, session.usage.updated,
		// append/mute acks, standby pause/resume, or future event types).
		return nil
	}
}

func (s *session) handleOutputAudio(data, eventID string) error {
	if data == "" {
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil || len(b) == 0 || len(b)%2 != 0 {
		return realtime.Failf(realtime.ErrorProtocol, "audio chunk of %d bytes (decode error %v)", len(b), err)
	}
	for len(b) > 0 {
		n := min(len(b), realtime.MaxAudioBytes)
		if err := s.enqueue(realtime.Event{
			Kind: realtime.EventAudio,
			ID:   eventID,
			Audio: &realtime.AudioFrame{
				Data:   b[:n],
				Format: s.info.OutputFormat,
			},
		}); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

func (s *session) handleTranscript(text string, speaker realtime.Speaker, eventID string) error {
	if text == "" {
		return nil
	}
	if len(text) > realtime.MaxToolBytes {
		return realtime.Failf(realtime.ErrorProtocol, "transcript is %d bytes", len(text))
	}
	return s.enqueue(realtime.Event{
		Kind: realtime.EventTranscript,
		ID:   eventID,
		Transcript: &realtime.Transcript{
			Speaker: speaker,
			Text:    text,
			Mode:    realtime.TranscriptModeDelta,
			Final:   false,
		},
	})
}

func (s *session) handleDelegationCreated(m map[string]any, eventID string) error {
	del := object(m, "delegation")
	if del == nil {
		return nil
	}
	target := str(del, "target")
	if target != "client" {
		// Responses delegation work arrives through response.event envelopes.
		return nil
	}
	if s.mode != DelegationTypeClient {
		return realtime.Failf(realtime.ErrorProtocol, "received client delegation in %s mode", s.mode)
	}
	id := str(del, "id")
	if id == "" || len(id) > 256 {
		return realtime.Failf(realtime.ErrorProtocol, "invalid client delegation id %q", clip(id))
	}
	if s.seen[id] {
		return nil
	}
	if len(s.pending) >= realtime.MaxPendingTools || len(s.seen) >= 4096 {
		return realtime.Failf(realtime.ErrorProtocol, "too many tool calls (%d pending, %d seen)", len(s.pending), len(s.seen))
	}
	argsMap := map[string]any{"target": "client"}
	if offset, ok := m["offset_ms"].(float64); ok && offset >= 0 {
		argsMap["offset_ms"] = int64(offset)
	}
	argsBytes, err := json.Marshal(argsMap)
	if err != nil {
		return realtime.Failf(realtime.ErrorProtocol, "marshal delegation arguments: %v", err)
	}
	s.pending[id] = pendingCall{
		name: ClientDelegationToolName,
		kind: pendingClientDelegation,
	}
	s.seen[id] = true
	return s.enqueue(realtime.Event{
		Kind:   realtime.EventToolCall,
		ID:     eventID,
		ItemID: id,
		ToolCall: &realtime.ToolCall{
			ID:        id,
			Name:      ClientDelegationToolName,
			Arguments: argsBytes,
		},
	})
}

func (s *session) handleResponseEvent(m map[string]any, outerEventID string) error {
	nested := object(m, "event")
	if nested == nil {
		return nil
	}
	delegationID := str(m, "delegation_id")
	switch str(nested, "type") {
	case "response.created":
		resp := object(nested, "response")
		respID := str(resp, "id")
		if len(respID) > 256 {
			return realtime.Failf(realtime.ErrorProtocol, "response id is %d bytes", len(respID))
		}
		s.responseID = respID
		s.responseOpen = true
		s.responseRequested = false
		s.queuedAfterResponse = false
		s.queuedAfterResponseID = ""
		return s.enqueue(realtime.Event{
			Kind:       realtime.EventResponseStarted,
			ID:         outerEventID,
			ResponseID: respID,
			ItemID:     delegationID,
		})

	case "response.output_item.done":
		item := object(nested, "item")
		if item == nil || str(item, "type") != "function_call" {
			return nil
		}
		callID := str(item, "call_id")
		name := str(item, "name")
		itemID := str(item, "id")
		if itemID == "" {
			itemID = callID
		}
		if callID == "" || len(callID) > 256 || name == "" || !s.allowed[name] {
			return realtime.Failf(realtime.ErrorProtocol, "tool call %q to %q is not one of the session's tools", clip(callID), clip(name))
		}
		if s.seen[callID] {
			return nil
		}
		if len(s.pending) >= realtime.MaxPendingTools || len(s.seen) >= 4096 {
			return realtime.Failf(realtime.ErrorProtocol, "too many tool calls (%d pending, %d seen)", len(s.pending), len(s.seen))
		}
		argsBytes, err := encodeToolArguments(item["arguments"])
		if err != nil {
			return realtime.Failf(realtime.ErrorProtocol, "tool call %q to %q has arguments that are not a JSON object (%d bytes)", clip(callID), clip(name), len(argsBytes))
		}
		s.pending[callID] = pendingCall{
			name:       name,
			kind:       pendingResponsesFunction,
			responseID: s.responseID,
		}
		s.seen[callID] = true
		return s.enqueue(realtime.Event{
			Kind:       realtime.EventToolCall,
			ID:         outerEventID,
			ResponseID: s.responseID,
			ItemID:     itemID,
			ToolCall: &realtime.ToolCall{
				ID:        callID,
				Name:      name,
				Arguments: argsBytes,
			},
		})

	case "response.completed", "response.incomplete":
		resp := object(nested, "response")
		respID := str(resp, "id")
		if respID == "" {
			respID = s.responseID
		}
		if respID == s.responseID {
			s.responseOpen = false
		}
		if s.queuedAfterResponse && respID == s.queuedAfterResponseID {
			// A continuation response.create queued while this response was
			// still open waits for completion; keep responseRequested set until
			// the next response.created arrives.
			s.queuedAfterResponse = false
			s.queuedAfterResponseID = ""
		} else {
			s.responseRequested = false
			s.queuedAfterResponse = false
			s.queuedAfterResponseID = ""
		}
		if usageObj := object(resp, "usage"); usageObj != nil {
			u, err := parseResponsesUsage(usageObj)
			if err != nil {
				return err
			}
			if u != nil {
				if err := s.enqueue(realtime.Event{
					Kind:       realtime.EventUsage,
					ID:         outerEventID,
					ResponseID: respID,
					ItemID:     delegationID,
					Usage:      u,
				}); err != nil {
					return err
				}
			}
		}
		return s.enqueue(realtime.Event{
			Kind:       realtime.EventResponseCompleted,
			ID:         outerEventID,
			ResponseID: respID,
			ItemID:     delegationID,
		})

	case "response.failed":
		resp := object(nested, "response")
		respID := str(resp, "id")
		if respID == "" {
			respID = s.responseID
		}
		s.responseRequested = false
		s.queuedAfterResponse = false
		s.queuedAfterResponseID = ""
		if respID == s.responseID {
			s.responseOpen = false
		}
		if err := s.cancelResponseTools(respID); err != nil {
			return err
		}
		if _, hasErr := resp["error"]; hasErr && resp["error"] != nil {
			if err := s.enqueue(realtime.Event{
				Kind:       realtime.EventError,
				ID:         outerEventID,
				ResponseID: respID,
				ItemID:     delegationID,
				Error: &realtime.Error{
					Category: realtime.ErrorProvider,
					Code:     providerErrorCode(resp),
					Cause:    providerErrorCause(resp),
				},
			}); err != nil {
				return err
			}
		}
		return s.enqueue(realtime.Event{
			Kind:       realtime.EventResponseCompleted,
			ID:         outerEventID,
			ResponseID: respID,
			ItemID:     delegationID,
		})

	case "response.cancelled", "response.canceled":
		resp := object(nested, "response")
		respID := str(resp, "id")
		if respID == "" {
			respID = s.responseID
		}
		s.responseRequested = false
		s.queuedAfterResponse = false
		s.queuedAfterResponseID = ""
		if respID == s.responseID {
			s.responseOpen = false
		}
		if err := s.cancelResponseTools(respID); err != nil {
			return err
		}
		return s.enqueue(realtime.Event{
			Kind:       realtime.EventResponseCompleted,
			ID:         outerEventID,
			ResponseID: respID,
			ItemID:     delegationID,
		})

	default:
		return nil
	}
}

func (s *session) cancelResponseTools(responseID string) error {
	if responseID == "" {
		return nil
	}
	var ids []string
	for id, p := range s.pending {
		if p.kind == pendingResponsesFunction && p.responseID == responseID {
			ids = append(ids, id)
			delete(s.pending, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	return s.enqueue(realtime.Event{
		Kind:            realtime.EventToolCanceled,
		ResponseID:      responseID,
		CanceledCallIDs: ids,
	})
}

func (s *session) enqueue(ev realtime.Event) error {
	if len(s.events) >= 128 {
		return realtime.Failf(realtime.ErrorProtocol, "more than 128 events queued")
	}
	s.events = append(s.events, ev)
	return nil
}

func (s *session) allocEventID() string {
	s.nextEventID++
	return fmt.Sprintf("evt_%d", s.nextEventID)
}

func (s *session) write(ctx context.Context, value any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return realtime.Fail(realtime.ErrorInvalidRequest)
	}
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if len(b) > realtime.MaxMessageBytes {
		return realtime.Failf(realtime.ErrorInvalidRequest, "message is %d bytes, over the limit of %d", len(b), realtime.MaxMessageBytes)
	}
	if err := s.conn.Write(ctx, b); err != nil {
		return realtimewire.ReadError(ctx, err)
	}
	return nil
}

func (s *session) read(ctx context.Context) (map[string]any, error) {
	b, err := s.conn.Read(ctx)
	if err != nil {
		return nil, realtimewire.ReadError(ctx, err)
	}
	if len(b) > realtime.MaxMessageBytes {
		return nil, realtime.Failf(realtime.ErrorProtocol, "message is %d bytes", len(b))
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil, realtime.Failf(realtime.ErrorProtocol, "message is not a JSON object")
	}
	return m, nil
}

// decodeClientDelegationResult turns a validated ToolResult JSON object into
// one of GPT-Live's three context-append events.
//
// By default (mode omitted or "commentary") it sends session.commentary.append
// so GPT-Live speaks the result and marks the delegation complete. Setting
// "mode": "thinking" sends session.thinking.append (allowing empty "content" to
// suppress an automatic acknowledgement) and keeps the delegation pending for a
// subsequent spoken result. Setting "mode": "instructions" sends
// session.instructions.append and completes the delegation. When a string
// "content" field is present it is sent directly; otherwise the full JSON
// object is sent as the content text.
func decodeClientDelegationResult(raw json.RawMessage) (eventType, contentText string, keepPending bool, err error) {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return "", "", false, realtime.Fail(realtime.ErrorInvalidRequest)
	}
	mode := ""
	if v, ok := obj["mode"]; ok {
		s, ok := v.(string)
		if !ok {
			return "", "", false, realtime.Failf(realtime.ErrorInvalidRequest, "delegation result mode must be a string")
		}
		mode = s
	}
	switch mode {
	case "", "commentary":
		eventType = "session.commentary.append"
	case "thinking":
		eventType = "session.thinking.append"
		keepPending = true
	case "instructions":
		eventType = "session.instructions.append"
	default:
		return "", "", false, realtime.Failf(realtime.ErrorInvalidRequest, "unknown delegation result mode %q", mode)
	}
	if rawContent, hasContent := obj["content"]; hasContent {
		if text, ok := rawContent.(string); ok {
			contentText = text
		} else if mode != "" {
			return "", "", false, realtime.Failf(realtime.ErrorInvalidRequest, "delegation result content must be a string")
		} else {
			contentText = string(raw)
		}
	} else if mode == "thinking" && len(obj) == 1 {
		contentText = ""
	} else {
		contentText = string(raw)
	}
	if contentText == "" && mode != "thinking" {
		return "", "", false, realtime.Failf(realtime.ErrorInvalidRequest, "delegation result content must not be empty")
	}
	return eventType, contentText, keepPending, nil
}

func encodeToolArguments(args any) ([]byte, error) {
	var b []byte
	var err error
	if raw, ok := args.(string); ok {
		b = []byte(raw)
	} else {
		b, err = json.Marshal(args)
		if err != nil {
			return nil, err
		}
	}
	var obj map[string]any
	if len(b) > realtime.MaxToolBytes || json.Unmarshal(b, &obj) != nil || obj == nil {
		return b, errors.New("arguments must be a JSON object")
	}
	return b, nil
}

func parseResponsesUsage(m map[string]any) (*llm.Usage, error) {
	const maxTokens = 1e9
	in, inOK := m["input_tokens"].(float64)
	out, outOK := m["output_tokens"].(float64)
	if !inOK || !outOK {
		return nil, nil
	}
	if in < 0 || in > maxTokens || in != float64(int(in)) ||
		out < 0 || out > maxTokens || out != float64(int(out)) {
		return nil, realtime.Failf(realtime.ErrorProtocol, "invalid response usage counters")
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, realtime.Failf(realtime.ErrorProtocol, "encode response usage: %v", err)
	}
	var u llm.Usage
	if err := json.Unmarshal(raw, &u); err != nil {
		return nil, realtime.Failf(realtime.ErrorProtocol, "decode response usage: %v", err)
	}
	if err := u.Validate(); err != nil {
		return nil, realtime.Failf(realtime.ErrorProtocol, "invalid response usage: %v", err)
	}
	return &u, nil
}

func str(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}

func object(m map[string]any, k string) map[string]any {
	v, _ := m[k].(map[string]any)
	return v
}

func providerErrorCode(m map[string]any) string {
	e := object(m, "error")
	for _, k := range []string{"code", "type", "status"} {
		if code := str(e, k); code != "" {
			return truncate(code, 128)
		}
	}
	return ""
}

func providerErrorCause(m map[string]any) error {
	message := str(object(m, "error"), "message")
	if message == "" {
		message, _ = m["error"].(string)
	}
	if message == "" {
		return nil
	}
	return errors.New(truncate(message, 1024))
}

func clip(v string) string {
	if len(v) > 64 {
		return truncate(v, 64) + "…"
	}
	return v
}

func truncate(v string, n int) string {
	if len(v) <= n {
		return v
	}
	for n > 0 && !utf8.RuneStart(v[n]) {
		n--
	}
	return v[:n]
}
