package providercontent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

func TestCheckInteractionsReplay(t *testing.T) {
	origin := content.Origin{Provider: "google", API: interactionsAPI, Model: "gemini"}
	part := func(block string) *llm.Opaque {
		return &llm.Opaque{
			Version: 1, Origin: origin, Type: "text", Unit: llm.OpaqueUnitMessagePart,
			Raw: json.RawMessage(`{"step":{"type":"model_output","content":[` + block + `]},"step_index":0,"block":0}`),
		}
	}
	text := func(s string, replay *llm.Opaque, citations ...content.Citation) llm.Content {
		b := content.TextBlock(s)
		b.Text.Citations = citations
		return llm.Content{Kind: llm.ContentBlock, Block: &b, Replay: replay}
	}
	image := func(replay *llm.Opaque) llm.Content {
		b := content.ImageBlock(content.Source{MIMEType: "image/png", Data: []byte("png")})
		return llm.Content{Kind: llm.ContentBlock, Block: &b, Replay: replay}
	}
	step := func(raw string) *llm.Opaque {
		return &llm.Opaque{Version: 1, Origin: origin, Type: "function_call", Unit: llm.OpaqueUnitItem, Raw: json.RawMessage(raw)}
	}
	call := func(args string, replay *llm.Opaque) llm.Content {
		return llm.Content{
			Kind:     llm.ContentToolCall,
			ToolCall: &tool.Call{ID: "call-1", Name: "lookup", Args: json.RawMessage(args)},
			Replay:   replay,
		}
	}
	const (
		signed   = `{"type":"function_call","id":"call-1","name":"lookup","arguments":{"q":"a"},"signature":"sig"}`
		unsigned = `{"type":"function_call","id":"call-1","name":"lookup","arguments":{"q":"a"}}`
		extra    = `{"type":"function_call","id":"call-1","name":"lookup","arguments":{"q":"a"},"private":1}`
	)
	cited := content.Citation{URL: "https://example.com"}
	partial := part(`{"type":"text","text":"hi"}`)
	partial.Partial = true
	version := part(`{"type":"text","text":"hi"}`)
	version.Version = 2
	for _, tc := range []struct {
		name    string
		c       llm.Content
		foreign bool
		fail    string // substring of the expected error; "" means accepted
	}{
		{name: "unedited text", c: text("hi", part(`{"type":"text","text":"hi"}`))},
		{name: "edited text without citations", c: text("bye", part(`{"type":"text","text":"hi"}`))},
		{name: "edited cited text", c: text("bye", part(`{"type":"text","text":"hi"}`), cited), fail: "citations"},
		{name: "text handoff", c: text("hi", part(`{"type":"text","text":"hi","annotations":[]}`)), foreign: true},
		{name: "text handoff with unknown field", c: text("hi", part(`{"type":"text","text":"hi","private":1}`)), foreign: true, fail: "lossless"},
		{name: "same-origin text with unknown field", c: text("hi", part(`{"type":"text","text":"hi","private":1}`))},
		{name: "text replay of an image block", c: text("hi", part(`{"type":"image","data":"cG5n","mime_type":"image/png"}`)), fail: "block type"},
		{name: "image handoff", c: image(part(`{"type":"image","data":"cG5n","mime_type":"image/png"}`)), foreign: true},
		{name: "image handoff by uri", c: image(part(`{"type":"image","uri":"files/a","mime_type":"image/png"}`)), foreign: true, fail: "lossless"},
		{name: "same-origin image by uri", c: image(part(`{"type":"image","uri":"files/a","mime_type":"image/png"}`))},
		{name: "block out of range", c: text("hi", &llm.Opaque{
			Version: 1, Origin: origin, Type: "text", Unit: llm.OpaqueUnitMessagePart,
			Raw: json.RawMessage(`{"step":{"type":"model_output","content":[{"type":"text","text":"hi"}]},"step_index":0,"block":1}`),
		}), fail: "model_output"},
		{name: "partial data", c: text("hi", partial), fail: "complete version 1"},
		{name: "unknown version", c: text("hi", version), fail: "complete version 1"},
		{name: "unedited signed call", c: call(`{"q":"a"}`, step(signed))},
		{name: "edited signed call", c: call(`{"q":"b"}`, step(signed)), fail: "edited signed"},
		{name: "edited unsigned call", c: call(`{"q":"b"}`, step(unsigned))},
		{name: "signed call handoff", c: call(`{"q":"a"}`, step(signed)), foreign: true},
		{name: "same-origin call with unknown field", c: call(`{"q":"a"}`, step(extra))},
		{name: "edited call with unknown field", c: call(`{"q":"b"}`, step(extra)), fail: "unfamiliar"},
		{name: "call handoff with unknown field", c: call(`{"q":"a"}`, step(extra)), foreign: true, fail: "lossless"},
		{name: "call without an ID", c: call(`{}`, step(`{"type":"function_call","name":"lookup"}`)), fail: "original ID"},
		{name: "call replay of another step", c: call(`{}`, step(`{"type":"thought","id":"call-1","name":"lookup"}`)), fail: "function_call step"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkInteractionsReplay(tc.c, tc.c, tc.foreign)
			switch {
			case tc.fail == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.fail != "" && (err == nil || !strings.Contains(err.Error(), tc.fail)):
				t.Fatalf("error = %v, want %q", err, tc.fail)
			}
		})
	}
}

// A remapped tool call ID is checked against the original call, so a
// signed call whose ID Dashi remapped is not an edit.
func TestCheckInteractionsReplayUsesOriginalID(t *testing.T) {
	origin := content.Origin{Provider: "google", API: interactionsAPI, Model: "gemini"}
	replay := &llm.Opaque{
		Version: 1, Origin: origin, Type: "function_call", Unit: llm.OpaqueUnitItem,
		Raw: json.RawMessage(`{"type":"function_call","id":"call-1","name":"lookup","arguments":{},"signature":"sig"}`),
	}
	original := llm.Content{Kind: llm.ContentToolCall, ToolCall: &tool.Call{ID: "call-1", Name: "lookup", Args: json.RawMessage(`{}`)}, Replay: replay}
	remapped := original
	remapped.ToolCall = &tool.Call{ID: "remapped", Name: "lookup", Args: json.RawMessage(`{}`)}
	if err := checkInteractionsReplay(remapped, original, false); err != nil {
		t.Fatal(err)
	}
	edited := original
	edited.ToolCall = &tool.Call{ID: "other", Name: "lookup", Args: json.RawMessage(`{}`)}
	if err := checkInteractionsReplay(remapped, edited, false); err == nil {
		t.Fatal("a call whose original ID differs from its signed step was accepted")
	}
}
