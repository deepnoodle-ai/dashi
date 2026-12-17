package providercontent

import (
	"encoding/json"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

func TestAdaptChecksVideoFileReferenceScope(t *testing.T) {
	foreign := content.Origin{Provider: "google", API: "gemini", Model: "m", Scope: "a"}
	target := content.Origin{Provider: "openai", API: "openai.responses", Model: "m", Scope: "b"}
	video := func(origin content.Origin) llm.Content {
		return llm.Block(content.Block{
			Kind: content.KindVideo,
			Video: &content.Video{Source: content.Source{
				ID:       "files/abc",
				Origin:   origin,
				MIMEType: "video/mp4",
			}},
		})
	}
	input := func(origin content.Origin) llm.Input {
		return llm.Input{
			Model:    "m",
			Messages: []llm.Message{llm.UserMessage(llm.Text("Describe"), video(origin))},
		}
	}
	if _, _, err := Adapt(input(foreign), target); err == nil {
		t.Fatal("Adapt accepted a video file reference from another provider scope")
	}
	if _, _, err := Adapt(input(target), target); err != nil {
		t.Fatalf("Adapt rejected a same-scope video reference: %v", err)
	}
}

func TestAdaptOpenAIClientVideoOrigin(t *testing.T) {
	clientOrigin := content.Origin{Provider: "openai", API: openAIClientVideoAPI, Scope: "client"}
	videoBlock := content.VideoBlock(content.Source{ID: "checkout", Origin: clientOrigin})

	openAI := content.Origin{Provider: "openai", API: "openai.responses", Model: "gpt-6.3-astra", Scope: "any-scope"}
	if _, _, err := Adapt(llm.Input{
		Model:    "gpt-6.3-astra",
		Messages: []llm.Message{llm.UserMessage(llm.Block(videoBlock))},
	}, openAI); err != nil {
		t.Fatalf("Adapt rejected OpenAI client video reference on OpenAI Responses: %v", err)
	}

	for _, tc := range []struct {
		name   string
		block  content.Block
		target content.Origin
	}{
		{
			name:   "grok responses destination",
			block:  videoBlock,
			target: content.Origin{Provider: "grok", API: "openai.responses", Model: "grok-4.7", Scope: "s"},
		},
		{
			name:   "openai completions destination",
			block:  videoBlock,
			target: content.Origin{Provider: "openai", API: "openai.completions", Model: "gpt-6.3-astra", Scope: "s"},
		},
		{
			name:   "non-video block with client video origin",
			block:  content.ImageBlock(content.Source{ID: "img-1", Origin: clientOrigin}),
			target: openAI,
		},
		{
			name: "client video origin with unexpected model",
			block: content.VideoBlock(content.Source{
				ID:     "checkout",
				Origin: content.Origin{Provider: "openai", API: openAIClientVideoAPI, Model: "gpt-6.3-astra", Scope: "client"},
			}),
			target: openAI,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := Adapt(llm.Input{
				Model:    tc.target.Model,
				Messages: []llm.Message{llm.UserMessage(llm.Block(tc.block))},
			}, tc.target); err == nil {
				t.Fatalf("Adapt accepted invalid client video case %q", tc.name)
			}
		})
	}
}

func TestAdaptClientVideoToolCallReplay(t *testing.T) {
	origin := content.Origin{Provider: "openai", API: "openai.responses", Model: "gpt-6.3-astra", Scope: "scope"}
	raw := json.RawMessage(`{"type":"video_read_call","id":"vrc_1","call_id":"call_1","execution":"client","status":"completed","video_id":"checkout","start_seconds":1,"end_seconds":3,"compression":0.05}`)
	args := json.RawMessage(`{"video_id":"checkout","start_seconds":1,"end_seconds":3,"compression":0.05}`)
	makeInput := func(call tool.Call) llm.Input {
		return llm.Input{
			Model: "gpt-6.3-astra",
			Messages: []llm.Message{
				llm.UserMessage(llm.Text("Inspect")),
				llm.AssistantMessage(llm.Content{
					Kind:     llm.ContentToolCall,
					ToolCall: &call,
					Replay: &llm.Opaque{
						Version: 1,
						Origin:  origin,
						Type:    "video_read_call",
						Unit:    llm.OpaqueUnitItem,
						Raw:     raw,
					},
				}),
				llm.UserMessage(llm.Content{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResult{
						CallID: call.ID,
						Output: tool.TextOutput("unavailable"),
					},
				}),
			},
		}
	}

	if _, _, err := Adapt(makeInput(tool.Call{ID: "call_1", Name: "video_read", Args: args}), origin); err != nil {
		t.Fatalf("same-origin unedited video_read_call rejected: %v", err)
	}
	edited := tool.Call{ID: "call_1", Name: "video_read", Args: json.RawMessage(`{"video_id":"other"}`)}
	if _, _, err := Adapt(makeInput(edited), origin); err == nil {
		t.Fatal("edited video_read_call accepted")
	}
	otherModel := origin
	otherModel.Model = "gpt-6.2-astra"
	if _, _, err := Adapt(makeInput(tool.Call{ID: "call_1", Name: "video_read", Args: args}), otherModel); err == nil {
		t.Fatal("foreign-origin video_read_call accepted")
	}
}
