package llm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/tool"
)

func TestLoadedToolsMessageValidatesAloneInUserMessage(t *testing.T) {
	m := LoadedToolsMessage([]string{"refund", "lookup"})
	input := Input{Model: "m", Messages: []Message{UserMessage(Text("hi")), m}}
	if err := input.Validate(); err != nil {
		t.Fatal(err)
	}
	clone := m.Clone()
	clone.Content[0].LoadedTools[0] = "changed"
	if m.Content[0].LoadedTools[0] != "refund" {
		t.Fatal("clone shares loaded tool names")
	}
	bad := []Message{
		{Role: RoleAssistant, Content: m.Content},
		{Role: RoleUser, Content: []Content{Text("x"), m.Content[0]}},
		LoadedToolsMessage(nil),
		LoadedToolsMessage([]string{"a", "a"}),
	}
	for i, b := range bad {
		in := Input{Model: "m", Messages: []Message{b}}
		if in.Validate() == nil {
			t.Fatalf("case %d validated: %+v", i, b)
		}
	}
}

func TestInputAndProviderResultRejectRepeatedLoadedNames(t *testing.T) {
	if (Input{Model: "m", OfferedLoadedTools: []string{"a", "a"}}).Validate() == nil {
		t.Fatal("repeated Input.OfferedLoadedTools validated")
	}
	r := ProviderToolResult{
		CallID: "c", Type: "tool_search_tool_result",
		Origin:      content.Origin{Provider: "p", API: "a", Model: "m", Scope: "s"},
		LoadedTools: []string{"x", ""},
	}
	if r.Validate() == nil {
		t.Fatal("empty loaded name validated")
	}
	r.LoadedTools = []string{"x"}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	c := r.Clone()
	c.LoadedTools[0] = "y"
	if r.LoadedTools[0] != "x" {
		t.Fatal("clone shares loaded names")
	}
}

func TestEstimateCountsDeferredToolsWithoutSchemas(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"q":{"type":"string","description":"` +
		strings.Repeat("x", 4000) + `"}}}`)
	estimate := func(loaded []string, deferred bool, ignored ...string) int {
		input := Input{
			Model:    "fixture",
			Messages: []Message{UserMessage(Text("hi"))},
			Tools: []tool.Definition{{
				Name: "big", Description: "Big tool.", Schema: schema, DeferLoading: deferred,
			}},
			OfferedLoadedTools: loaded,
		}
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		request, err := NewRequest(RequestSnapshot{
			Origin:           content.Origin{Provider: "test", API: "test.chat", Model: "fixture", Scope: "fixture"},
			Input:            input,
			Body:             body,
			CapabilityPolicy: CapabilityAdjust,
			// The adapter sent these in full although flagged.
			DeferLoadingIgnoredTools: ignored,
		})
		if err != nil {
			t.Fatal(err)
		}
		return EstimatedInputTokens(request)
	}
	full, deferred, loaded := estimate(nil, false), estimate(nil, true), estimate([]string{"big"}, true)
	if ignored := estimate(nil, true, "big"); ignored < full {
		t.Fatalf("ignored=%d full=%d: a tool sent in full counts in full", ignored, full)
	}
	if deferred >= full-900 {
		t.Fatalf("deferred=%d full=%d: schema still counted", deferred, full)
	}
	if loaded < full {
		t.Fatalf("loaded=%d full=%d: a loaded tool counts in full", loaded, full)
	}
}

// A deferred tool in a namespace bills neither its schema nor its
// description until it loads; the namespace's description is sent.
func TestEstimateLeavesOutNamespacedDescriptions(t *testing.T) {
	description := strings.Repeat("Long description words. ", 200)
	estimate := func(namespace tool.Namespace) int {
		input := Input{
			Model:    "fixture",
			Messages: []Message{UserMessage(Text("hi"))},
			Tools: []tool.Definition{{
				Name: "big", Description: description, Schema: json.RawMessage(`{"type":"object"}`),
				DeferLoading: true, Namespace: namespace,
			}},
		}
		body, _ := json.Marshal(input)
		request, err := NewRequest(RequestSnapshot{
			Origin:           content.Origin{Provider: "test", API: "test.chat", Model: "fixture", Scope: "fixture"},
			Input:            input,
			Body:             body,
			CapabilityPolicy: CapabilityAdjust,
		})
		if err != nil {
			t.Fatal(err)
		}
		return EstimatedInputTokens(request)
	}
	flat, grouped := estimate(tool.Namespace{}), estimate(tool.Namespace{Name: "big_tools", Description: "Big."})
	if grouped > flat-len(description)/4+50 {
		t.Fatalf("grouped=%d flat=%d: the description still counts", grouped, flat)
	}
}
