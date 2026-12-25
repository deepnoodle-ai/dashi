# Budgets

**Status:** Decided, [decisions 21–26 and 47](decisions.md) · **Date:** 2026-09-28
· **Brief:** [decision 7](decisions.md)

> **Superseded API:** hooks ([hooks.md](hooks.md), decision 31) replaced
> `Policy`. Its `BeforeModel`, `BeforeSend`, `AuthorizeTool` and `OnStop`
> are now the `BeforeModel`, `BeforeSend`, `BeforeTool` and `BeforeFinish`
> hook points; `ModelAuthorization` is `SendDecision`; approvals no longer
> carry a policy version; and a tool with no hook opinion runs.

Dashi becomes the place where LLM spend is measured and limited. A **turn** is
one run of an agent answering one input; it may make many model calls and tool
calls, and it can stop and resume later. The application that starts a turn
gives it a **budget**: optional caps on output tokens, total tokens, and
model-call cost. Before each model call Dashi works out the **worst case**,
the most that call could cost under its supplied prices and output allowance.
If spent model-call cost plus that bound would pass the cap, the turn stops as
`limited` (a resumable stop) and keeps the reply so far. Local tool costs
are reported separately; applications own their spending checks, ledgers, credit
reservations, price overrides, and decisions about who may spend more.

## Users and jobs

**A per-request cap from a gateway customer.** A customer sends a request with
a $0.50 cap and `max_output_tokens: 4000`. The gateway passes both to `Start`,
the command that begins a turn. The agent makes several model and tool calls.
At $0.45 spent, the next call would most likely cost $0.03 but could cost $0.12,
so the turn stops `limited` before sending it. The stop gives the cap, the
amount used, and the worst case. The gateway can promise a 50-cent cap on
model calls. To promise a 50-cent all-in bill, it must also bound and check
any paid local tools before they run.

**Caps chosen per caller, not per agent.** A support **agent** (its
saved configuration: model, instructions, limits) carries no budget. The
application's handler sets $2 on `Start` for a paid user and $0.10 for a free
user. Plan and tenant ceilings live in the application, which applies them
before calling `Start`. A turn started with no budget has no token or cost cap.

**Hold and resume after a top-up.** A tenant's credits run out mid-turn. The
application's `BeforeSend` hook, which runs just before each model call, sees
the worst case exceeds the balance and denies with the application's code,
`insufficient_credits`. The turn stops `limited`, not refused. After the user
buys credits, the application calls `Continue`, the command that resumes a
stopped turn, and `BeforeSend` checks the balance again. If instead the turn's
own cap ran out, `Continue` carries a raised budget, and the saved turn records
the raise.

**A call whose final bill never arrived.** A worker is redeployed while a
reply is streaming. Dashi may have input usage and some text, but no final
output count. The call is sent again on resume ([decision 9](decisions.md));
the lost try counts only the usage the provider reported before the cut, or
nothing, and is counted in `Spend.CallsWithoutFinalUsage`
([decision 47](decisions.md)).

## How nvoken does it today

Server behavior lives in nvoken-cloud (`nc/`); nvoken has SDK and CLI mirrors.

- **Limits.** A request sets `max_output_tokens`, `max_estimated_cost_usd`,
  and more, narrowing deployment-wide ceilings
  (`nc/internal/services/controls.go:23-181`, `turns.go:1217-1302`).
- **Worst case, reserved.** Input is one token per serialized byte plus 1,024;
  at-risk cost is the highest input-side rate times that, plus the output rate
  times maximum output (`nc/internal/domain/budget_cost.go:8-87`).
  `PrepareModelCall` locks the tenant's `credit_accounts` row and holds the
  amount in one transaction (`nc/internal/services/credit_authority.go:42-222`).
- **Call facts.** A call whose result is unknown, or a finished call without a
  cost, is charged its full hold (`nc/.../queries/credits.sql:180-197, 227-228`).
- **Checks between steps.** `checkpointBudgetExceeded` compares iterations,
  output tokens, and summed cost after each step
  (`nc/internal/adapters/divegen/generator.go:1600-1628`). The turn's cost limit
  is never compared with the at-risk amount, so one call can overshoot.
- **Typed stops and hold.** `TurnStopReason` names `max_output_tokens`,
  `max_estimated_cost`, and `insufficient_credits`
  (`nc/internal/domain/turn.go:60-98`); a held turn resumes after a raise within
  the installation maximum or when funding arrives
  (`nc/internal/services/budget_resume.go:186-251, 342-448`).
- **Fail closed.** An unpriced model fails `cost_estimate_unavailable` when a
  cost limit or credits apply (`generation.go:513-524`,
  `credit_authority.go:143-152`).

Dashi keeps this shape and fixes three things: it compares the worst case
with the turn's own cost cap, it charges only reported usage, not a full
hold, for a call whose usage never arrived, and it estimates input tokens
realistically instead of one per byte (nvoken treats every provider error as
result unknown, `generator.go:2343-2348`).

**mobius-cloud** checked metered cost before each call, accepting a one-call
overshoot and counting calls without usage as zero (removed in `41cf9a886`).
**Dive** prices usage from a global registry (`llm/cost.go:30-44`) and has no
spending limits.

## Proposal for Dashi

**Where budgets are set.** The caller sets them; the agent does not.
`Start` takes an optional `Budget` with `MaxOutputTokens` (turn total),
`MaxTotalTokens` (all input and output across calls), and `MaxCost` (model-call
charges only). The turn-started step records it. Existing agent limits
(`ModelCalls`, `Deadline`, `Resumes`) stay where they are; whether
they should also move to the caller is not decided.

**The check before each call.** `llm.WorstCaseCost(Request, Pricing)` values a
prepared request: estimated input at the highest input-side rate, plus the
effective `MaxTokens` at the output rate, in the price tier the input selects.
Input size is a realistic estimate, not a bound: about four bytes per text
token, a per-item amount for each image, document page, audio, or video
instead of its encoded bytes, and never more than the model's context
window. A preparer may supply its own count in
`RequestSnapshot.EstimatedInputTokens`. Rates and the output allowance are
still the worst case. Prices come from the ported model
catalog ([decision 4](decisions.md)), and an application supplies its own
through the client's model info. With `MaxOutputTokens` set, Dashi lowers the
request's `MaxTokens` to the remaining token allowance and records a warning.
It never lowers `MaxTokens` to fit a cost shortfall. Then, if `MaxCost` is set:

- **No price for the model:** the turn stops `limited` before its first call.
  Reason: "no price for model acme-7b; the $0.50 cost cap cannot be enforced;
  supply this model's prices to run capped turns."
- **No finite output allowance:** the turn stops `limited` before dispatch and
  asks for a finite effective `MaxTokens`. Under a cost cap the runner fills an
  unset value with at most `llm.DefaultMaxTokens`, so this arises only when that default is
  skipped: the model rejects an output limit, or strict policy lacks evidence
  of support.
- **Provider tool requests with no count bound:** the turn stops `limited`
  before dispatch. A provider tool can add billable requests to the model
  call; without a count bound its worst case is unknown.
- **Worst case does not fit:** the turn stops `limited` before the call. The
  reason says what to change: "next call could cost up to $1.02 (64,000 output
  tokens); $0.50 of the $0.50 cap remains; an output-token allowance of about
  29,000 would fit." `LimitDetail.SuggestedMaxOutputTokens` carries that number. When input
  alone consumes the remainder, no positive output allowance fits; raise the
  cap or reduce input/history instead.
- **It fits:** `BeforeSend` receives the worst case and the remaining budget in
  a `SendPlan`, and the recorded call keeps it as `ModelFact.WorstCaseCost`.

These stops depart from warn-and-adjust (decision 4) on purpose: a cap
checked before each model call must fail closed, and the reason gives the
application the fix.

**The check between steps.** Where the runner checks model calls and the deadline
(`engine.go:456-461`), it compares recorded model-call totals with each cap.
Local tools report their own costs after they finish. Those costs appear in
`Spend.ToolCost` but do not consume `MaxCost`; an application promising an
all-in ceiling must bound and check them before execution.

**How a stop is represented.** `StopLimited` gains a typed `Limit` detail:
kind, cap, used, worst case. `ModelAuthorization` gains the same detail, so a
spending deny from `BeforeSend` becomes `StopLimited` with kind `host` and the
application's code, not `StopRefused` (`engine.go:558-559`), which stays for
refusals.

**Reported spend only.** Each call counts the usage its provider reported:
the provider-reported cost, else the price sheet applied to that usage
([decision 47](decisions.md)). Dashi never fills in a token count. A call
with no reported usage (a crash, a steer, an unknown result) counts zero; a
call cut off after some usage arrived counts that usage. The consequence,
accepted: a cap limits known spend and can be passed by what interrupted
calls never reported. The pre-call check also relies on the supplied rates,
the input estimate, and the provider respecting its output allowance.
`TurnView.Spend` replaces the token-only `Usage` (`state.go:115-121`): token
totals, model and local-tool cost per currency, and counts of calls without
final usage and calls with unknown model cost. A model cost in another currency counts as
unknown.
`llm.Usage` gains provider tool request counts (such as web searches) and
`Pricing` per-request rates; `tool.Outcome` gains an optional `Cost`.

**Raising a budget and resuming.** `Continue` takes an optional `Budget` that
raises caps. Nothing bounds a raise, since there is no agent ceiling; who
may raise, and by how much, is the application's authorization. The saved turn
records every raise, with the new amounts and when it happened, so raises show
up in an audit. `canContinue` (`state.go:603-609`) lets a limited turn continue
once the reached cap has room. A host limit needs no raise.

**What the application owns.** Price overrides, ledgers, markups, balances, and
plan ceilings. The credit recipe: `BeforeSend` compares `WorstCaseCost` with
the balance, denies with a host limit when short, and returns a `Reservation`
naming the account and amount. The recorder reserves that amount in the same
transaction as the call's `model_call_started` step and rejects the write if it
cannot. On the finish step it calls `ModelCallCostOf(started, finished)`, the
same per-call entry that `TurnView.ModelCallCosts` lists, with the usage and
cost counted into `Spend` (which is their sum), a `UsageSource` (reported,
cut off, missing, or not sent), and `Exact`. An exact call's hold becomes its cost.
For the rest, such as a call whose usage never arrived or whose cost is
partial (`Cost.Partial`: provider tool requests without a price make `Total` a
lower bound), `Cost` is the known lower bound; the application charges it and
releases the rest of the hold, or keeps the hold by its own rule. Dashi records no later bill. Dashi owns
that classification, so hosts do not re-derive it from model facts. The
model call ID is the idempotency key.

```go
type Budget struct {
    MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
    MaxTotalTokens  int    `json:"max_total_tokens,omitempty"`
    MaxCost         *Money `json:"max_cost,omitempty"` // Amount, Currency
}
type BudgetRaise struct { Budget Budget; At time.Time }
type LimitDetail struct {
    Kind                LimitKind // model_calls, deadline, resumes,
                                  // output_tokens, total_tokens, cost, host
    Code                string    // application code for a host limit
    Limit, Used         int64     // counts, or Unix seconds for a deadline
    CostLimit, CostUsed, WorstCaseCost money.Amount // exact amounts
    Currency            string    // unit of the Cost fields (cap or host unit)
    SuggestedMaxOutputTokens           int       // output allowance that would fit a cost cap
    UnpricedModel       string
}
type Stop struct { Kind StopKind; Reason string; Limit *LimitDetail }
type Spend struct {
    Usage                  llm.Usage
    Cost                   map[string]money.Amount // model calls by currency
    ToolCost               map[string]money.Amount // local tools by currency
    CallsWithoutFinalUsage, CostUnknown int
}
// Start.Budget, Continue.Budget *Budget; ModelFact.WorstCaseCost, .Cost *llm.Cost;
// TurnView.Budget, .Raises []BudgetRaise, .Spend, .ModelCallCosts []ModelCallCost;
// ModelCallCostOf(started, finished *ModelFact) ModelCallCost;
// BeforeSend(ctx, SendPlan{Request, Turn, WorstCaseCost, Remaining});
// ModelAuthorization.Limit.
```

## Alternatives considered

**Budgets as pure policy hooks.** `BeforeSend` can already deny. Every
application would still write the estimator, the totals, the unseen-usage rule,
and typed reasons. That is Dive's position and the work our production hosts
each repeated.

**An agent ceiling that `Start` may only lower.** The first proposal. It
gives a reusable agent a safe default, but budgets are a property of who is
calling and what they paid for, which the application already knows. A ceiling
would also block finishing a nearly done turn, since a turn keeps its
agent for life. Rejected ([decision 25](decisions.md)).

## Staged plan

1. **Accounting.** Record each call's cost, add `TurnView.Spend` with
   estimated and unknown counts, and add `Stop.Limit` for existing limits and
   host denies. Test replay with missing usage, a best-guess cost, mixed
   currencies, and a spending deny.
2. **Token caps and resume.** `Budget` on `Start` and `Continue`, recorded
   raises, `MaxOutputTokens`, `MaxTotalTokens`, the `MaxTokens` lowering, and
   the between-step check. Test a raise after a stop and resume after a
   model-call limit.
3. **Cost caps.** `WorstCaseCost`, `SendPlan`, `ModelFact.WorstCaseCost`, the stop
   with `SuggestedMaxOutputTokens`, unpriced and unbounded-output stops, a no-feasible-output
   case, provider tool request counts, separately reported tool cost, and a recorder
   example that reserves credits.

## Open questions

- Should `ModelCalls`, `Deadline`, and `Resumes` also move from the
  agent to the caller?
- May `Continue` lower a budget, or only raise it?
- Child turns: how their spend rolls up to a parent waits until Dashi has
  child turns.
