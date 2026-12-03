package session_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/dashitest"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

// History and NextHistory end a turn that loaded deferred tools with the
// loaded-tools message, so a host that saves History and starts again from
// it keeps the loaded set. The model never sees the message.
func TestHistoryKeepsLoadedToolsMessage(t *testing.T) {
	refund, err := tool.Func("refund", "Refund an order.",
		func(context.Context, tool.Call, struct{}) (tool.Outcome, error) {
			return tool.Succeeded("done"), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	tools := tool.DeferLoading(tool.List{refund})
	rec := dashi.NewMemoryRecorder()
	client := dashitest.NewClient(
		dashitest.CallTool("s1", dashi.SearchToolsTool, `{"names":["refund"]}`),
		dashitest.Reply("loaded"),
	)
	s := handle(rec, client)
	s.New = true
	s.Runner.Tools = tools
	sendAll(t, s, "find the refund tool")

	history, err := s.History(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.NextHistory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range [][]llm.Message{history, next} {
		last := h[len(h)-1]
		if last.Role != llm.RoleUser || last.Content[0].Kind != llm.ContentLoadedTools ||
			!slices.Equal(last.Content[0].LoadedTools, []string{"refund"}) {
			t.Fatalf("last message %+v; want the loaded-tools message", last)
		}
	}

	// Save History as JSON and start a new turn from it.
	saved, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	var resumed []llm.Message
	if err := json.Unmarshal(saved, &resumed); err != nil {
		t.Fatal(err)
	}
	client2 := dashitest.NewClient(dashitest.Reply("ok"))
	runner := dashi.Runner{Client: client2, Tools: tools}
	if _, err := runner.Run(t.Context(), dashi.Turn{}, dashi.Start{
		Agent:   dashi.Agent{Model: dashitest.Model},
		History: resumed,
		Input:   []llm.Message{llm.UserMessage(llm.Text("refund A1"))},
	}); err != nil {
		t.Fatal(err)
	}
	in := client2.Inputs()[0]
	if !slices.ContainsFunc(in.Tools, func(d tool.Definition) bool { return d.Name == "refund" }) {
		t.Fatalf("resumed call sent %v; want refund in full", in.Tools)
	}
	if n := loadedToolsMessages(in.Messages); n != 1 {
		t.Fatalf("request holds %d loaded-tools messages, want 1", n)
	}
}

func loadedToolsMessages(messages []llm.Message) int {
	n := 0
	for _, m := range messages {
		if m.Content[0].Kind == llm.ContentLoadedTools {
			n++
		}
	}
	return n
}
