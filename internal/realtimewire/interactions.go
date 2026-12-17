package realtimewire

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/deepnoodle-ai/dashi/realtime"
)

// DefaultLiveInteractionsEndpoint is Google's Live Interactions WebSocket
// endpoint for gemini-live-duplex-1 (and gemini-live-1).
const DefaultLiveInteractionsEndpoint = "wss://generativelanguage.googleapis.com/v1beta/interactions/live"

func isLiveInteractionsModel(model string) bool {
	return model == "gemini-live-duplex-1"
}

func buildInteractionsCreate(model string, in realtime.Config) map[string]any {
	voice := in.Voice
	if voice == "" {
		voice = "Kore"
	}
	body := map[string]any{
		"event_type": "interaction.create",
		"model":      model,
		"store":      false,
		"generation_config": map[string]any{
			"speech_config": []any{map[string]any{"voice": voice}},
			"audio_config": map[string]any{
				"input_stream": "audio/pcm;rate=16000",
			},
		},
	}
	if in.Instructions != "" {
		body["system_instruction"] = in.Instructions
	}
	if len(in.Tools) > 0 {
		tools := make([]any, 0, len(in.Tools))
		for _, t := range in.Tools {
			tools = append(tools, map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Schema,
			})
		}
		body["tools"] = tools
	}
	if len(in.History) > 0 {
		steps := make([]any, 0, len(in.History))
		for _, h := range in.History {
			stepType := "user_input"
			if h.Speaker == realtime.SpeakerAssistant {
				stepType = "model_output"
			}
			steps = append(steps, map[string]any{
				"type":    stepType,
				"content": []any{map[string]any{"type": "text", "text": h.Text}},
			})
		}
		body["input"] = steps
		body["input_mode"] = "silent"
	}
	return body
}

func (s *Session) setupInteractions(ctx context.Context, create map[string]any) error {
	if e := s.Write(ctx, create); e != nil {
		s.Close()
		return e
	}
	for i := 0; i < 32; i++ {
		m, e := s.read(ctx)
		if e != nil {
			s.Close()
			return e
		}
		switch str(m, "event_type") {
		case "interaction.created":
			if id := str(m, "interaction_id"); id != "" {
				if len(id) > 256 {
					s.Close()
					return realtime.Failf(realtime.ErrorProtocol, "interaction id is %d bytes", len(id))
				}
				s.info.SessionID = id
			}
			return nil
		case "error":
			s.Close()
			return &realtime.Error{
				Category: realtime.ErrorProvider,
				Code:     providerErrorCode(m),
				Cause:    providerErrorCause(m),
			}
		}
		if _, ok := m["error"]; ok {
			s.Close()
			return &realtime.Error{
				Category: realtime.ErrorProvider,
				Code:     providerErrorCode(m),
				Cause:    providerErrorCause(m),
			}
		}
	}
	s.Close()
	return realtime.Failf(realtime.ErrorProtocol, "no %q among the first 32 messages", "interaction.created")
}

func (s *Session) encodeInteractionsCommand(c realtime.Command) (any, error) {
	switch c.Kind {
	case realtime.CommandAudio:
		return map[string]any{
			"event_type": "input.audio.append",
			"data":       base64.StdEncoding.EncodeToString(c.Audio.Data),
		}, nil
	case realtime.CommandVideo:
		msg := map[string]any{
			"event_type": "input.video.append",
			"mime_type":  c.Video.MIMEType,
			"data":       base64.StdEncoding.EncodeToString(c.Video.Data),
		}
		if c.Video.StreamID != "" {
			msg["stream_id"] = c.Video.StreamID
		}
		return msg, nil
	case realtime.CommandToolResult:
		name, ok := s.pending[c.ToolResult.CallID]
		if !ok || name != c.ToolResult.Name {
			return nil, realtime.Fail(realtime.ErrorInvalidRequest)
		}
		return map[string]any{
			"event_type": "function_result",
			"call_id":    c.ToolResult.CallID,
			"name":       name,
			"is_error":   false,
			"result":     json.RawMessage(c.ToolResult.Output),
		}, nil
	case realtime.CommandText:
		return nil, realtime.Failf(realtime.ErrorUnsupported, "gemini-live-duplex-1 does not accept mid-session text turns; use Config.History or audio")
	case realtime.CommandAudioEnd:
		return nil, realtime.Failf(realtime.ErrorUnsupported, "gemini-live-duplex-1 requires continuous audio; do not send audio end")
	default:
		return nil, realtime.Fail(realtime.ErrorUnsupported)
	}
}

func (s *Session) ensureInteractionsResponse(streamID string) error {
	if s.open {
		return nil
	}
	id := streamID
	if id == "" {
		s.sequence++
		id = fmt.Sprintf("local-%d", s.sequence)
	}
	s.response = id
	s.open = true
	s.active = true
	return s.enqueue(realtime.Event{Kind: realtime.EventResponseStarted, ResponseID: id})
}

func (s *Session) closeInteractionsResponse() error {
	if !s.open {
		return nil
	}
	id := s.response
	s.open = false
	s.active = false
	s.response = ""
	return s.enqueue(realtime.Event{Kind: realtime.EventResponseCompleted, ResponseID: id})
}

func (s *Session) handleInteractions(m map[string]any) error {
	eventType := str(m, "event_type")
	switch eventType {
	case "output.audio.start":
		if mime := str(m, "mime_type"); mime != "" && mime != "audio/pcm;rate=24000" && mime != "audio/pcm" {
			return realtime.Failf(realtime.ErrorProtocol, "audio is %q", clip(mime))
		}
		return s.ensureInteractionsResponse(str(m, "stream_id"))
	case "output.audio.append":
		if mime := str(m, "mime_type"); mime != "" && mime != "audio/pcm;rate=24000" && mime != "audio/pcm" {
			return realtime.Failf(realtime.ErrorProtocol, "audio is %q", clip(mime))
		}
		data := str(m, "data")
		if data == "" {
			return nil
		}
		streamID := str(m, "stream_id")
		if e := s.ensureInteractionsResponse(streamID); e != nil {
			return e
		}
		return s.audio(data, s.response, streamID)
	case "output.audio.stop":
		return s.closeInteractionsResponse()
	case "output.transcript.start":
		id := str(m, "transcript_id")
		if id == "" || len(id) > 256 {
			return nil
		}
		speaker := realtime.SpeakerAssistant
		if str(m, "source") == "user" {
			speaker = realtime.SpeakerUser
		}
		if len(s.transcripts) >= 256 {
			return realtime.Failf(realtime.ErrorProtocol, "too many open transcript streams (%d)", len(s.transcripts))
		}
		s.transcripts[id] = speaker
		return nil
	case "output.transcript.delta":
		if str(m, "transcription_type") == "interim" {
			return nil
		}
		text := str(m, "text")
		if text == "" {
			return nil
		}
		id := str(m, "transcript_id")
		speaker, ok := s.transcripts[id]
		if !ok {
			speaker = realtime.SpeakerAssistant
			if str(m, "source") == "user" {
				speaker = realtime.SpeakerUser
			}
		}
		responseID := ""
		if speaker == realtime.SpeakerAssistant {
			responseID = s.response
		}
		return s.enqueue(realtime.Event{
			Kind:       realtime.EventTranscript,
			ResponseID: responseID,
			ItemID:     id,
			Transcript: &realtime.Transcript{
				Speaker: speaker,
				Text:    text,
				Mode:    realtime.TranscriptModeDelta,
				Final:   false,
			},
		})
	case "output.transcript.stop":
		id := str(m, "transcript_id")
		speaker, ok := s.transcripts[id]
		if !ok {
			return nil
		}
		delete(s.transcripts, id)
		responseID := ""
		if speaker == realtime.SpeakerAssistant {
			responseID = s.response
		}
		return s.enqueue(realtime.Event{
			Kind:       realtime.EventTranscript,
			ResponseID: responseID,
			ItemID:     id,
			Transcript: &realtime.Transcript{
				Speaker: speaker,
				Text:    "",
				Mode:    realtime.TranscriptModeDelta,
				Final:   true,
			},
		})
	case "function_call":
		callID := str(m, "call_id")
		name := str(m, "name")
		args := m["arguments"]
		if args == nil {
			args = map[string]any{}
		}
		return s.call(callID, name, args, s.response, callID)
	case "interaction.status_update":
		status := str(m, "status")
		if status == "failed" || status == "cancelled" {
			return s.enqueue(realtime.Event{
				Kind:  realtime.EventError,
				Error: &realtime.Error{Category: realtime.ErrorProvider, Code: status},
			})
		}
		return nil
	case "interaction.requires_reconnection":
		return &realtime.Error{Category: realtime.ErrorTransport, Code: "requires_reconnection"}
	case "interaction.completed", "interaction.cancelled":
		if e := s.closeInteractionsResponse(); e != nil {
			return e
		}
		s.eof = true
		return nil
	case "error":
		return s.enqueue(realtime.Event{
			Kind: realtime.EventError,
			Error: &realtime.Error{
				Category: realtime.ErrorProvider,
				Code:     providerErrorCode(m),
				Cause:    providerErrorCause(m),
			},
		})
	default:
		return nil
	}
}

func (s *Session) sendInteractionsComplete() {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	_ = s.Write(ctx, map[string]any{"event_type": "interaction.complete"})
}
