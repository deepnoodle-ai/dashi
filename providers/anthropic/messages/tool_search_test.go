package messages

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
)

func toolSearchCodec() codec {
	return codec{origin: content.Origin{
		Provider: "anthropic", API: API, Model: "test-model", Scope: "test-scope",
	}}
}

func TestToolSearchResultDecodesAsProviderResult(t *testing.T) {
	wire := toolSearchCodec()
	part, err := wire.decodeContent(json.RawMessage(`{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1",
		"content":{"type":"tool_search_tool_search_result","tool_references":[
			{"type":"tool_reference","tool_name":"get_weather"},
			{"type":"tool_reference","tool_name":"refund"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	r := part.ProviderToolResult
	if part.Kind != llm.ContentProviderToolResult || r == nil || r.IsError ||
		strings.Join(r.LoadedTools, ",") != "get_weather,refund" ||
		r.CallID != "srvtoolu_1" || part.Replay == nil {
		t.Fatalf("decoded %+v", part)
	}
	part, err = wire.decodeContent(json.RawMessage(`{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_2",
		"content":{"type":"tool_search_tool_result_error","error_code":"invalid_tool_input"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if r := part.ProviderToolResult; r == nil || !r.IsError || len(r.LoadedTools) != 0 {
		t.Fatalf("error result %+v", part)
	}
}

func TestToolSearchStreamDecodesAndReplaysUnchanged(t *testing.T) {
	wire := toolSearchCodec()
	block := `{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"get_weather"}]}}`
	stream := `data: {"type":"message_start","message":{"id":"msg_1","type":"message","model":"test-model","content":[]}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"tool_search_tool_bm25","input":{}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"weather\"}"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"content_block_start","index":1,"content_block":` + block + `}

data: {"type":"content_block_stop","index":1}

data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":"Found it."}}

data: {"type":"content_block_stop","index":2}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}

data: {"type":"message_stop"}

`
	result, err := wire.readStream(
		io.NopCloser(strings.NewReader(stream)),
		llm.Result{Requested: llm.ModelRef{Provider: "anthropic", Model: "test-model"}},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Message.Content) != 3 ||
		result.Message.Content[0].ProviderToolUse == nil ||
		result.Message.Content[1].ProviderToolResult == nil ||
		result.Message.Content[1].ProviderToolResult.LoadedTools[0] != "get_weather" {
		t.Fatalf("stream content %+v", result.Message.Content)
	}
	if !json.Valid(result.Message.Content[1].Replay.Raw) ||
		!strings.Contains(string(result.Message.Content[1].Replay.Raw), `"tool_name":"get_weather"`) {
		t.Fatalf("replay bytes %s", result.Message.Content[1].Replay.Raw)
	}
}
