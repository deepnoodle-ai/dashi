package responses

import (
	"cmp"
	"encoding/json"
	"slices"

	"github.com/deepnoodle-ai/dashi/internal/providerhttp"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// toolSearchTool is the name a decoded OpenAI tool search call carries.
// The wire tool ({"type":"tool_search"}) has no name of its own.
const toolSearchTool = "tool_search"

// canDefer reports whether Responses can send d deferred: a function tool,
// alone or inside its namespace. Provider tools, including the MCP tool,
// go in full.
func canDefer(d tool.Definition) bool {
	return d.ProviderTool == nil
}

func deferred(d tool.Definition) bool { return d.DeferLoading }

// reasoningOff reports whether r reaches the wire with reasoning effort
// none, after fitting to limits. A request that does not fit keeps its
// own effort; the real fit reports the problem later.
func (p *Client) reasoningOff(r llm.Input, limits llm.Capabilities) bool {
	if fitted, _, err := p.client.Fit(r, limits, nil); err == nil {
		r = fitted
	}
	return r.Settings.Reasoning != nil && r.Settings.Reasoning.Effort == "none"
}

// toolSearchItemID is the ID of a tool search item: its call_id in client
// mode, else its item id. Hosted search sends call_id null.
func toolSearchItemID(raw json.RawMessage) (id, callID string, err error) {
	var v struct {
		ID     string  `json:"id"`
		CallID *string `json:"call_id"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", "", err
	}
	if v.CallID != nil {
		callID = *v.CallID
	}
	return v.ID, callID, nil
}

// decodeToolSearchCall decodes a tool_search_call as provider tool
// activity whose result arrives as a separate tool_search_output item.
func (wire codec) decodeToolSearchCall(raw json.RawMessage, replay *llm.Opaque) ([]llm.Content, error) {
	var v struct {
		Status    string          `json:"status"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	id, callID, err := toolSearchItemID(raw)
	if err != nil {
		return nil, err
	}
	use := llm.ProviderToolUse{
		ID:     cmp.Or(callID, id),
		Name:   toolSearchTool,
		Type:   replay.Type,
		Origin: wire.origin,
		Status: cmp.Or(v.Status, "completed"),
		Input:  v.Arguments,
	}
	if string(use.Input) == "null" {
		use.Input = nil
	}
	if err := use.Validate(); err != nil {
		return nil, providerhttp.Failure(
			wire.origin.Provider, llm.ErrorProtocol, "invalid tool search call: %w", err,
		)
	}
	return []llm.Content{{Kind: llm.ContentProviderToolUse, ProviderToolUse: &use, Replay: replay}}, nil
}

// decodeToolSearchOutput decodes a tool_search_output as the result of
// the search call it answers, naming the function tools it loaded. Hosted
// search gives neither item a call_id, so the result pairs with
// searchCall, the oldest unanswered search call in the same response.
func (wire codec) decodeToolSearchOutput(
	raw json.RawMessage,
	replay *llm.Opaque,
	searchCall string,
) ([]llm.Content, error) {
	var v struct {
		Status string            `json:"status"`
		Tools  []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	id, callID, err := toolSearchItemID(raw)
	if err != nil {
		return nil, err
	}
	result := llm.ProviderToolResult{
		CallID:  cmp.Or(callID, searchCall, id),
		Type:    replay.Type,
		Origin:  wire.origin,
		IsError: v.Status == "failed",
	}
	// Function tools load by name; a namespace loads its inner functions.
	// An MCP server's tools are not listed here, and Dashi defers none.
	var add func(raw json.RawMessage)
	add = func(raw json.RawMessage) {
		var t struct {
			Type  string            `json:"type"`
			Name  string            `json:"name"`
			Tools []json.RawMessage `json:"tools"`
		}
		if json.Unmarshal(raw, &t) != nil {
			return
		}
		switch t.Type {
		case "function", "custom":
			if t.Name != "" && !slices.Contains(result.LoadedTools, t.Name) {
				result.LoadedTools = append(result.LoadedTools, t.Name)
			}
		case "namespace":
			for _, inner := range t.Tools {
				add(inner)
			}
		}
	}
	for _, t := range v.Tools {
		add(t)
	}
	if err := result.Validate(); err != nil {
		return nil, providerhttp.Failure(
			wire.origin.Provider, llm.ErrorProtocol, "invalid tool search output: %w", err,
		)
	}
	return []llm.Content{{Kind: llm.ContentProviderToolResult, ProviderToolResult: &result, Replay: replay}}, nil
}

// withoutNamespaces returns defs with every namespace removed, copying
// only when one is set.
func withoutNamespaces(defs []tool.Definition) []tool.Definition {
	if !slices.ContainsFunc(defs, func(d tool.Definition) bool { return d.Namespace != (tool.Namespace{}) }) {
		return defs
	}
	defs = slices.Clone(defs)
	for i := range defs {
		defs[i].Namespace = tool.Namespace{}
	}
	return defs
}
