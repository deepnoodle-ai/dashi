package gemini_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/google/gemini"
)

// A Runner takes the Interactions client the same way it takes gemini.New:
// the switch is the one constructor line. Here a local server stands in for
// Google; without Endpoint and Provider the client calls Google with
// GEMINI_API_KEY.
func ExampleNewInteractions() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Println("stateless request:", strings.Contains(string(body), `"store":false`))
		_, _ = io.WriteString(w, `{"object":"interaction","model":"gemini-3.8-flash","status":"completed",`+
			`"steps":[{"type":"thought","signature":"c2ln"},`+
			`{"type":"model_output","content":[{"type":"text","text":"Paris is sunny."}]}],`+
			`"usage":{"total_input_tokens":12,"total_output_tokens":4,"total_thought_tokens":20}}`)
	}))
	defer server.Close()

	// Was: client, err := gemini.New(gemini.Config{})
	client, err := gemini.NewInteractions(gemini.InteractionsConfig{
		Provider: "google",
		APIKey:   "key",
		Endpoint: server.URL + "/v1beta/interactions",
	})
	if err != nil {
		panic(err)
	}
	runner := dashi.Runner{Client: client}
	out, err := runner.Run(context.Background(), dashi.Turn{}, dashi.Start{
		Agent: dashi.Agent{Model: "gemini-3.8-flash"},
		Input: []llm.Message{llm.UserMessage(llm.Text("What is the weather in Paris?"))},
	})
	if err != nil {
		panic(err)
	}
	fmt.Println(client.API())
	fmt.Println(out.Reply)
	fmt.Println("output tokens:", out.Spend.Usage.OutputTokens)
	// Output:
	// stateless request: true
	// google.interactions
	// Paris is sunny.
	// output tokens: 24
}
