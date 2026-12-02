package toolsearch

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/deepnoodle-ai/dashi/tool"
)

func TestAutomaticDescription(t *testing.T) {
	defs := []tool.Definition{
		{Name: "get_order", Description: "Look up an order by its number. Needs an ID."},
		{Name: "ping"},
	}
	if got := AutomaticDescription(defs); got != "get_order: Look up an order by its number; ping." {
		t.Fatalf("got %q", got)
	}
	// Past the limit it cuts at an entry boundary and counts the rest.
	var many []tool.Definition
	for i := range 40 {
		many = append(many, tool.Definition{
			Name: fmt.Sprintf("tool_%02d", i), Description: "Does one useful thing for the user.",
		})
	}
	got := AutomaticDescription(many)
	if n := utf8.RuneCountInString(got); n > AutomaticDescriptionLimit || n < AutomaticDescriptionLimit-60 {
		t.Fatalf("length %d: %q", n, got)
	}
	kept := strings.Count(got, "; ")
	if !strings.HasSuffix(got, fmt.Sprintf("; and %d more.", 40-kept)) ||
		!strings.Contains(got, fmt.Sprintf("tool_%02d: Does one useful thing for the user; and", kept-1)) {
		t.Fatalf("cut %q", got)
	}
}

func TestNamespacesMergeNameAndClear(t *testing.T) {
	ns := func(name, desc string) tool.Namespace { return tool.Namespace{Name: name, Description: desc} }
	defs := []tool.Definition{
		{Name: "lookup", Namespace: ns("crm", "")},                                     // not deferred: flat
		{Name: "a", DeferLoading: true, Namespace: ns("crm", "")},                      // description from b
		{Name: "b", DeferLoading: true, Namespace: ns("crm", "Customer records.")},     // first nonempty
		{Name: "c", DeferLoading: true, Namespace: ns("crm", "Other words.")},          // merged
		{Name: "d", DeferLoading: true, Namespace: ns("orders", "")},                   // automatic
		{Name: "e", DeferLoading: true, Namespace: ns("lookup", "Named like a tool.")}, // renamed
		{Name: "f", DeferLoading: true},                                                // flat deferred
	}
	out, merged := Namespaces(defs)
	want := []tool.Namespace{
		{}, ns("crm", "Customer records."), ns("crm", "Customer records."), ns("crm", "Customer records."),
		ns("orders", "d."), ns("lookup_tools", "Named like a tool."), {},
	}
	for i, d := range out {
		if d.Namespace != want[i] {
			t.Errorf("%s: %+v, want %+v", d.Name, d.Namespace, want[i])
		}
	}
	if len(merged) != 1 || merged[0] != "crm" {
		t.Fatalf("merged %v", merged)
	}
	if defs[0].Namespace.Name != "crm" {
		t.Fatal("Namespaces changed its input")
	}
	again, merged := Namespaces(out)
	for i := range again {
		if again[i].Namespace != out[i].Namespace {
			t.Fatalf("second pass changed %s: %+v", again[i].Name, again[i].Namespace)
		}
	}
	if len(merged) != 0 {
		t.Fatalf("second pass merged %v", merged)
	}
}
