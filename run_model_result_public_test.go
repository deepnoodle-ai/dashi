package dashi_test

import (
	"context"
	"testing"

	"github.com/deepnoodle-ai/dashi"
	"github.com/deepnoodle-ai/dashi/dashitest"
	"github.com/deepnoodle-ai/dashi/llm"
)

// Anthropic ends a response with schema_enforcement_failed when its output
// never matched the schema. The text is not accepted, even when it parses,
// and BeforeFinish sees why and can ask again.
func TestSchemaEnforcementFailureReachesBeforeFinish(t *testing.T) {
	failed := dashitest.Reply(`{"name":"Ada"}`)
	failed.Stop = llm.Stop{
		Kind: llm.ClassifyStopReason("schema_enforcement_failed"),
		Raw:  "schema_enforcement_failed",
	}
	client := dashitest.NewClient(failed, dashitest.Reply(`{"name":"Grace"}`))
	failures := 0
	runner := dashi.Runner{
		Client: client,
		Hooks: dashi.Hooks{BeforeFinish: []dashi.FinishHook{{
			Name: "retry",
			Func: func(_ context.Context, plan dashi.FinishPlan) (dashi.FinishDecision, error) {
				if plan.OutputErr == nil {
					return dashi.FinishDecision{}, nil
				}
				failures++
				return dashi.FinishDecision{AddMessages: []dashi.ContextItem{{
					Name:    "retry",
					Origin:  dashi.ContextRuntime,
					Message: llm.UserMessage(llm.Text("Answer again.")),
				}}}, nil
			},
		}}},
	}
	result, err := runner.Run(t.Context(), dashi.Turn{ID: "schema-stop"}, dashi.Start{
		CommandID:    "start",
		Agent:        dashi.Agent{Model: dashitest.Model},
		Input:        []llm.Message{llm.UserMessage(llm.Text("Name someone."))},
		OutputSchema: []byte(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":false}`),
	})
	if err != nil || result.Stop.Kind != dashi.StopCompleted {
		t.Fatalf("stop=%+v err=%v", result.Stop, err)
	}
	if failures != 1 || len(client.Inputs()) != 2 {
		t.Fatalf("failures=%d model calls=%d", failures, len(client.Inputs()))
	}
}
