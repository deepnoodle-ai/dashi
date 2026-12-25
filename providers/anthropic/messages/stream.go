// Block ordering, incremental JSON, and cumulative usage handling are adapted
// from Dive's llm/stream.go. The final decoder is shared with complete calls.

package messages

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"slices"

	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/internal/sse"
	"github.com/deepnoodle-ai/dashi/llm"
)

// readStream accumulates Messages stream events into the Result a complete
// call would return. Events are checked against the block lifecycle (start,
// deltas, stop), and any violation fails the call. On failure it returns
// whatever was received so far with an incomplete stop kind.
func (wire codec) readStream(
	body io.ReadCloser,
	result llm.Result,
	sink llm.Sink,
) (final llm.Result, failure error) {
	defer func() {
		if failure != nil {
			final.Stop.Kind = llm.StopIncomplete
		}
	}()
	reader := sse.NewServerSentEventsReader[json.RawMessage](body)
	blocks := map[int]map[string]any{}
	arguments := map[int]string{}
	stopped := map[int]bool{}
	var buildErr error
	var envelope map[string]json.RawMessage
	// usage holds the native usage object, with each message_delta's
	// cumulative fields laid over message_start's, so the final decode sees
	// what a complete response would report, server_tool_use included.
	var usage map[string]json.RawMessage
	started := false

	// build reassembles the accumulated blocks into a complete message and
	// decodes it with the complete-call decoder. Tool input that is not yet
	// valid JSON becomes partial opaque content, so an unfinished call can
	// never be executed or replayed.
	build := func() llm.Result {
		if envelope == nil {
			return result
		}
		indices := slices.Sorted(maps.Keys(blocks))
		content := make([]any, 0, len(indices))
		partial := map[int]*llm.Opaque{}
		for position, i := range indices {
			b := blocks[i]
			if a, ok := arguments[i]; ok {
				if json.Valid([]byte(a)) {
					b["input"] = json.RawMessage(a)
				} else {
					unfinished := maps.Clone(b)
					delete(unfinished, "input")
					unfinished["partial_json"] = a
					raw, _ := json.Marshal(unfinished)
					kind, _ := b["type"].(string)
					partial[position] = &llm.Opaque{
						Version: 1,
						Origin:  wire.origin,
						Type:    kind,
						Unit:    llm.OpaqueUnitContentBlock,
						Partial: true,
						Raw:     raw,
					}
				}
			}
			content = append(content, b)
		}
		envelope["content"], _ = json.Marshal(content)
		if usage != nil {
			envelope["usage"], _ = json.Marshal(usage)
		}
		raw, _ := json.Marshal(envelope)
		decoded, err := wire.decode(raw, result.Requested)
		buildErr = err
		// Absorb keeps the largest value seen for each counter, as the live
		// usage deltas did.
		if decoded.Usage != nil {
			decoded.Usage.Absorb(result.Usage)
		}
		for position, index := range indices {
			if stopped[index] || position >= len(decoded.Message.Content) {
				continue
			}
			c := decoded.Message.Content[position]
			if c.Replay != nil {
				c.Replay.Partial = true
			}
			if c.Opaque != nil {
				c.Opaque.Partial = true
			}
		}
		for position, replay := range partial {
			if position < len(decoded.Message.Content) {
				decoded.Message.Content[position] = llm.Content{
					Kind:   llm.ContentOpaque,
					Opaque: replay,
				}
			}
			content[position] = replay.Raw
		}
		if len(partial) > 0 {
			envelope["content"], _ = json.Marshal(content)
			decoded.Raw, _ = json.Marshal(envelope)
		}
		return decoded
	}

	for {
		raw, ok := reader.Next()
		if !ok {
			break
		}
		var e struct {
			Type         string
			Index        int
			Message      json.RawMessage
			ContentBlock json.RawMessage `json:"content_block"`
			Usage        json.RawMessage
			// InputTransformations comes again in the final
			// message_delta after a mid-stream fallback, with the
			// serving model's entries.
			InputTransformations json.RawMessage `json:"input_transformations"`
			Delta                struct {
				Type         string
				Text         string
				Thinking     string
				Signature    string
				PartialJSON  string          `json:"partial_json"`
				StopReason   string          `json:"stop_reason"`
				StopSequence json.RawMessage `json:"stop_sequence"`
				Citation     json.RawMessage
			}
		}
		if err := json.Unmarshal(raw, &e); err != nil {
			return build(), providerhttp.Failure(
				wire.origin.Provider,
				llm.ErrorProtocol,
				"decode stream event: %w",
				err,
			)
		}
		switch e.Type {
		case "message_start":
			if started {
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"duplicate message start",
				)
			}
			started = true
			if err := json.Unmarshal(e.Message, &envelope); err != nil {
				return result, providerhttp.Protocol(wire.origin.Provider, err)
			}
			if raw := envelope["usage"]; len(raw) > 0 && string(raw) != "null" {
				if err := json.Unmarshal(raw, &usage); err != nil {
					return result, providerhttp.Protocol(wire.origin.Provider, err)
				}
			}
			var err error
			result, err = wire.decode(e.Message, result.Requested)
			if err != nil {
				return result, err
			}
		case "content_block_start":
			if !started {
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"content before message start",
				)
			}
			var b map[string]any
			if err := providerhttp.Decode(e.ContentBlock, &b); err != nil || b == nil {
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"invalid content block",
				)
			}
			if _, exists := blocks[e.Index]; exists || e.Index < 0 {
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"duplicate or negative block index",
				)
			}
			blocks[e.Index] = b
			c, err := wire.decodeContent(e.ContentBlock)
			if err != nil {
				return build(), providerhttp.Protocol(wire.origin.Provider, err)
			}
			providerhttp.Emit(
				sink,
				llm.Delta{
					Kind:    llm.DeltaContent,
					Index:   e.Index,
					Content: &c,
				},
			)
		case "content_block_delta":
			b := blocks[e.Index]
			if b == nil || stopped[e.Index] {
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"delta for missing block %d",
					e.Index,
				)
			}
			d := llm.Delta{Index: e.Index}
			switch e.Delta.Type {
			case "text_delta":
				appendString(b, "text", e.Delta.Text)
				d.Kind = "text"
				d.Text = e.Delta.Text
				if b["type"] != "text" {
					d.Kind = ""
					d.Text = ""
				}
			case "thinking_delta":
				appendString(b, "thinking", e.Delta.Thinking)
				d.Kind = "reasoning"
				d.Text = e.Delta.Thinking
				if b["type"] != "thinking" {
					d.Kind = ""
					d.Text = ""
				}
			case "signature_delta":
				// Signatures are accumulated for replay but not emitted.
				appendString(b, "signature", e.Delta.Signature)
			case "input_json_delta":
				if b["type"] != "tool_use" && b["type"] != "server_tool_use" && b["type"] != "mcp_tool_use" {
					return build(), providerhttp.Failure(
						wire.origin.Provider,
						llm.ErrorProtocol,
						"tool arguments for %v block %d",
						b["type"],
						e.Index,
					)
				}
				// Skip empty fragments so a tool with no arguments keeps
				// its starting {}.
				if e.Delta.PartialJSON != "" {
					arguments[e.Index] += e.Delta.PartialJSON
				}
				d.Kind = "tool_arguments"
				d.Text = e.Delta.PartialJSON
			case "citations_delta":
				var c any
				if err := providerhttp.Decode(e.Delta.Citation, &c); err != nil {
					return build(), providerhttp.Protocol(wire.origin.Provider, err)
				}
				cs, _ := b["citations"].([]any)
				b["citations"] = append(cs, c)
			default:
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorUnsupported,
					"unknown stream delta %q",
					e.Delta.Type,
				)
			}
			if d.Kind != "" {
				providerhttp.Emit(sink, d)
			}
		case "content_block_stop":
			if blocks[e.Index] == nil || stopped[e.Index] {
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"stop for missing or closed block",
				)
			}
			stopped[e.Index] = true
			if a, ok := arguments[e.Index]; ok && !json.Valid([]byte(a)) {
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"incomplete tool arguments",
				)
			}
		case "message_delta":
			if envelope == nil {
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"message delta before start",
				)
			}
			if e.Delta.StopReason != "" {
				envelope["stop_reason"], _ = json.Marshal(e.Delta.StopReason)
			}
			if len(e.Delta.StopSequence) > 0 {
				envelope["stop_sequence"] = e.Delta.StopSequence
			}
			if len(e.InputTransformations) > 0 {
				envelope["input_transformations"] = e.InputTransformations
			}
			// Usage in message_delta is cumulative, so it is absorbed into the
			// usage reported at message_start rather than summed.
			if len(e.Usage) > 0 {
				delta, tier, _, err := decodeUsage(e.Usage)
				if err != nil {
					return build(), providerhttp.Failure(
						wire.origin.Provider,
						llm.ErrorProtocol,
						"decode stream usage: %w",
						err,
					)
				}
				if tier != "" {
					result.ServiceTier = tier
				}
				if delta != nil {
					// The message_delta that carries the stop reason also
					// carries the final server_tool_use counters.
					delta.RequestsComplete = e.Delta.StopReason != ""
					var fields map[string]json.RawMessage
					if err := json.Unmarshal(e.Usage, &fields); err != nil {
						return build(), providerhttp.Failure(
							wire.origin.Provider,
							llm.ErrorProtocol,
							"decode stream usage: %w",
							err,
						)
					}
					if usage == nil {
						usage = map[string]json.RawMessage{}
					}
					// A null field reports nothing new; it must not erase
					// a value message_start reported.
					for k, v := range fields {
						if !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
							usage[k] = v
						}
					}
					if result.Usage == nil {
						result.Usage = &llm.Usage{}
					}
					result.Usage.Absorb(delta)
					providerhttp.Emit(
						sink,
						llm.Delta{
							Kind:  llm.DeltaUsage,
							Usage: result.Usage,
						},
					)
				}
			}
		case "message_stop":
			if !started {
				return result, providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"stop before start",
				)
			}
			// A reply cut off at a token limit can end inside a block, and
			// the API then sends no stop for it. That is a complete answer
			// about an incomplete reply, not a broken stream.
			if len(stopped) != len(blocks) && !cutOff(envelope) {
				return build(), providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"message stopped with open blocks",
				)
			}
			built := build()
			if built.Stop.Raw == "" {
				return built, providerhttp.Failure(
					wire.origin.Provider,
					llm.ErrorProtocol,
					"message stopped without a stop reason",
				)
			}
			return built, buildErr
		case "ping":
			// Keep-alive with no content.
		case "error":
			rejection := providerhttp.ParseRejection(0, raw)
			return build(), providerhttp.Classify(
				&llm.Error{
					Provider: wire.origin.Provider,
					Category: llm.ErrorProtocol,
					Code:     rejection.Code,
					Body:     raw,
					Cause:    providerhttp.StreamErrorCause(rejection.Message),
				},
				errorReason,
				wire.media,
			)
		default:
			return build(), providerhttp.Failure(
				wire.origin.Provider,
				llm.ErrorUnsupported,
				"unknown stream event %q",
				e.Type,
			)
		}
	}
	err := reader.Err()
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return build(), providerhttp.StreamFailure(wire.origin.Provider, err)
}

// appendString appends s to the string stored under key in m, treating a
// missing value as empty.
func appendString(m map[string]any, key, s string) {
	old, _ := m[key].(string)
	m[key] = old + s
}

// cutOff reports whether the message ended at its output limit or at the
// model's context window.
func cutOff(envelope map[string]json.RawMessage) bool {
	var reason string
	_ = json.Unmarshal(envelope["stop_reason"], &reason)
	kind := llm.ClassifyStopReason(reason)
	return kind == llm.StopOutputLimit || kind == llm.StopContextLimit
}
