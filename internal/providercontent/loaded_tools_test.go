package providercontent

import (
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
)

func TestAdaptDropsLoadedToolsMessageWithoutChange(t *testing.T) {
	origin := content.Origin{Provider: "anthropic", API: "anthropic.messages", Model: "m"}
	input := llm.Input{
		Model: "m",
		Messages: []llm.Message{
			llm.UserMessage(llm.Text("one")),
			llm.AssistantMessage(llm.Text("ok")),
			llm.LoadedToolsMessage([]string{"refund"}),
			llm.UserMessage(llm.Text("two")),
		},
	}
	out, changes, err := Adapt(input, origin)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 0 || len(out.Messages) != 3 ||
		out.Messages[2].Text() != "two" {
		t.Fatalf("messages=%+v changes=%+v", out.Messages, changes)
	}
}
