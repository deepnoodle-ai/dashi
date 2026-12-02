package toolsearch

import (
	"slices"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/tool"
)

func TestShortDescriptionCutsAtFirstSentence(t *testing.T) {
	long := strings.Repeat("word ", 40)
	for _, tc := range []struct{ in, want string }{
		{"Refund an order. Use it when asked.", "Refund an order."},
		{"Refund v1.2 orders", "Refund v1.2 orders"},
		{"Look up a customer\nSecond line.", "Look up a customer"},
		{"Ready? Then go", "Ready?"},
		{"  ", ""},
		{long, strings.TrimSpace(long[:120])},
	} {
		got := ShortDescription(tc.in)
		if got != tc.want || len(got) > ShortDescriptionLimit {
			t.Errorf("ShortDescription(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestWordsSplitsNamesAndCase(t *testing.T) {
	got := Words("getCustomer_orders-v2 HTTPServer")
	want := []string{"get", "customer", "orders", "v2", "http", "server"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
}

func TestRankPrefersBetterMatches(t *testing.T) {
	defs := []tool.Definition{
		{Name: "send_email", Description: "Send an email to a customer.", Schema: []byte(`{}`)},
		{Name: "refund_order", Description: "Refund a customer order.",
			Schema: []byte(`{"type":"object","properties":{"order_id":{"description":"The order to refund."}}}`)},
		{Name: "get_weather", Description: "Current weather for a city.", Schema: []byte(`{}`)},
	}
	if got := Rank(defs, "refund the order", 5); len(got) == 0 || got[0] != "refund_order" {
		t.Fatalf("got %q", got)
	}
	if got := Rank(defs, "customer", 1); len(got) != 1 {
		t.Fatalf("limit not applied: %q", got)
	}
	if got := Rank(defs, "zebra", 5); got != nil {
		t.Fatalf("no match returned %q", got)
	}
	if got := Rank(defs, "city weather", 5); !slices.Equal(got, []string{"get_weather"}) {
		t.Fatalf("got %q", got)
	}
}
