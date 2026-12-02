package responses

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
)

// "max" reaches only a model whose evidence lists it. A model without
// evidence adjusts to the API's highest level, "xhigh".
func TestPrepareSendsMaxEffortOnlyWithModelEvidence(t *testing.T) {
	endpoint := "https://fixture.test/v1/responses"
	listed := summaryModel(endpoint, llm.SupportUnknown)
	listed.Capabilities.ReasoningEfforts = []string{"low", "medium", "high", "xhigh", "max"}
	client, err := New(Config{
		Provider:         "fixture",
		Endpoint:         endpoint,
		CapabilityPolicy: llm.CapabilityAdjust,
		Models:           map[string]llm.ModelInfo{"fixture": listed},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model, want string
		adjusted    bool
	}{
		{model: "fixture", want: "max"},
		{model: "unlisted", want: "xhigh", adjusted: true},
	} {
		t.Run(tc.model, func(t *testing.T) {
			request, err := client.Prepare(t.Context(), llm.Input{
				Model:    tc.model,
				Messages: []llm.Message{llm.UserMessage(llm.Text("Hi"))},
				Settings: llm.Settings{
					Reasoning: &llm.ReasoningSettings{Effort: "max"},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Reasoning struct {
					Effort string `json:"effort"`
				} `json:"reasoning"`
			}
			if err := json.Unmarshal(request.Body(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Reasoning.Effort != tc.want {
				t.Fatalf("effort = %q, want %q", body.Reasoning.Effort, tc.want)
			}
			adjusted := slices.ContainsFunc(request.Adjustments(), func(a llm.Adjustment) bool {
				return a.Field == llm.SettingReasoning
			})
			if adjusted != tc.adjusted {
				t.Fatalf("adjustments = %v, want adjusted %v",
					request.Adjustments(), tc.adjusted)
			}
		})
	}
}
