package realtimewire_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/deepnoodle-ai/dashi/providers/google/geminilive"
	"github.com/deepnoodle-ai/dashi/providers/grok/voice"
)

// The public clients embed *realtimewire.Client, so every exported method
// on it becomes their public API. Only the methods listed here may.
func TestPublicClientMethodSets(t *testing.T) {
	for typ, allowed := range map[reflect.Type][]string{
		reflect.TypeFor[*geminilive.Client](): {"Connect", "GoString", "Listen", "ListenModelInfo", "String"},
		reflect.TypeFor[*voice.Client]():      {"Connect", "GoString", "String"},
	} {
		for i := range typ.NumMethod() {
			if name := typ.Method(i).Name; !slices.Contains(allowed, name) {
				t.Errorf("%v has unexpected public method %s", typ, name)
			}
		}
	}
}
