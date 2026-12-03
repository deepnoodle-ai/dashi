package gemini

import (
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/internal/sse"
	"github.com/deepnoodle-ai/dashi/llm"
)

// streamStep is one step assembled from step.start and its deltas.
type streamStep struct {
	fields map[string]any
	// args collects arguments_delta fragments, parsed at step.stop.
	args    strings.Builder
	hasArgs bool
	closed  bool
	// base is the index of the step's first content in the final message.
	base int
}

// readStream assembles an Interactions event stream into the Interaction
// object a complete call returns and decodes it with the same decoder. A
// stream never carries whole steps, so each step's replay data is the
// assembled step, JSON-equal to the step Google sent. On failure it returns
// the content received so far.
func (wire interactionsCodec) readStream(
	body io.ReadCloser,
	result llm.Result,
	sink llm.Sink,
) (llm.Result, error) {
	reader := sse.NewServerSentEventsReader[json.RawMessage](body)
	envelope := map[string]any{"object": "interaction"}
	steps := map[int]*streamStep{}
	contents := 0 // contents produced by closed steps
	completed := false

	assemble := func() ([]byte, map[int]bool) {
		out := maps.Clone(envelope)
		list := make([]any, 0, len(steps))
		partial := map[int]bool{}
		for _, i := range slices.Sorted(maps.Keys(steps)) {
			step := steps[i]
			if !step.closed {
				partial[len(list)] = true
				step.finish()
			}
			raw, _ := providerhttp.MarshalKeepHTML(step.fields)
			list = append(list, json.RawMessage(raw))
		}
		out["steps"] = list
		raw, _ := providerhttp.MarshalKeepHTML(out)
		return raw, partial
	}
	// build decodes what arrived before a failure.
	build := func() llm.Result {
		raw, partial := assemble()
		decoded, err := wire.decode(raw, result.Requested, partial)
		if err != nil && len(decoded.Message.Content) == 0 && decoded.Usage == nil {
			return result
		}
		return decoded
	}
	usage := func(value any) {
		raw, err := json.Marshal(value)
		var wireUsage interactionsUsageWire
		if err != nil || json.Unmarshal(raw, &wireUsage) != nil {
			return
		}
		if normalized, err := wireUsage.normalize(); err == nil {
			providerhttp.Emit(sink, llm.Delta{Kind: llm.DeltaUsage, Usage: normalized})
		}
	}

	for {
		raw, ok := reader.Next()
		if !ok {
			break
		}
		var e struct {
			EventType   string          `json:"event_type"`
			Index       int             `json:"index"`
			Step        json.RawMessage `json:"step"`
			Delta       json.RawMessage `json:"delta"`
			Interaction json.RawMessage `json:"interaction"`
			Status      string          `json:"status"`
			Usage       json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(raw, &e); err != nil {
			return build(), providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "decode stream event: %w", err)
		}
		switch e.EventType {
		case "interaction.created", "interaction.completed":
			var interaction map[string]any
			if err := providerhttp.Decode(e.Interaction, &interaction); err != nil {
				return build(), providerhttp.Protocol(wire.origin.Provider, err)
			}
			delete(interaction, "steps")
			// A null field keeps the value an earlier event set, such as
			// the usage from a status_update or the model from created.
			for key, value := range interaction {
				if value != nil {
					envelope[key] = value
				}
			}
			if e.EventType == "interaction.completed" {
				completed = true
				// The event itself says the interaction ended. Without a
				// terminal status in it or an earlier event, it ended as
				// completed rather than failing as having no status.
				if status, _ := envelope["status"].(string); !terminalStatus(status) {
					envelope["status"] = "completed"
				}
				if value, ok := interaction["usage"]; ok && value != nil {
					usage(value)
				}
			}
		case "interaction.status_update":
			if e.Status != "" {
				envelope["status"] = e.Status
			}
			if len(e.Usage) > 0 {
				var value any
				if providerhttp.Decode(e.Usage, &value) == nil && value != nil {
					envelope["usage"] = value
					usage(value)
				}
			}
		case "step.start":
			var fields map[string]any
			if err := providerhttp.Decode(e.Step, &fields); err != nil || fields == nil {
				return build(), providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "invalid step")
			}
			step := &streamStep{fields: fields, base: contents}
			steps[e.Index] = step
			step.emitStart(sink)
		case "step.delta":
			step := steps[e.Index]
			var delta map[string]any
			if step == nil || step.closed ||
				providerhttp.Decode(e.Delta, &delta) != nil || delta == nil {
				return build(), providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "delta for a missing step")
			}
			step.apply(delta, sink)
		case "step.stop":
			step := steps[e.Index]
			if step == nil || step.closed {
				return build(), providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "stop for a missing step")
			}
			step.finish()
			step.closed = true
			contents += step.count()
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
			// Google asks clients to skip events they do not recognize.
		}
	}
	if err := reader.Err(); err != nil || !completed {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return build(), providerhttp.StreamFailure(wire.origin.Provider, err)
	}
	raw, _ := assemble()
	return wire.decode(raw, result.Requested, nil)
}

// count is the number of contents the closed step decodes to: one per
// model_output block, else one.
func (s *streamStep) count() int {
	if s.fields["type"] == "model_output" {
		blocks, _ := s.fields["content"].([]any)
		return len(blocks)
	}
	return 1
}

// emitStart previews text that arrives inside step.start.
func (s *streamStep) emitStart(sink llm.Sink) {
	switch s.fields["type"] {
	case "model_output":
		blocks, _ := s.fields["content"].([]any)
		for i, b := range blocks {
			if block, ok := b.(map[string]any); ok && block["type"] == "text" {
				if text, _ := block["text"].(string); text != "" {
					providerhttp.Emit(sink, llm.Delta{Kind: llm.DeltaText, Index: s.base + i, Text: text})
				}
			}
		}
	case "thought":
		items, _ := s.fields["summary"].([]any)
		for _, item := range items {
			if block, ok := item.(map[string]any); ok && block["type"] == "text" {
				if text, _ := block["text"].(string); text != "" {
					providerhttp.Emit(sink, llm.Delta{Kind: llm.DeltaReasoning, Index: s.base, Text: text})
				}
			}
		}
	}
}

// apply merges one delta into the step and previews it.
func (s *streamStep) apply(delta map[string]any, sink llm.Sink) {
	kind, _ := delta["type"].(string)
	switch kind {
	case "text":
		text, _ := delta["text"].(string)
		blocks, _ := s.fields["content"].([]any)
		last := len(blocks) - 1
		if last < 0 || !isText(blocks[last]) {
			blocks = append(blocks, map[string]any{"type": "text", "text": ""})
			last++
		}
		block := blocks[last].(map[string]any)
		old, _ := block["text"].(string)
		block["text"] = old + text
		s.fields["content"] = blocks
		providerhttp.Emit(sink, llm.Delta{Kind: llm.DeltaText, Index: s.base + last, Text: text})
	case "thought_summary":
		item, _ := delta["content"].(map[string]any)
		if item == nil {
			return
		}
		items, _ := s.fields["summary"].([]any)
		text, _ := item["text"].(string)
		if n := len(items); n > 0 && isText(items[n-1]) && item["type"] == "text" {
			last := items[n-1].(map[string]any)
			old, _ := last["text"].(string)
			last["text"] = old + text
		} else {
			items = append(items, maps.Clone(item))
		}
		s.fields["summary"] = items
		if item["type"] == "text" && text != "" {
			providerhttp.Emit(sink, llm.Delta{Kind: llm.DeltaReasoning, Index: s.base, Text: text})
		}
	case "thought_signature":
		s.fields["signature"] = delta["signature"]
	case "arguments_delta":
		fragment, _ := delta["arguments"].(string)
		s.args.WriteString(fragment)
		s.hasArgs = true
		providerhttp.Emit(sink, llm.Delta{Kind: llm.DeltaToolArguments, Index: s.base, Text: fragment})
	case "text_annotation_delta":
		blocks, _ := s.fields["content"].([]any)
		annotations, _ := delta["annotations"].([]any)
		if n := len(blocks); n > 0 && isText(blocks[n-1]) {
			block := blocks[n-1].(map[string]any)
			old, _ := block["annotations"].([]any)
			block["annotations"] = append(old, annotations...)
		}
	case "image", "audio", "video", "document":
		blocks, _ := s.fields["content"].([]any)
		s.fields["content"] = append(blocks, maps.Clone(delta))
	default:
		// Call and result deltas, including ones named after a step type
		// Dashi does not know, carry the step's own fields. A later value
		// replaces an earlier one, so a string field Google split across
		// deltas would keep only its last piece. Google's delta schemas
		// give each such field whole, and appending would corrupt a field
		// such as id if a delta repeated it.
		for key, value := range delta {
			if key != "type" {
				s.fields[key] = value
			}
		}
	}
}

// finish parses collected argument fragments into the step. Invalid JSON
// leaves the arguments unparsed, so the call decodes as partial and never
// runs.
func (s *streamStep) finish() {
	if !s.hasArgs {
		return
	}
	var args any
	if providerhttp.Decode([]byte(s.args.String()), &args) == nil {
		s.fields["arguments"] = args
	} else {
		s.fields["arguments"] = s.args.String()
	}
	s.hasArgs = false
}

func isText(value any) bool {
	block, ok := value.(map[string]any)
	return ok && block["type"] == "text"
}
