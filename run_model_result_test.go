package dashi

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/content"
	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/providers/anthropic/messages"
	"github.com/deepnoodle-ai/dashi/providers/openai/completions"
	"github.com/deepnoodle-ai/dashi/providers/openai/responses"
)

func TestKnownProviderRejectionCanContinueWithNewModelCall(t *testing.T) {
	client := &scriptedClient{
		results: []llm.Result{{}, final("done")},
		errors: []error{
			&llm.Error{
				Provider:   "test",
				Category:   llm.ErrorRateLimited,
				Status:     429,
				SendStatus: llm.SendStatusProviderRejected,
			},
		},
	}
	rec := NewMemoryRecorder()
	first, err := start(t, client, nil, rec, Hooks{})
	if err != nil || first.Stop.Kind != StopFailed || len(first.Pending) != 0 || client.sends != 1 {
		t.Fatalf("first=%+v err=%v sends=%d", first, err, client.sends)
	}
	finished := first.Turn.Steps[len(first.Turn.Steps)-2]
	if finished.Kind != StepModelCallFinished || finished.Model.SendStatus != llm.SendStatusProviderRejected || finished.Model.ResultUnknown {
		t.Fatalf("finish=%+v", finished)
	}
	second, err := (Runner{
		Client:   client,
		Recorder: rec,
	}).Run(t.Context(), first.Turn, Continue{CommandID: "retry"})
	if err != nil || second.Stop.Kind != StopCompleted || client.sends != 2 {
		t.Fatalf("second=%+v err=%v sends=%d", second, err, client.sends)
	}
}

func TestUnknownProviderFailureRequiresEvidenceBeforeRetry(t *testing.T) {
	client := &scriptedClient{
		results: []llm.Result{{}, final("done")},
		errors:  []error{errors.New("connection lost")},
	}
	rec := NewMemoryRecorder()
	first, err := start(t, client, nil, rec, Hooks{})
	if err != nil || first.Stop.Kind != StopResultUnknown || client.sends != 1 {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	if _, err := (Runner{
		Client:   client,
		Recorder: rec,
	}).Run(
		t.Context(),
		first.Turn,
		Continue{CommandID: "unsafe-retry"},
	); err == nil || client.sends != 1 {
		t.Fatalf("result unknown attempt retried: err=%v sends=%d", err, client.sends)
	}
	proved, err := (Runner{
		Client:   client,
		Recorder: rec,
	}).Run(
		t.Context(),
		first.Turn,
		Resolve{
			CommandID: "proof",
			CallID:    "t1:model:1",
			ModelFailure: &ModelFailure{
				SendStatus: llm.SendStatusNotSent,
				Reason:     "no dispatch",
				Evidence:   "host dispatch log 42",
			},
		},
	)
	if err != nil || !proved.ReadyToContinue || len(proved.Pending) != 0 ||
		client.sends != 1 {
		t.Fatalf("proof=%+v err=%v sends=%d", proved, err, client.sends)
	}
	retried, err := (Runner{
		Client:   client,
		Recorder: rec,
	}).Run(t.Context(), proved.Turn, Continue{CommandID: "retry"})
	if err != nil || retried.Stop.Kind != StopCompleted || client.sends != 2 {
		t.Fatalf("retry=%+v err=%v sends=%d", retried, err, client.sends)
	}
}

func TestPartialProviderFailureStaysResultUnknownDespiteRejectionLabel(
	t *testing.T,
) {
	client := &scriptedClient{
		results: []llm.Result{
			{
				Message: llm.AssistantMessage(llm.Text("partial")),
				Usage:   &llm.Usage{InputTokens: 4},
			},
		},
		errors: []error{
			&llm.Error{
				Provider:   "test",
				Category:   llm.ErrorInvalidRequest,
				Status:     400,
				SendStatus: llm.SendStatusProviderRejected,
			},
		},
	}
	rec := NewMemoryRecorder()
	first, err := start(t, client, nil, rec, Hooks{})
	if err != nil || first.Stop.Kind != StopResultUnknown {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	view, err := first.Turn.View()
	if err != nil || view.Spend.Usage.InputTokens != 4 {
		t.Fatalf("usage=%+v err=%v", view.Spend.Usage, err)
	}
	falseProof, err := (Runner{
		Client:   client,
		Recorder: rec,
	}).Run(
		t.Context(),
		first.Turn,
		Resolve{
			CommandID: "false-proof",
			CallID:    "t1:model:1",
			ModelFailure: &ModelFailure{
				SendStatus: llm.SendStatusNotSent,
				Reason:     "not sent",
				Evidence:   "claim",
			},
		},
	)
	if !isRefusal(err) {
		t.Fatalf(
			"partial response accepted as non-dispatch: out=%+v err=%v",
			falseProof,
			err,
		)
	}
}

func TestProviderContextLimitRecordsTypedLimitAndEnds(t *testing.T) {
	result := final("cut")
	result.Stop.Kind = llm.StopContextLimit
	client := &scriptedClient{results: []llm.Result{result}}
	out, err := (Runner{Client: client}).Run(t.Context(), Turn{ID: "t1"}, startInput())
	if err != nil || out.Stop.Limit == nil ||
		out.Stop.Limit.Kind != LimitContextWindow || !out.Stop.Ended ||
		out.Next() != NextNone {
		t.Fatalf("stop=%+v err=%v", out.Stop, err)
	}
}

// A reply cut off at its max_tokens setting stops limited with
// StopReasonMaxTokens and no Limit, so a host cannot mistake it for the
// turn's output-token budget. AddMessages then Continue sends a request that
// ends with the host's user message, not the cut-off reply (a prefill many
// models reject), and a BeforeModel hook can raise max_tokens for it.
func TestMaxTokensReplyStopsLimited(t *testing.T) {
	cut := final("partial")
	cut.Stop = llm.Stop{Kind: llm.StopOutputLimit, Raw: "max_tokens"}
	client := &scriptedClient{results: []llm.Result{cut, final("done")}}
	rec := NewMemoryRecorder()
	runner := Runner{Client: client, Recorder: rec}
	first, err := start(t, client, nil, rec, Hooks{})
	if err != nil || first.Stop.Kind != StopLimited ||
		first.Stop.Reason != StopReasonMaxTokens || first.Stop.Limit != nil ||
		first.Stop.Ended || !first.ReadyToContinue || first.Next() != NextFix {
		t.Fatalf("first: stop=%+v ready=%t next=%s err=%v",
			first.Stop, first.ReadyToContinue, first.Next(), err)
	}
	added, err := runner.Run(t.Context(), first.Turn, AddMessages{
		CommandID: "add",
		Items:     []ContextItem{{Message: llm.UserMessage(llm.Text("go on, briefly"))}},
	})
	if err != nil || client.sends != 1 {
		t.Fatalf("add: stop=%+v err=%v sends=%d", added.Stop, err, client.sends)
	}
	raise := ModelHook{Name: "raise", Func: func(_ context.Context, plan ModelPlan) (ModelDecision, error) {
		settings := plan.Input.Settings
		settings.MaxTokens = 4096
		return ModelDecision{Settings: &settings}, nil
	}}
	second, err := runner.Run(
		t.Context(), added.Turn, Continue{CommandID: "again"}, WithHooks(raise.Hooks()),
	)
	if err != nil || second.Stop.Kind != StopCompleted || client.sends != 2 {
		t.Fatalf("second: stop=%+v err=%v sends=%d", second.Stop, err, client.sends)
	}
	in := client.inputs[1]
	n := len(in.Messages)
	prev, last := in.Messages[n-2], in.Messages[n-1]
	if in.Settings.MaxTokens != 4096 ||
		prev.Role != llm.RoleAssistant || prev.Text() != "partial" ||
		last.Role != llm.RoleUser || !strings.Contains(last.Text(), "go on, briefly") {
		t.Fatalf("second input: max_tokens=%d prev=%s %q last=%s %q",
			in.Settings.MaxTokens, prev.Role, prev.Text(), last.Role, last.Text())
	}
	if hasMaxTokensReminder(in.Messages) {
		t.Fatalf("a reminder followed the host's message: %+v", in.Messages)
	}
}

// A plain Continue after a reply cut off at its max_tokens setting ends the
// next request with a recorded-derived reminder, not the cut-off reply, so
// models without assistant prefill and Anthropic with reasoning accept it,
// and replay gives the same request.
func TestMaxTokensPlainContinueEndsWithReminder(t *testing.T) {
	cut := final("partial")
	cut.Stop = llm.Stop{Kind: llm.StopOutputLimit, Raw: "max_tokens"}
	client := &scriptedClient{results: []llm.Result{cut, final("done")}}
	rec := NewMemoryRecorder()
	runner := Runner{Client: client, Recorder: rec}
	first, err := start(t, client, nil, rec, Hooks{})
	if err != nil || first.Next() != NextFix {
		t.Fatalf("first: stop=%+v err=%v", first.Stop, err)
	}
	second, err := runner.Run(t.Context(), first.Turn, Continue{CommandID: "again"})
	if err != nil || second.Stop.Kind != StopCompleted || client.sends != 2 {
		t.Fatalf("second: stop=%+v err=%v sends=%d", second.Stop, err, client.sends)
	}
	in := client.inputs[1]
	n := len(in.Messages)
	prev, last := in.Messages[n-2], in.Messages[n-1]
	if prev.Role != llm.RoleAssistant || prev.Text() != "partial" ||
		last.Role != llm.RoleUser || len(last.Content) != 1 ||
		last.Content[0].Reminder == nil ||
		last.Content[0].Reminder.Content != maxTokensText {
		t.Fatalf("second input: prev=%s %q last=%+v", prev.Role, prev.Text(), last)
	}
	// The reminder is for the continued call only: the recorded turn, and
	// the history a later turn builds from it, do not carry it.
	all, err := TurnMessages(second.Turn)
	if err != nil {
		t.Fatal(err)
	}
	if hasMaxTokensReminder(all) {
		t.Fatalf("turn messages carry the reminder: %+v", all)
	}
	history, warnings := BuildHistory([]Turn{second.Turn})
	if len(warnings) != 0 || hasMaxTokensReminder(history) {
		t.Fatalf("history: %+v warnings=%v", history, warnings)
	}
	client.results = append(client.results, final("next done"))
	third, err := runner.Run(t.Context(), Turn{ID: "t2"}, Start{
		CommandID: "next",
		Agent:     testAgent(),
		History:   history,
		Input:     []llm.Message{llm.UserMessage(llm.Text("next"))},
	})
	if err != nil || third.Stop.Kind != StopCompleted ||
		hasMaxTokensReminder(client.inputs[2].Messages) {
		t.Fatalf("new turn: stop=%+v err=%v input=%+v", third.Stop, err, client.inputs[len(client.inputs)-1])
	}

	anthropic, err := messages.New(messages.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model     string
		reasoning *llm.ReasoningSettings
	}{
		{model: "claude-opus-5-5"},
		{model: "claude-sonnet-4-6", reasoning: &llm.ReasoningSettings{BudgetTokens: 2048}},
	} {
		input := in
		input.Model = tc.model
		input.Settings = llm.Settings{Reasoning: tc.reasoning}
		if _, err := anthropic.Prepare(t.Context(), input); err != nil {
			t.Fatalf("%s: Prepare rejected the request: %v", tc.model, err)
		}
		withoutReminder := input
		withoutReminder.Messages = input.Messages[:n-1]
		if _, err := anthropic.Prepare(t.Context(), withoutReminder); err == nil {
			t.Fatalf("%s: Prepare accepted a prefill; the test no longer covers the issue", tc.model)
		}
	}
}

// The history of a continued turn holds two assistant messages back to
// back: the cut-off reply, then the continuation. Each in-repo adapter
// prepares a later request from that history and sends both replies in
// order. The Anthropic API joins consecutive same-role turns; OpenAI Chat
// Completions and Responses accept consecutive assistant items. The Gemini
// module checks the same shape in its own test.
func TestMaxTokensContinuedHistoryPrepares(t *testing.T) {
	history := []llm.Message{
		llm.UserMessage(llm.Text("hi")),
		llm.AssistantMessage(llm.Text("partial")),
		llm.AssistantMessage(llm.Text("continued")),
	}
	input := llm.Input{
		Messages: append(history, llm.UserMessage(llm.Text("next"))),
		Settings: llm.Settings{MaxTokens: 4096},
	}
	anthropic, err := messages.New(messages.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	chat, err := completions.New(completions.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := responses.New(responses.Config{APIKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		client    llm.Client
		model     string
		reasoning *llm.ReasoningSettings
	}{
		{name: "anthropic", client: anthropic, model: "claude-opus-5-5"},
		{name: "anthropic", client: anthropic, model: "claude-sonnet-4-6", reasoning: &llm.ReasoningSettings{BudgetTokens: 2048}},
		{name: "chat", client: chat, model: "gpt-6-luna"},
		{name: "responses", client: resp, model: "gpt-6-luna"},
	} {
		in := input
		in.Model = tc.model
		in.Settings.Reasoning = tc.reasoning
		req, err := tc.client.Prepare(t.Context(), in)
		if err != nil {
			t.Fatalf("%s %s: Prepare rejected the history: %v", tc.name, tc.model, err)
		}
		body := string(req.Body())
		i, j := strings.Index(body, "partial"), strings.Index(body, "continued")
		if i < 0 || j < i || !strings.Contains(body[j:], "next") {
			t.Fatalf("%s %s: body lost the replies' order: %s", tc.name, tc.model, body)
		}
	}
}

func hasMaxTokensReminder(messages []llm.Message) bool {
	for _, m := range messages {
		for _, c := range m.Content {
			if c.Reminder != nil && c.Reminder.Content == maxTokensText {
				return true
			}
		}
	}
	return false
}

// Cancel after a Continue that dispatched nothing ends the turn, and the
// ended turn's messages carry no max_tokens reminder.
func TestMaxTokensCancelAfterUndispatchedContinue(t *testing.T) {
	cut := final("partial")
	cut.Stop = llm.Stop{Kind: llm.StopOutputLimit, Raw: "max_tokens"}
	client := &scriptedClient{results: []llm.Result{cut}}
	rec := NewMemoryRecorder()
	runner := Runner{Client: client, Recorder: rec}
	first, err := start(t, client, nil, rec, Hooks{})
	if err != nil || first.Next() != NextFix {
		t.Fatalf("first: stop=%+v err=%v", first.Stop, err)
	}
	block := ModelHook{Name: "block", Func: func(context.Context, ModelPlan) (ModelDecision, error) {
		return ModelDecision{}, errors.New("blocked")
	}}
	second, _ := runner.Run(t.Context(), first.Turn, Continue{CommandID: "again"}, WithHooks(block.Hooks()))
	if client.sends != 1 {
		t.Fatalf("continue dispatched a call: sends=%d", client.sends)
	}
	cancelled, err := runner.Run(t.Context(), second.Turn, Cancel{CommandID: "stop"})
	if err != nil || !cancelled.Stop.Ended {
		t.Fatalf("cancel: stop=%+v err=%v", cancelled.Stop, err)
	}
	all, err := TurnMessages(cancelled.Turn)
	if err != nil || hasMaxTokensReminder(all) {
		t.Fatalf("turn messages: %+v err=%v", all, err)
	}
}

// limitClient is a scriptedClient whose model has a known output limit.
type limitClient struct {
	scriptedClient
	limit   int
	support llm.Support
}

func (c *limitClient) ModelInfo(string) (llm.ModelInfo, bool) {
	return llm.ModelInfo{Capabilities: llm.Capabilities{
		MaxOutputTokens: c.limit,
		Features:        map[llm.Feature]llm.Support{llm.FeatureMaxTokens: c.support},
	}}, true
}

// An unset MaxTokens means the model's full output limit, except where the
// whole allowance is reserved before the reply exists.
func TestBoundedOutput(t *testing.T) {
	capped := &Budget{MaxCost: &Money{Amount: 1, Currency: "USD"}}
	for _, tc := range []struct {
		name          string
		limit, window int
		budget        *Budget
		want          int
	}{
		{name: "full limit", limit: 128_000},
		{name: "token budget", limit: 128_000, budget: &Budget{MaxOutputTokens: 1}},
		{name: "unknown limit", window: 1_000_000, budget: capped},
		{name: "cost cap", limit: 128_000, budget: capped, want: llm.DefaultMaxTokens},
		{name: "cost cap, small model", limit: 8192, budget: capped},
		{name: "large window", limit: 128_000, window: 1_000_000},
		{name: "medium window", limit: 128_000, window: 400_000, want: 100_000},
		{name: "small window", limit: 64_000, window: 100_000, want: llm.DefaultMaxTokens},
	} {
		r := &runtime{runner: Runner{Client: &limitClient{limit: tc.limit}}}
		s := &replayState{ActiveCompactionWindow: tc.window}
		s.Budget = tc.budget
		if got := r.boundedOutput(s); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A model that rejects an output limit is not sent one.
func TestBoundedOutputSkipsAModelWithoutALimitSetting(t *testing.T) {
	client := &limitClient{limit: 128_000, support: llm.SupportUnsupported}
	r := &runtime{runner: Runner{Client: client}}
	if got := r.boundedOutput(&replayState{ActiveCompactionWindow: 200_000}); got != 0 {
		t.Fatalf("max tokens = %d, want none", got)
	}
}

// A reply cut off before it has anything to show must not lead to the same
// request again.
func TestReplyCutOffWithNothingToShow(t *testing.T) {
	cut := callResult("call-1", "lookup")
	cut.Stop = llm.Stop{Kind: llm.StopOutputLimit, Raw: "max_tokens"}
	client := &scriptedClient{results: []llm.Result{cut, final("done")}}
	rec := NewMemoryRecorder()
	first, err := start(t, client, nil, rec, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	second, err := (Runner{Client: client, Recorder: rec}).Run(t.Context(), first.Turn, Continue{CommandID: "again"})
	if err != nil || second.Stop.Kind != StopCompleted || !hasMaxTokensReminder(client.inputs[1].Messages) {
		t.Fatalf("stop=%+v err=%v messages=%+v", second.Stop, err, client.inputs[1].Messages)
	}
}

// A reply can be cut off inside a tool call, also after calls that finished.
// None of them run, and Continue sends only what a provider accepts back.
func TestReplyCutOffInsideAToolCall(t *testing.T) {
	unfinished := func(kind, raw string) *llm.Opaque {
		return &llm.Opaque{
			Version: 1, Partial: true, Type: kind, Unit: llm.OpaqueUnitContentBlock, Raw: []byte(raw),
			Origin: content.Origin{Provider: "test", API: "test.chat", Model: "fixture", Scope: "fixture"},
		}
	}
	cut := callResult("call-1", "lookup")
	cut.Stop = llm.Stop{Kind: llm.StopOutputLimit, Raw: "max_tokens"}
	cut.Message.Content = append([]llm.Content{{
		Kind:   llm.ContentBlock,
		Block:  llm.Text("Looking").Block,
		Replay: unfinished("text", `{"text":"Looking"}`),
	}}, append(cut.Message.Content, llm.Content{
		Kind:   llm.ContentOpaque,
		Opaque: unfinished("tool_use", `{"partial_json":"{"}`),
	})...)
	client := &scriptedClient{results: []llm.Result{cut, final("done")}}
	rec := NewMemoryRecorder()
	first, err := start(t, client, nil, rec, Hooks{})
	if err != nil || first.Stop.Kind != StopLimited || first.Stop.Reason != StopReasonMaxTokens ||
		!first.ReadyToContinue {
		t.Fatalf("first: stop=%+v err=%v", first.Stop, err)
	}
	second, err := (Runner{Client: client, Recorder: rec}).Run(t.Context(), first.Turn, Continue{CommandID: "again"})
	if err != nil || second.Stop.Kind != StopCompleted {
		t.Fatalf("second: stop=%+v err=%v", second.Stop, err)
	}
	in := client.inputs[1]
	if err := in.Validate(); err != nil {
		t.Fatalf("the next request cannot be sent: %v", err)
	}
	reply := in.Messages[len(in.Messages)-2]
	if len(reply.Content) != 1 || reply.Text() != "Looking" || !hasMaxTokensReminder(in.Messages) {
		t.Fatalf("messages: %+v", in.Messages)
	}
}
