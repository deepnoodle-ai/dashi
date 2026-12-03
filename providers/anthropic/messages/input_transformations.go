package messages

import (
	"fmt"
	"slices"
	"strings"

	"github.com/deepnoodle-ai/dashi/llm"
)

// WarningThinkingDropped means Anthropic dropped thinking blocks the request
// sent back, because they failed a binding check, and answered without them.
// The model lost that reasoning, and the prompt cache missed from the first
// dropped block on. One warning is reported per reason. Its message starts
// with Anthropic's reason and a colon, so a host can tell the reasons apart,
// then names the blocks by their place in the request body as sent (a path
// such as messages.1.content.0, where system messages are not counted).
// The reason prefix_binding_mismatch means the system prompt, tools, or an
// earlier message changed after the model wrote the block; when it repeats
// on every call, code keeps changing them. model_binding_mismatch follows a
// model switch and is expected. See Config.PrefixMismatchBehavior.
const WarningThinkingDropped llm.WarningCode = "thinking_dropped"

// inputTransformation is one entry of a response's input_transformations
// array, which the thinking-binding-controls beta adds: a change Anthropic
// made to the request's input before the model read it.
type inputTransformation struct {
	Type   string `json:"type"`
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// droppedReasons explains each documented reason a thinking block is
// dropped. Anthropic asks clients to ignore types and reasons they do not
// recognize.
var droppedReasons = map[string]string{
	"prefix_binding_mismatch": "the system prompt, tools, or an earlier " +
		"message changed after the model wrote each block",
	"model_binding_mismatch":        "another model wrote each block",
	"organization_binding_mismatch": "another organization wrote each block",
}

// droppedThinkingWarnings returns one WarningThinkingDropped per reason, in
// the order reasons first appear, listing the paths of the dropped blocks.
func droppedThinkingWarnings(entries []inputTransformation) []llm.Warning {
	var reasons []string
	paths := map[string][]string{}
	for _, e := range entries {
		if e.Type != "thinking_dropped" || droppedReasons[e.Reason] == "" {
			continue
		}
		if !slices.Contains(reasons, e.Reason) {
			reasons = append(reasons, e.Reason)
		}
		paths[e.Reason] = append(paths[e.Reason], e.Path)
	}
	var warnings []llm.Warning
	for _, reason := range reasons {
		blocks := "blocks"
		if len(paths[reason]) == 1 {
			blocks = "block"
		}
		warnings = append(warnings, llm.Warning{
			Code: WarningThinkingDropped,
			Message: fmt.Sprintf(
				"%s: Anthropic dropped %d thinking %s (%s): %s",
				reason,
				len(paths[reason]),
				blocks,
				strings.Join(paths[reason], ", "),
				droppedReasons[reason],
			),
		})
	}
	return warnings
}
