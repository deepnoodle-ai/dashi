package gemini

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/internal/providercontent"
	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/internal/toolsearch"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

type interactionWire struct {
	ID     string                 `json:"id"`
	Object string                 `json:"object"`
	Model  string                 `json:"model"`
	Status string                 `json:"status"`
	Steps  []json.RawMessage      `json:"steps"`
	Usage  *interactionsUsageWire `json:"usage"`
	Errors []interactionErrorWire `json:"errors"`
}

type interactionErrorWire struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type interactionsUsageWire struct {
	TotalInputTokens   int `json:"total_input_tokens"`
	TotalCachedTokens  int `json:"total_cached_tokens"`
	TotalOutputTokens  int `json:"total_output_tokens"`
	TotalThoughtTokens int `json:"total_thought_tokens"`
	TotalToolUseTokens int `json:"total_tool_use_tokens"`
	TotalTokens        int `json:"total_tokens"`
	GroundingToolCount []struct {
		Type  string `json:"type"`
		Count int    `json:"count"`
	} `json:"grounding_tool_count"`
}

// normalize applies generateContent's rule to Interactions' field names:
// total_input_tokens includes cached tokens, and tool-use input and thought
// output are separate counts.
func (u interactionsUsageWire) normalize() (*llm.Usage, error) {
	for _, count := range []int{
		u.TotalInputTokens, u.TotalCachedTokens, u.TotalOutputTokens,
		u.TotalThoughtTokens, u.TotalToolUseTokens, u.TotalTokens,
	} {
		if count < 0 {
			return nil, errors.New("gemini: negative usage count")
		}
	}
	if u.TotalCachedTokens > u.TotalInputTokens {
		return nil, errors.New("gemini: cached tokens exceed input tokens")
	}
	out := &llm.Usage{
		InputTokens:                         u.TotalInputTokens - u.TotalCachedTokens + u.TotalToolUseTokens,
		CacheReadInputTokens:                u.TotalCachedTokens,
		OutputTokens:                        u.TotalOutputTokens + u.TotalThoughtTokens,
		ToolUseInputTokens:                  u.TotalToolUseTokens,
		ReasoningTokens:                     u.TotalThoughtTokens,
		CacheCreationInputTokensUnavailable: true,
	}
	if u.TotalTokens != 0 && u.TotalTokens != u.TotalInputTokens+
		u.TotalOutputTokens+u.TotalThoughtTokens+u.TotalToolUseTokens {
		out.TotalTokenCountMismatch = true
	}
	return out, nil
}

// blockedCodes are the Interactions error codes for blocked generation
// (https://ai.google.dev/gemini-api/docs/api-errors).
var blockedCodes = []string{
	"safety", "recitation", "language", "prohibited_content", "spii",
	"blocklist", "image_safety", "image_prohibited_content",
	"image_recitation", "image_other", "content_blocked",
}

// decode converts an Interaction object into a Result. A stream assembles
// the same object, so both paths agree. partial marks steps that a cut
// stream left unfinished. Content is returned even when the status is not
// terminal, so a cut stream keeps what arrived.
func (wire interactionsCodec) decode(
	raw []byte,
	requested llm.ModelRef,
	partial map[int]bool,
) (llm.Result, error) {
	r := llm.Result{
		Requested: requested,
		Raw:       slices.Clone(raw),
		Message:   llm.Message{Role: llm.RoleAssistant},
	}
	var v interactionWire
	if err := json.Unmarshal(raw, &v); err != nil {
		return r, providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "decode interaction: %w", err)
	}
	if v.Object != "" && v.Object != "interaction" {
		return r, providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "expected interaction, received %q", v.Object)
	}
	r.ID = v.ID
	if v.Model != "" {
		r.Served = llm.ModelRef{Provider: wire.origin.Provider, Model: v.Model}
	}
	usageDropped := false
	if v.Usage != nil {
		// A usage object that fails its checks is dropped, as the stream
		// drops one, so the content still reaches the caller. Its meters
		// are kept below.
		if usage, err := v.Usage.normalize(); err == nil {
			r.Usage = usage
		} else {
			usageDropped = true
		}
	}
	hasCall := false
	meters := map[string]int{}
	for i, step := range v.Steps {
		parts, err := wire.decodeStep(step, i, partial[i])
		if err != nil {
			wire.source(&r)
			return r, err
		}
		for _, part := range parts {
			if part.ToolCall != nil {
				hasCall = true
			}
		}
		stepMeters(step, meters)
		r.Message.Content = append(r.Message.Content, parts...)
	}
	wire.source(&r)
	if meters[llm.MeterWebSearch] == 0 && v.Usage != nil {
		for _, g := range v.Usage.GroundingToolCount {
			if g.Type == "google_search" && g.Count > 0 {
				meters[llm.MeterWebSearch] = g.Count
				meters[llm.MeterGroundedPrompt] = 1
			}
		}
	}
	if r.Usage != nil {
		recordMeters(r.Usage, meters)
		r.Usage.RequestsComplete = terminalStatus(v.Status)
	} else if usageDropped && len(meters) > 0 {
		// The token counts are gone but the provider tool work is not. The
		// usage keeps only the meters, and RequestsComplete stays false so
		// the call's cost shows as partial instead of a complete zero.
		r.Usage = &llm.Usage{Requests: meters}
	}
	if err := providercontent.DuplicateToolID(r.Message.Content); err != nil {
		return r, providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "%w", err)
	}
	r.Stop.Raw = v.Status
	switch v.Status {
	case "completed", "requires_action":
		// Google warns that the status may not say requires_action when a
		// function call is returned, so the steps decide.
		r.Stop.Kind = llm.StopFinished
		if hasCall {
			r.Stop.Kind = llm.StopToolUse
		}
	case "incomplete", "requires_continuation":
		r.Stop.Kind = llm.StopOutputLimit
	case "cancelled":
		r.Stop.Kind = llm.StopOther
	case "failed":
		for _, e := range v.Errors {
			if slices.Contains(blockedCodes, e.Code) {
				r.Stop = llm.Stop{Kind: llm.StopRefusal, Raw: e.Code}
				return r, nil
			}
		}
		return r, wire.failed(v.Errors)
	default:
		return r, providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "interaction has no terminal status: %q", v.Status)
	}
	return r, nil
}

func terminalStatus(status string) bool {
	switch status {
	case "completed", "requires_action", "incomplete", "requires_continuation", "cancelled", "failed":
		return true
	}
	return false
}

// failed reports a failed interaction with its first recorded error.
func (wire interactionsCodec) failed(errs []interactionErrorWire) error {
	first := interactionErrorWire{Message: "interaction failed"}
	if len(errs) > 0 {
		first = errs[0]
	}
	body, _ := json.Marshal(map[string]any{"error": first})
	return providerhttp.Classify(
		&llm.Error{
			Provider: wire.origin.Provider,
			Category: llm.ErrorProtocol,
			Code:     first.Code,
			Body:     body,
			Cause:    fmt.Errorf("gemini: interaction failed: %s", cmp.Or(first.Message, first.Code)),
		},
		errorReason,
		wire.media,
	)
}

// source records provenance once the message has content.
func (wire interactionsCodec) source(r *llm.Result) {
	if len(r.Message.Content) == 0 {
		return
	}
	r.Message.Source = &llm.MessageSource{
		Requested:  r.Requested,
		Served:     r.Served,
		API:        wire.origin.API,
		ResponseID: r.ID,
	}
}

// decodeStep converts one step. A model_output step yields one Content per
// block, each holding the whole step and its block index, so replay sends the
// step back with Google's boundaries. Every other step yields one Content
// whose replay data is the step itself.
func (wire interactionsCodec) decodeStep(raw json.RawMessage, index int, partial bool) ([]llm.Content, error) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, providerhttp.Protocol(wire.origin.Provider, err)
	}
	if head.Type == "" {
		return nil, providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "step requires type")
	}
	replay := &llm.Opaque{
		Version: 1,
		Origin:  wire.origin,
		Type:    head.Type,
		Unit:    llm.OpaqueUnitItem,
		Partial: partial,
		Raw:     slices.Clone(raw),
	}
	opaque := []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}
	switch {
	case head.Type == "model_output":
		return wire.decodeOutput(raw, index, partial)
	case head.Type == "thought":
		var step struct {
			Summary []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"summary"`
		}
		if err := json.Unmarshal(raw, &step); err != nil {
			return opaque, nil
		}
		var text []string
		for _, item := range step.Summary {
			if item.Type == "text" {
				text = append(text, item.Text)
			}
		}
		return []llm.Content{{
			Kind:      llm.ContentReasoning,
			Reasoning: &llm.Reasoning{Text: strings.Join(text, "\n\n")},
			Replay:    replay,
		}}, nil
	case head.Type == "function_call":
		var step struct {
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(raw, &step); err != nil {
			return nil, providerhttp.Protocol(wire.origin.Provider, err)
		}
		args := step.Arguments
		if emptyJSON(args) {
			args = json.RawMessage(`{}`)
		}
		if partial || !geminiObject(args) {
			// A call whose arguments did not arrive whole can never run.
			replay.Partial = true
			return opaque, nil
		}
		call := tool.Call{ID: step.ID, Name: step.Name, Args: slices.Clone(args)}
		if err := call.Validate(); err != nil {
			return nil, providerhttp.Failure(wire.origin.Provider, llm.ErrorProtocol, "invalid tool call: %w", err)
		}
		return []llm.Content{{Kind: llm.ContentToolCall, ToolCall: &call, Replay: replay}}, nil
	case strings.HasSuffix(head.Type, "_call"):
		return wire.decodeToolUse(raw, replay), nil
	case strings.HasSuffix(head.Type, "_result") && head.Type != "function_result":
		return wire.decodeToolResult(raw, replay), nil
	}
	return opaque, nil
}

// decodeToolUse decodes any server-run tool call step: Google's own tools,
// tool_search_call (named tool_search), and steps Dashi does not name yet.
func (wire interactionsCodec) decodeToolUse(raw json.RawMessage, replay *llm.Opaque) []llm.Content {
	var step struct {
		ID         string          `json:"id"`
		Name       any             `json:"name"`
		ServerName string          `json:"server_name"`
		Arguments  json.RawMessage `json:"arguments"`
	}
	opaque := []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}
	if json.Unmarshal(raw, &step) != nil {
		return opaque
	}
	name, _ := step.Name.(string)
	if name == "" {
		name = strings.TrimSuffix(replay.Type, "_call")
	}
	// Google names a remote MCP tool "server:tool"; ServerName keeps the
	// server, so Name is the tool's own name, as on other providers.
	if step.ServerName != "" {
		name = cmp.Or(strings.TrimPrefix(name, step.ServerName+":"), name)
	}
	use := llm.ProviderToolUse{
		ID:         step.ID,
		Name:       name,
		ServerName: step.ServerName,
		Type:       replay.Type,
		Origin:     wire.origin,
	}
	if !emptyJSON(step.Arguments) {
		use.Input = slices.Clone(step.Arguments)
	}
	if use.Validate() != nil {
		return opaque
	}
	return []llm.Content{{Kind: llm.ContentProviderToolUse, ProviderToolUse: &use, Replay: replay}}
}

// decodeToolResult decodes any server-run tool result step. Text in its
// result becomes output blocks; a tool_search_result names the tools it
// loaded.
func (wire interactionsCodec) decodeToolResult(raw json.RawMessage, replay *llm.Opaque) []llm.Content {
	var step struct {
		CallID  string          `json:"call_id"`
		IsError bool            `json:"is_error"`
		Result  json.RawMessage `json:"result"`
	}
	opaque := []llm.Content{{Kind: llm.ContentOpaque, Opaque: replay}}
	if json.Unmarshal(raw, &step) != nil {
		return opaque
	}
	// A remote MCP result is an object holding its own is_error and text.
	var object struct {
		IsError bool `json:"is_error"`
	}
	_ = json.Unmarshal(step.Result, &object)
	result := llm.ProviderToolResult{
		CallID:  step.CallID,
		Type:    replay.Type,
		Origin:  wire.origin,
		IsError: step.IsError || object.IsError,
		Output:  toolResultText(step.Result),
	}
	if toolsearch.ResultType(replay.Type) {
		result.LoadedTools = loadedTools(raw)
	}
	if result.Validate() != nil {
		return opaque
	}
	return []llm.Content{{Kind: llm.ContentProviderToolResult, ProviderToolResult: &result, Replay: replay}}
}

// toolResultText returns a tool result's text: a string result, the text
// blocks of a content list, or the text of a remote MCP result object: its
// "result", else the content of its call_tool_result_json.
func toolResultText(raw json.RawMessage) []content.Block {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if text == "" {
			return nil
		}
		return []content.Block{content.TextBlock(text)}
	}
	var object struct {
		Result     json.RawMessage `json:"result"`
		ToolResult string          `json:"call_tool_result_json"`
	}
	if json.Unmarshal(raw, &object) == nil {
		if out := toolResultText(object.Result); len(out) > 0 {
			return out
		}
		// The MCP CallToolResult holds the text when result does not, as
		// for a tool that returns structured content.
		var call struct {
			Content json.RawMessage `json:"content"`
		}
		if object.ToolResult != "" && json.Unmarshal([]byte(object.ToolResult), &call) == nil {
			return toolResultText(call.Content)
		}
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []content.Block
	for _, item := range items {
		if item.Type == "text" {
			out = append(out, content.TextBlock(item.Text))
		}
	}
	return out
}

// outputReplay is the replay data of one model_output block: the whole
// step, the step's position in its response, and the block's position in
// the step. The step's own bytes are kept unchanged.
func outputReplay(step json.RawMessage, stepIndex, block int) json.RawMessage {
	raw := []byte(`{"step":`)
	raw = append(raw, step...)
	raw = append(raw, `,"step_index":`+strconv.Itoa(stepIndex)+`,"block":`+strconv.Itoa(block)+`}`...)
	return raw
}

// decodeOutput converts a model_output step's blocks.
func (wire interactionsCodec) decodeOutput(raw json.RawMessage, stepIndex int, partial bool) ([]llm.Content, error) {
	var step struct {
		Content []json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &step); err != nil {
		return nil, providerhttp.Protocol(wire.origin.Provider, err)
	}
	out := make([]llm.Content, 0, len(step.Content))
	for i, rawBlock := range step.Content {
		var block struct {
			Type        string            `json:"type"`
			Text        string            `json:"text"`
			Data        string            `json:"data"`
			URI         string            `json:"uri"`
			MIMEType    string            `json:"mime_type"`
			Annotations []json.RawMessage `json:"annotations"`
		}
		if err := json.Unmarshal(rawBlock, &block); err != nil {
			return nil, providerhttp.Protocol(wire.origin.Provider, err)
		}
		replay := &llm.Opaque{
			Version: 1,
			Origin:  wire.origin,
			Type:    block.Type,
			Unit:    llm.OpaqueUnitMessagePart,
			Partial: partial,
			Raw:     outputReplay(raw, stepIndex, i),
		}
		if block.Type == "" {
			replay.Type = "unknown"
		}
		switch block.Type {
		case "text":
			b := content.TextBlock(block.Text)
			for _, annotation := range block.Annotations {
				b.Text.Citations = append(b.Text.Citations, wire.citation(annotation))
			}
			out = append(out, llm.Content{Kind: llm.ContentBlock, Block: &b, Replay: replay})
			continue
		case "image":
			source := content.Source{MIMEType: block.MIMEType, URI: block.URI}
			if block.URI != "" {
				source.Origin = wire.origin
			}
			if block.Data != "" {
				data, err := base64.StdEncoding.DecodeString(block.Data)
				if err == nil {
					source = content.Source{MIMEType: block.MIMEType, Data: data}
				}
			}
			b := content.Block{Kind: content.KindImage, Image: &content.Image{Source: source}}
			if b.Validate() == nil {
				out = append(out, llm.Content{Kind: llm.ContentBlock, Block: &b, Replay: replay})
				continue
			}
		}
		out = append(out, llm.Content{Kind: llm.ContentOpaque, Opaque: replay})
	}
	return out, nil
}

// citation reads a url_citation, file_citation, or place_citation
// annotation. Its original object is kept for replay.
func (wire interactionsCodec) citation(raw json.RawMessage) content.Citation {
	var a struct {
		URL         string `json:"url"`
		Title       string `json:"title"`
		DocumentURI string `json:"document_uri"`
		FileName    string `json:"file_name"`
		Name        string `json:"name"`
	}
	_ = json.Unmarshal(raw, &a)
	return content.Citation{
		URL:    cmp.Or(a.URL, a.DocumentURI),
		Title:  cmp.Or(a.Title, a.FileName, a.Name),
		Origin: wire.origin,
		Raw:    slices.Clone(raw),
	}
}

func geminiObject(raw json.RawMessage) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal(raw, &object) == nil && object != nil
}
