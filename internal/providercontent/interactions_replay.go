package providercontent

import (
	"encoding/json"
	"errors"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
)

// interactionsAPI is gemini.InteractionsAPI; this package cannot import the
// Gemini module.
const interactionsAPI = "google.interactions"

// checkInteractionsReplay checks replay data from the Gemini Interactions
// API. Text comes from one block of a model_output step (unit
// message_part); a function call is a whole step (unit item). Neither text
// nor an unsigned call has a signature, so the Interactions encoder sends an
// edited copy without its replay data. An edited signed call is refused.
// For another destination, recognized shapes are portable and their replay
// data is stripped.
func checkInteractionsReplay(c, original llm.Content, foreign bool) error {
	o := c.Replay
	if o.Version != 1 || o.Partial {
		return errors.New("providercontent: Interactions replay requires complete version 1 data")
	}
	switch {
	case c.Block != nil && o.Unit == llm.OpaqueUnitMessagePart:
		fields, err := interactionsBlock(o.Raw)
		if err != nil {
			return err
		}
		switch c.Block.Kind {
		case content.KindText:
			if stringField(fields, "type") != "text" {
				return errors.New("providercontent: Interactions text replay has a different block type")
			}
			var saved string
			if json.Unmarshal(fields["text"], &saved) != nil {
				return errors.New("providercontent: Interactions text replay requires original text")
			}
			if saved != c.Block.Text.Text && len(c.Block.Text.Citations) > 0 {
				return errors.New("providercontent: edited text requires removing or rebuilding dependent citations without replay")
			}
			if foreign && !only(fields, "type", "text", "annotations") {
				return errors.New("providercontent: private replay data has no lossless canonical conversion")
			}
			return nil
		case content.KindImage:
			if foreign && !only(fields, "type", "data", "mime_type") {
				return errors.New("providercontent: private replay data has no lossless canonical conversion")
			}
			return nil
		}
	case c.ToolCall != nil && o.Unit == llm.OpaqueUnitItem && o.Type == "function_call":
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(o.Raw, &fields); err != nil || fields == nil ||
			stringField(fields, "type") != "function_call" {
			return errors.New("providercontent: Interactions tool replay requires a function_call step")
		}
		args := fields["arguments"]
		if empty(args) {
			args = json.RawMessage(`{}`)
		}
		id, name := stringField(fields, "id"), stringField(fields, "name")
		if id == "" || name == "" || !json.Valid(args) {
			return errors.New("providercontent: tool replay requires original ID, name, and arguments")
		}
		edited := id != original.ToolCall.ID || name != c.ToolCall.Name ||
			!equalJSON(args, c.ToolCall.Args)
		if !only(fields, "type", "id", "name", "arguments", "signature") {
			if foreign {
				return errors.New("providercontent: private replay data has no lossless canonical conversion")
			}
			if edited {
				return errors.New("providercontent: edited content has unfamiliar dependent replay fields")
			}
		}
		if !foreign && edited && stringField(fields, "signature") != "" {
			return errors.New("providercontent: edited signed Interactions tool call; remove its replay data to edit it")
		}
		return nil
	}
	return errors.New("providercontent: Interactions replay attachment has no supported canonical conversion")
}

// interactionsBlock returns the block a model_output replay names.
func interactionsBlock(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var part struct {
		Step struct {
			Type    string            `json:"type"`
			Content []json.RawMessage `json:"content"`
		} `json:"step"`
		Block int `json:"block"`
	}
	if err := json.Unmarshal(raw, &part); err != nil ||
		part.Step.Type != "model_output" ||
		part.Block < 0 || part.Block >= len(part.Step.Content) {
		return nil, errors.New("providercontent: Interactions replay requires a model_output step and block")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(part.Step.Content[part.Block], &fields); err != nil || fields == nil {
		return nil, errors.New("providercontent: Interactions replay block requires an object")
	}
	return fields, nil
}

// checkInteractionsReasoningReplay classifies a thought step before an
// explicit omission.
func checkInteractionsReasoningReplay(o *llm.Opaque) error {
	var fields map[string]json.RawMessage
	if o.Unit != llm.OpaqueUnitItem || o.Type != "thought" ||
		json.Unmarshal(o.Raw, &fields) != nil || fields == nil ||
		!only(fields, "type", "signature", "summary") ||
		stringField(fields, "type") != "thought" ||
		stringField(fields, "signature") == "" {
		return errors.New("providercontent: reasoning replay has an unsupported or unfamiliar source shape")
	}
	return nil
}
