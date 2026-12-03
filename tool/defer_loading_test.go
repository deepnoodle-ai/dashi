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

func TestDeferLoadingNamespaces(t *testing.T) {
	crm := tool.Namespace{Name: "crm", Description: "Customer records."}
	set := tool.List{
		{Definition: tool.Definition{Name: "a", Schema: []byte(`{}`), Namespace: crm}},
		{Definition: tool.Definition{Name: "b", Schema: []byte(`{}`)}},
	}
	namespaces := func(s tool.Toolset) []tool.Namespace {
		got, err := s.Tools(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var out []tool.Namespace
		for _, tl := range got {
			out = append(out, tl.Definition.Namespace)
		}
		return out
	}
	// Without WithNamespace each tool keeps its own, so a plain tool
	// stays flat.
	if got := namespaces(tool.DeferLoading(set)); got[0] != crm || got[1] != (tool.Namespace{}) {
		t.Fatalf("plain: %+v", got)
	}
	billing := tool.Namespace{Name: "billing", Description: "Invoices."}
	got := namespaces(tool.DeferLoading(set, tool.WithNamespace("billing", "Invoices.")))
	if got[0] != billing || got[1] != billing {
		t.Fatalf("WithNamespace: %+v", got)
	}
	// An empty name removes any namespace.
	if got := namespaces(tool.DeferLoading(set, tool.WithNamespace("", "ignored"))); got[0] != (tool.Namespace{}) || got[1] != (tool.Namespace{}) {
		t.Fatalf("empty name: %+v", got)
	}
	if set[0].Definition.Namespace != crm {
		t.Fatal("WithNamespace changed the wrapped set's definition")
	}
	bad := tool.Definition{Name: "a", Schema: []byte(`{}`), Namespace: tool.Namespace{Description: "x"}}
	if bad.Validate() == nil {
		t.Fatal("a namespace description without a name validated")
	}
}
