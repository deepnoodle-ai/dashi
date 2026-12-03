package gemini

import (
	"encoding/json"
	"slices"
	"testing"
)

// A tool_search_result names each loaded function either bare, as Google's
// reference shows, or with the "default_api:" prefix seen live. Both give
// the Dashi tool name; other colons stay.
func TestLoadedTools(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      []string
	}{
		{"bare", `{"result":[{"name":"get_weather"}]}`, []string{"get_weather"}},
		{"prefixed", `{"result":[{"name":"default_api:get_weather"}]}`, []string{"get_weather"}},
		{"mixed duplicate", `{"result":[{"name":"get_weather"},{"name":"default_api:get_weather"}]}`, []string{"get_weather"}},
		{"other colon", `{"result":[{"name":"crm:lookup"}]}`, []string{"crm:lookup"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadedTools(json.RawMessage(tc.raw)); !slices.Equal(got, tc.want) {
				t.Fatalf("loadedTools = %v, want %v", got, tc.want)
			}
		})
	}
}
