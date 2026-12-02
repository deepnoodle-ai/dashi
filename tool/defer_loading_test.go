package tool_test

import (
	"context"
	"testing"

	"github.com/deepnoodle-ai/dashi/tool"
)

type growing struct{ tools []tool.Tool }

func (g *growing) Tools(context.Context) ([]tool.Tool, error) { return g.tools, nil }

func TestDeferLoadingMarksEveryToolOnEachCall(t *testing.T) {
	set := &growing{tools: []tool.Tool{{Definition: tool.Definition{Name: "a", Schema: []byte(`{}`)}}}}
	deferred := tool.DeferLoading(set)
	got, err := deferred.Tools(t.Context())
	if err != nil || len(got) != 1 || !got[0].Definition.DeferLoading {
		t.Fatalf("got %+v err %v", got, err)
	}
	if set.tools[0].Definition.DeferLoading {
		t.Fatal("DeferLoading changed the wrapped set's definition")
	}
	// A tool the set adds later, as after an MCP refresh, is deferred too.
	set.tools = append(set.tools, tool.Tool{Definition: tool.Definition{Name: "b", Schema: []byte(`{}`)}})
	got, _ = deferred.Tools(t.Context())
	if len(got) != 2 || !got[1].Definition.DeferLoading {
		t.Fatalf("later tool not deferred: %+v", got)
	}
	if got, err := tool.DeferLoading(nil).Tools(t.Context()); err != nil || got != nil {
		t.Fatalf("nil set: %v %v", got, err)
	}
}
