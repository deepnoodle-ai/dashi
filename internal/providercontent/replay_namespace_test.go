package providercontent

import (
	"encoding/json"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
)

// A Responses call to a function loaded by tool search names itself as
// its namespace, which moves to another provider; a real namespace does
// not.
func TestForeignResponsesCallNamespace(t *testing.T) {
	origin := content.Origin{Provider: "openai", API: "openai.responses", Model: "m"}
	other := content.Origin{Provider: "anthropic", API: "anthropic.messages", Model: "m"}
	for _, tc := range []struct {
		namespace string
		ok        bool
	}{{"lookup", true}, {"crm", false}} {
		messages := toolExchange("call_1")
		messages[0].Content[0].Replay = &llm.Opaque{
			Version: 1, Origin: origin, Type: "function_call", Unit: llm.OpaqueUnitItem,
			Raw: json.RawMessage(`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup",` +
				`"namespace":"` + tc.namespace + `","arguments":"{}","status":"completed"}`),
		}
		_, _, err := Adapt(llm.Input{Messages: messages}, other)
		if (err == nil) != tc.ok {
			t.Fatalf("namespace %s: err %v", tc.namespace, err)
		}
	}
}
