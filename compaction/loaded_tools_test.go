package compaction

import (
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
)

// Compaction keeps the last loaded-tools message ahead of the summary, so
// the next Turn still knows the loaded tools; the summary request and the
// fallback leave it out.
func TestCompactorKeepsLastLoadedToolsMessage(t *testing.T) {
	history := exchange(0, 100)
	history = append(history, llm.LoadedToolsMessage([]string{"refund"}))
	history = append(history, exchange(1, 100)...)
	history = append(history, llm.LoadedToolsMessage([]string{"refund", "lookup"}))
	history = append(history, exchange(2, 100)...)
	c := &Compactor{Policy: policyWith(100_000), TailFraction: -1}
	s, err := c.Start(t.Context(), history, llm.Usage{})
	if err != nil {
		t.Fatal(err)
	}
	kept := s.Compaction.Keep[:s.Compaction.SummaryAt]
	if len(kept) != 1 || !slices.Equal(kept[0].Content[0].LoadedTools, []string{"refund", "lookup"}) {
		t.Fatalf("kept %+v", kept)
	}
	if strings.Contains(s.Input[0].Text(), "lookup") || strings.Contains(s.Compaction.SummaryFallback, "lookup") {
		t.Fatal("the summary request or fallback holds the loaded-tools message")
	}
}
