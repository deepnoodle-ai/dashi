package llm

import (
	"encoding/json"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
)

func TestProviderToolResultIsToolSearch(t *testing.T) {
	for typ, want := range map[string]bool{
		"tool_search_tool_result": true, // Anthropic Messages
		"tool_search_output":      true, // OpenAI Responses
		"tool_search_result":      true, // Gemini Interactions
		"web_search_tool_result":  false,
		"tool_search_call":        false, // a call, not a result
		"":                        false,
	} {
		if got := (ProviderToolResult{Type: typ}).IsToolSearch(); got != want {
			t.Errorf("IsToolSearch(%q) = %v, want %v", typ, got, want)
		}
	}
}

func TestProviderToolApprovalResponseRejectsProviderReplay(t *testing.T) {
	origin := content.Origin{
		Provider: "openai",
		API:      "openai.responses",
		Model:    "model",
		Scope:    "scope",
	}
	response := Content{
		Kind: ContentProviderToolApprovalResponse,
		ProviderToolApprovalResponse: &ProviderToolApprovalResponse{
			RequestID: "approval_1",
			Origin:    origin,
		},
		Replay: &Opaque{
			Version: 1,
			Origin:  origin,
			Type:    "mcp_approval_response",
			Unit:    OpaqueUnitItem,
			Raw:     json.RawMessage(`{"type":"mcp_approval_response"}`),
		},
	}
	if err := response.Validate(); err == nil {
		t.Fatal("caller-authored approval accepted provider replay data")
	}
}
