package gemini

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// skipSignature is Google's documented value for a function call the model
// did not generate in this session, such as one from another provider or
// from generateContent. Interactions refuses an unsigned function_call with
// "Function call is missing a thought_signature" (checked live 2026-12-02 on
// gemini-3.8-flash and gemini-4-hydrogen), and accepts this value
// (https://ai.google.dev/gemini-api/docs/thought-signatures).
const skipSignature = "skip_thought_signature_validator"

// interactionsLimits states what the Interactions API accepts from any
// model. GenerationConfig has max_output_tokens and thinking_level, and no
// temperature, thinking budget, or parallel tool control
// (https://ai.google.dev/api/interactions-api). Caching is implicit only.
var interactionsLimits = llm.Capabilities{
	Features: map[llm.Feature]llm.Support{
		llm.FeatureCitations:       llm.SupportUnsupported,
		llm.FeatureTaskBudget:      llm.SupportUnsupported,
		llm.FeatureMaxTokens:       llm.SupportSupported,
		llm.FeatureParallelTools:   llm.SupportUnsupported,
		llm.FeaturePromptCache:     llm.SupportUnsupported,
		llm.FeatureTemperature:     llm.SupportUnsupported,
		llm.FeatureReasoningBudget: llm.SupportUnsupported,
	},
	ReasoningEfforts: thinkingLevels,
}

// budgetThinkingLevel maps a reasoning token budget to a thinking level.
// Google documents no thresholds, so these are Dashi's: each level covers
// budgets up to its bound, and Fit then moves the level to one the model
// accepts.
func budgetThinkingLevel(budget int) string {
	switch {
	case budget <= 1_024:
		return "minimal"
	case budget <= 4_096:
		return "low"
	case budget <= 16_384:
		return "medium"
	case budget <= 32_768:
		return "high"
	}
	return "xhigh"
}

// budgetLevel replaces a reasoning token budget with a thinking level and
// returns the requested settings, or nil when input has no budget. The
// strict policy refuses a budget instead, since no level bounds tokens.
// Input with both an effort and a budget never reaches here: Prepare's
// input.Validate refuses it.
func (p *InteractionsClient) budgetLevel(
	input llm.Input,
) (llm.Input, *llm.ReasoningSettings, error) {
	s := input.Settings.Reasoning
	if s == nil || s.Effort != "" || s.BudgetTokens <= 0 {
		return input, nil, nil
	}
	if p.client.Policy() == llm.CapabilityStrict {
		return llm.Input{}, nil, providerhttp.Failure(
			p.client.Provider,
			llm.ErrorUnsupported,
			"reasoning token budget; the Interactions API takes a reasoning effort",
		)
	}
	requested := *s
	input.Settings.Reasoning = &llm.ReasoningSettings{
		Effort: budgetThinkingLevel(s.BudgetTokens),
	}
	return input, &requested, nil
}

// budgetAdjustment replaces Fit's reasoning adjustment, if any, with one
// clamp from the requested budget to the level sent.
func budgetAdjustment(
	adjustments []llm.Adjustment,
	requested llm.ReasoningSettings,
	effective llm.Settings,
) []llm.Adjustment {
	adjustments = slices.DeleteFunc(adjustments, func(a llm.Adjustment) bool {
		return a.Field == llm.SettingReasoning
	})
	from, _ := json.Marshal(requested)
	to := json.RawMessage("null")
	level := ""
	if effective.Reasoning != nil {
		to, _ = json.Marshal(*effective.Reasoning)
		level = effective.Reasoning.Effort
	}
	return append(adjustments, llm.Adjustment{
		Field:     llm.SettingReasoning,
		Action:    llm.AdjustmentClamp,
		Requested: from,
		Effective: to,
		Reason: fmt.Sprintf(
			"the Interactions API has no reasoning token budget; budget %d sent as thinking_level %q, which does not bound tokens",
			requested.BudgetTokens,
			level,
		),
	})
}

// interactionsCodec carries call-specific provenance through encoding and
// decoding.
type interactionsCodec struct {
	origin content.Origin
	// vertex reports a Vertex AI destination, which refuses remote MCP.
	vertex bool
	// media reports whether the request carries media, so errors reported in
	// its response can be classified as media rejections.
	media bool
}

func (wire interactionsCodec) unsupported(format string, args ...any) error {
	return providerhttp.Failure(
		wire.origin.Provider,
		llm.ErrorUnsupported,
		format,
		args...,
	)
}

// encodeRequest builds the request body from adapted, fitted input. Every
// request is stateless: store is false and no previous_interaction_id is
// sent, so input carries the whole history.
func (wire interactionsCodec) encodeRequest(
	input llm.Input,
) (map[string]any, error) {
	steps, err := wire.encodeMessages(input.Messages)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"model": input.Model,
		"store": false,
		"input": steps,
	}
	if input.System != "" {
		body["system_instruction"] = input.System
	}
	tools, providerTools, functions, err := wire.encodeTools(input.Tools)
	if err != nil {
		return nil, err
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if len(input.OutputSchema) > 0 {
		body["response_format"] = map[string]any{
			"type":      "text",
			"mime_type": jsonMIMEType,
			"schema":    input.OutputSchema,
		}
	}
	config := map[string]any{}
	if n := input.Settings.MaxTokens; n > 0 {
		config["max_output_tokens"] = n
	}
	if r := input.Settings.Reasoning; r != nil && r.Effort != "" {
		config["thinking_level"] = r.Effort
	}
	if summary := input.Settings.ReasoningSummary; summary != nil {
		config["thinking_summaries"] = "none"
		if *summary {
			config["thinking_summaries"] = "auto"
		}
	}
	if choice := input.Settings.ToolChoice; choice != nil {
		value, err := wire.toolChoice(*choice, input.Tools, providerTools, functions)
		if err != nil {
			return nil, err
		}
		if value != nil {
			config["tool_choice"] = value
		}
	}
	if len(config) > 0 {
		body["generation_config"] = config
	}
	return body, nil
}

// toolChoice encodes a tool choice for generation_config, or nil to send
// none. With both Google-run tools and functions, Google's default mode is
// "validated" and it refuses "auto", so auto sends nothing.
func (wire interactionsCodec) toolChoice(
	choice llm.ToolChoice,
	definitions []tool.Definition,
	providerTools, functions bool,
) (any, error) {
	if choice.Mode == llm.ToolChoiceTool {
		for _, definition := range definitions {
			if definition.Kind == tool.KindProviderTool &&
				definition.Name == choice.Name {
				return nil, wire.unsupported("named choice of provider tool %q", choice.Name)
			}
		}
	}
	if choice.Mode == llm.ToolChoiceAny && !functions {
		return nil, wire.unsupported("forced function calling requires a client tool")
	}
	switch choice.Mode {
	case llm.ToolChoiceAuto:
		if providerTools && functions {
			return nil, nil
		}
		return "auto", nil
	case llm.ToolChoiceNone:
		return "none", nil
	case llm.ToolChoiceAny:
		return "any", nil
	case llm.ToolChoiceTool:
		return map[string]any{
			"allowed_tools": map[string]any{
				"mode":  "any",
				"tools": []string{choice.Name},
			},
		}, nil
	}
	return nil, wire.unsupported("tool choice %q", choice.Mode)
}

// encodeTools returns the tools array and whether it holds Google-run tools
// and function tools. Deferred function tools and MCP servers carry
// defer_loading, and Google's tool_search goes last; it is neither kind, so
// tool choice treats a request with it like one without.
func (wire interactionsCodec) encodeTools(
	definitions []tool.Definition,
) ([]any, bool, bool, error) {
	var tools []any
	providerTools, functions := false, false
	for _, d := range definitions {
		if d.Kind == tool.KindProviderTool {
			config, err := wire.providerTool(d)
			if err != nil {
				return nil, false, false, err
			}
			if d.DeferLoading {
				// Only an mcp_server reaches here deferred
				// (canDeferInteractions).
				config["defer_loading"] = true
			}
			tools = append(tools, config)
			providerTools = true
			continue
		}
		if schema := bytes.TrimSpace(d.Schema); len(schema) == 0 || schema[0] != '{' {
			return nil, false, false, wire.unsupported("tool %q requires an object schema", d.Name)
		}
		function := map[string]any{
			"type":        "function",
			"name":        d.Name,
			"description": d.Description,
			"parameters":  json.RawMessage(d.Schema),
		}
		if d.DeferLoading {
			deferredFunction(function, d)
		}
		tools = append(tools, function)
		functions = true
	}
	if search := searchTool(definitions); search != nil {
		tools = append(tools, search)
	}
	return tools, providerTools, functions, nil
}

// encodeMessages converts history to steps. User messages become user_input
// and function_result steps. Model content becomes the steps Google sent,
// with Google's step boundaries, or plain steps for content from elsewhere.
// Edited model content is sent from its display copy without its replay
// data. No content change is recorded: the caller made the edit, and a
// replay strip records only data from another destination.
func (wire interactionsCodec) encodeMessages(
	messages []llm.Message,
) ([]any, error) {
	if len(messages) == 0 {
		return nil, wire.unsupported("at least one message is required")
	}
	steps := []any{}
	// group is the open user_input step, or the open model_output step of
	// plain text, that the next block joins; groupType names its type.
	var group map[string]any
	groupType := ""
	join := func(stepType string, block any) {
		if groupType != stepType {
			group = map[string]any{"type": stepType, "content": []any{}}
			groupType = stepType
			steps = append(steps, group)
		}
		group["content"] = append(group["content"].([]any), block)
	}
	add := func(step any) {
		steps = append(steps, step)
		group, groupType = nil, ""
	}
	callNames := map[string]string{}
	for _, message := range messages {
		if message.Role != llm.RoleUser && message.Role != llm.RoleAssistant {
			return nil, wire.unsupported("system or developer history; use Input.System")
		}
		group, groupType = nil, ""
		for ci := 0; ci < len(message.Content); ci++ {
			c := message.Content[ci]
			if message.Role == llm.RoleUser {
				switch {
				case c.ToolResult != nil:
					step, err := wire.functionResult(*c.ToolResult, callNames)
					if err != nil {
						return nil, err
					}
					add(step)
				case c.Block != nil:
					block, err := wire.userBlock(*c.Block)
					if err != nil {
						return nil, err
					}
					join("user_input", block)
				default:
					return nil, wire.unsupported("content kind %q in user message", c.Kind)
				}
				continue
			}
			if part, ok := outputPartOf(c); ok {
				run := []llm.Content{c}
				for ci+1 < len(message.Content) {
					next, ok := outputPartOf(message.Content[ci+1])
					if !ok || next.StepIndex != part.StepIndex ||
						!bytes.Equal(next.Step, part.Step) {
						break
					}
					run = append(run, message.Content[ci+1])
					ci++
				}
				step, err := wire.outputStep(part.Step, run)
				if err != nil {
					return nil, err
				}
				add(step)
				continue
			}
			if c.Kind == llm.ContentBlock && c.Replay == nil {
				block, err := wire.plainOutput(c)
				if err != nil {
					return nil, err
				}
				join("model_output", block)
				continue
			}
			step, err := wire.modelStep(c)
			if err != nil {
				return nil, err
			}
			add(step)
			if c.ToolCall != nil {
				callNames[c.ToolCall.ID] = c.ToolCall.Name
			}
		}
	}
	return steps, nil
}

// outputPart is the replay data of one model_output block.
type outputPart struct {
	Step      json.RawMessage `json:"step"`
	StepIndex int             `json:"step_index"`
	Block     int             `json:"block"`
}

// outputPartOf returns the model_output replay data c carries, as its
// replay or as opaque content.
func outputPartOf(c llm.Content) (outputPart, bool) {
	o := c.Replay
	if c.Opaque != nil {
		o = c.Opaque
	}
	if o == nil || o.Unit != llm.OpaqueUnitMessagePart {
		return outputPart{}, false
	}
	var part outputPart
	if json.Unmarshal(o.Raw, &part) != nil || len(part.Step) == 0 {
		return outputPart{}, false
	}
	return part, true
}

// outputStep encodes the contents that came from one model_output step.
// With every block present, in order, and unedited, it sends the step
// Google sent. Otherwise it builds a plain step from the display copies.
func (wire interactionsCodec) outputStep(
	stepRaw json.RawMessage,
	run []llm.Content,
) (any, error) {
	var step struct {
		Content []json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(stepRaw, &step); err != nil {
		return nil, wire.unsupported("invalid model output replay")
	}
	for _, c := range run {
		o := c.Replay
		if c.Opaque != nil {
			o = c.Opaque
		}
		if o.Origin != wire.origin {
			return nil, wire.unsupported("model output replay from another destination")
		}
	}
	whole := len(run) == len(step.Content)
	edited := false
	blocks := make([]any, 0, len(run))
	for i, c := range run {
		part, _ := outputPartOf(c)
		if part.Block < 0 || part.Block >= len(step.Content) {
			return nil, wire.unsupported("model output replay block out of range")
		}
		saved := step.Content[part.Block]
		whole = whole && part.Block == i
		if c.Opaque != nil || c.Block.Kind != content.KindText {
			// Opaque and media blocks have no editable display copy.
			blocks = append(blocks, json.RawMessage(saved))
			continue
		}
		same, err := wire.sameText(saved, *c.Block.Text)
		if err != nil {
			return nil, err
		}
		if same {
			blocks = append(blocks, json.RawMessage(saved))
			continue
		}
		block, err := wire.plainOutput(c)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, block)
		edited = true
	}
	if whole && !edited {
		return json.RawMessage(stepRaw), nil
	}
	return map[string]any{"type": "model_output", "content": blocks}, nil
}

// sameText reports whether a saved text block still holds text's words and
// citations.
func (wire interactionsCodec) sameText(saved json.RawMessage, text content.Text) (bool, error) {
	var block struct {
		Text        string          `json:"text"`
		Annotations json.RawMessage `json:"annotations"`
	}
	if json.Unmarshal(saved, &block) != nil {
		return false, nil
	}
	annotations, err := wire.annotations(text.Citations)
	if err != nil {
		return false, err
	}
	current, _ := json.Marshal(annotations)
	return block.Text == text.Text &&
		(len(annotations) == 0 && emptyJSON(block.Annotations) ||
			jsonEqual(block.Annotations, current)), nil
}

// plainOutput encodes model text without replay data as a model_output
// block.
func (wire interactionsCodec) plainOutput(c llm.Content) (map[string]any, error) {
	if c.Block.Kind != content.KindText {
		return nil, wire.unsupported("model %s output requires its replay data", c.Block.Kind)
	}
	block := map[string]any{"type": "text", "text": c.Block.Text.Text}
	annotations, err := wire.annotations(c.Block.Text.Citations)
	if err != nil {
		return nil, err
	}
	if len(annotations) > 0 {
		block["annotations"] = annotations
	}
	return block, nil
}

// modelStep encodes model content that is one whole step.
func (wire interactionsCodec) modelStep(c llm.Content) (any, error) {
	if c.Opaque != nil {
		if c.Opaque.Origin != wire.origin || c.Opaque.Unit != llm.OpaqueUnitItem {
			return nil, wire.unsupported("opaque content from another destination")
		}
		return json.RawMessage(c.Opaque.Raw), nil
	}
	if c.Replay != nil && (c.Replay.Origin != wire.origin || c.Replay.Unit != llm.OpaqueUnitItem) {
		return nil, wire.unsupported("replay data from another destination")
	}
	switch c.Kind {
	case llm.ContentToolCall:
		call := c.ToolCall
		var args map[string]any
		if err := providerhttp.Decode(call.Args, &args); err != nil || args == nil {
			return nil, wire.unsupported("tool arguments require a JSON object")
		}
		if c.Replay != nil && sameCall(c.Replay.Raw, *call) {
			return json.RawMessage(c.Replay.Raw), nil
		}
		if c.Replay != nil && signed(c.Replay.Raw) {
			return nil, wire.unsupported("edited signed Interactions tool call; remove its replay data to edit it")
		}
		// A call without a usable Interactions signature, from another
		// destination or edited, carries Google's skip value.
		return map[string]any{
			"type":      "function_call",
			"id":        call.ID,
			"name":      call.Name,
			"arguments": args,
			"signature": skipSignature,
		}, nil
	case llm.ContentReasoning:
		if c.Replay == nil {
			return nil, wire.unsupported("reasoning requires its signed thought step")
		}
		return json.RawMessage(c.Replay.Raw), nil
	case llm.ContentProviderToolUse, llm.ContentProviderToolResult:
		if c.Replay == nil {
			return nil, wire.unsupported("provider tool activity needs its original step")
		}
		if c.Replay.Type == "mcp_server_tool_result" {
			return mcpResultReplay(c.Replay.Raw), nil
		}
		return json.RawMessage(c.Replay.Raw), nil
	}
	return nil, wire.unsupported("content kind %q in model message", c.Kind)
}

// signed reports whether a saved step carries a signature.
func signed(raw json.RawMessage) bool {
	var step struct {
		Signature string `json:"signature"`
	}
	return json.Unmarshal(raw, &step) == nil && step.Signature != ""
}

// annotations returns the original annotation objects of citations, which
// must come from this destination.
func (wire interactionsCodec) annotations(citations []content.Citation) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(citations))
	for _, citation := range citations {
		if citation.Origin != wire.origin || len(citation.Raw) == 0 {
			return nil, wire.unsupported("citation without Interactions replay data")
		}
		out = append(out, citation.Raw)
	}
	return out, nil
}

// functionResult encodes a tool result. Results are text only, sent as a
// content list: a bare list of parts fails without an error
// (python-genai#1906).
func (wire interactionsCodec) functionResult(
	result llm.ToolResult,
	callNames map[string]string,
) (map[string]any, error) {
	blocks := make([]any, 0, len(result.Output.Content))
	for _, b := range result.Output.Content {
		if b.Kind != content.KindText || len(b.Text.Citations) != 0 {
			return nil, wire.unsupported("non-text tool result")
		}
		blocks = append(blocks, map[string]any{"type": "text", "text": b.Text.Text})
	}
	step := map[string]any{
		"type":    "function_result",
		"call_id": result.CallID,
		"result":  blocks,
	}
	if name := callNames[result.CallID]; name != "" {
		step["name"] = name
	}
	if result.IsError {
		step["is_error"] = true
	}
	return step, nil
}

// userBlock encodes a content block of a user message.
func (wire interactionsCodec) userBlock(b content.Block) (map[string]any, error) {
	switch b.Kind {
	case content.KindText:
		if len(b.Text.Citations) != 0 {
			return nil, wire.unsupported("citations in input text")
		}
		return map[string]any{"type": "text", "text": b.Text.Text}, nil
	case content.KindImage:
		if b.Image.Detail != "" {
			return nil, wire.unsupported("image detail")
		}
		return wire.mediaBlock("image", b.Image.Source)
	case content.KindDocument:
		return wire.mediaBlock("document", b.Document.Source)
	case content.KindAudio:
		return wire.mediaBlock("audio", b.Audio.Source)
	case content.KindVideo:
		return wire.mediaBlock("video", b.Video.Source)
	}
	return nil, wire.unsupported("content kind %q", b.Kind)
}

func (wire interactionsCodec) mediaBlock(kind string, s content.Source) (map[string]any, error) {
	block := map[string]any{"type": kind}
	switch {
	case s.Data != nil:
		block["data"] = base64.StdEncoding.EncodeToString(s.Data)
		block["mime_type"] = s.MIMEType
	case s.URI != "" || s.URL != "":
		block["uri"] = cmp.Or(s.URI, s.URL)
		if s.MIMEType != "" {
			block["mime_type"] = s.MIMEType
		}
	default:
		return nil, wire.unsupported("Gemini file ID requires its URI")
	}
	return block, nil
}

// sameCall reports whether a saved function_call step still names call's
// ID, name, and arguments.
func sameCall(raw json.RawMessage, call tool.Call) bool {
	var saved struct {
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if json.Unmarshal(raw, &saved) != nil {
		return false
	}
	args := saved.Arguments
	if emptyJSON(args) {
		args = json.RawMessage(`{}`)
	}
	return saved.ID == call.ID && saved.Name == call.Name && jsonEqual(args, call.Args)
}

// emptyJSON reports whether raw is absent, null, or an empty array.
func emptyJSON(raw json.RawMessage) bool {
	v := string(bytes.TrimSpace(raw))
	return v == "" || v == "null" || v == "[]"
}

// jsonEqual compares two JSON values, keeping numbers exact.
func jsonEqual(a, b json.RawMessage) bool {
	var left, right any
	return providerhttp.Decode(a, &left) == nil &&
		providerhttp.Decode(b, &right) == nil &&
		equalValues(left, right)
}

func equalValues(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		return ok && maps.EqualFunc(x, y, equalValues)
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, equalValues)
	}
	return a == b
}

// mcpResultReplay returns a remote MCP result step for replay. Google
// refuses its own step with a 400 when the result's structured_content
// holds a "$ref" (python-genai#3313), so that field is dropped; the
// call_tool_result_json beside it keeps the whole result. Any other step
// goes unchanged.
func mcpResultReplay(raw json.RawMessage) json.RawMessage {
	var step map[string]json.RawMessage
	if json.Unmarshal(raw, &step) != nil {
		return raw
	}
	var result map[string]json.RawMessage
	if json.Unmarshal(step["result"], &result) != nil ||
		!bytes.Contains(result["structured_content"], []byte(`"$ref"`)) {
		return raw
	}
	delete(result, "structured_content")
	encoded, err := json.Marshal(result)
	if err != nil {
		return raw
	}
	step["result"] = encoded
	out, err := json.Marshal(step)
	if err != nil {
		return raw
	}
	return out
}
