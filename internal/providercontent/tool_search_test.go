package providercontent

import (
	"reflect"
	"slices"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/tool"
)

func TestFitDeferLoading(t *testing.T) {
	input := llm.Input{
		Model: "m",
		Tools: []tool.Definition{
			{Name: "a", DeferLoading: true},
			{Name: "b", DeferLoading: true, Kind: tool.KindProviderTool, ProviderTool: &tool.ProviderToolSpec{Type: "x"}},
			{Name: "c"},
			{Name: "d", DeferLoading: true},
		},
		OfferedLoadedTools: []string{"d"},
	}
	functions := func(d tool.Definition) bool { return d.ProviderTool == nil }
	deferred := func(r llm.Input) []string {
		var names []string
		for _, d := range r.Tools {
			if d.DeferLoading {
				names = append(names, d.Name)
			}
		}
		return names
	}
	for _, tt := range []struct {
		name     string
		support  llm.Support
		canDefer func(tool.Definition) bool
		want     []string
	}{
		{"supported", llm.SupportSupported, functions, []string{"a", "d"}},
		{"unknown", llm.SupportUnknown, functions, nil},
		{"unsupported", llm.SupportUnsupported, functions, nil},
		{"no tool search", llm.SupportSupported, nil, nil},
	} {
		got := FitDeferLoading(input, tt.support, tt.canDefer)
		if !slices.Equal(deferred(got), tt.want) {
			t.Errorf("%s: deferred %v, want %v", tt.name, deferred(got), tt.want)
		}
		// The loaded tool d is not ignored deferral.
		ignored := DeferLoadingIgnored(input, got)
		wantIgnored := []string{"b"}
		if tt.want == nil {
			wantIgnored = []string{"a", "b"}
		}
		if !slices.Equal(ignored, wantIgnored) {
			t.Errorf("%s: ignored %v, want %v", tt.name, ignored, wantIgnored)
		}
	}
	if !input.Tools[0].DeferLoading {
		t.Fatal("FitDeferLoading changed its input")
	}
}

func TestToolSearchReplayKeepsCalledLoadedToolDeferred(t *testing.T) {
	tools := []tool.Definition{
		{Name: "a"},
		{Name: "x", DeferLoading: true},
		{Name: "y", DeferLoading: true},
	}
	call := llm.AssistantMessage(llm.Content{
		Kind: llm.ContentToolCall, ToolCall: &tool.Call{ID: "c1", Name: "x"},
	})
	// The model called x directly, without a search: x stays deferred in
	// place, so the tools are unchanged.
	_, got, _ := toolSearchReplay(llm.Input{
		Tools: tools, OfferedLoadedTools: []string{"x"},
		Messages: []llm.Message{llm.UserMessage(llm.Text("hi")), call},
	}, content.Origin{}, "search")
	if !reflect.DeepEqual(got, tools) {
		t.Fatalf("called: tools %+v, want %+v", got, tools)
	}
	// No call and no search pair: x is sent in full, after the others.
	_, got, _ = toolSearchReplay(llm.Input{
		Tools: tools, OfferedLoadedTools: []string{"x"},
		Messages: []llm.Message{llm.UserMessage(llm.Text("hi"))},
	}, content.Origin{}, "search")
	want := []tool.Definition{{Name: "a"}, {Name: "y", DeferLoading: true}, {Name: "x"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("not called: tools %+v, want %+v", got, want)
	}
}
