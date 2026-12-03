package llm

import (
	"encoding/json"
	"maps"
	"math/big"
	"slices"
	"time"

	"github.com/deepnoodle-ai/dashi/money"
	"github.com/deepnoodle-ai/dashi/tool"
)

// WorstCaseCost prices a prepared call before it is sent: its
// EstimatedInputTokens at the highest input-side rate, plus the full
// effective output allowance at the output rate. The input side is an
// estimate, not a bound; the rates and the output allowance are the worst
// case. So the result is what a reservation holds, not a guarantee that the
// call costs no more. It returns false when the call is unpriced or its
// output allowance is unknown. A priced provider tool operation without a
// known call count also cannot be priced before dispatch. It also returns
// false when the amount overflows the nano range, so a reservation check
// treats that call as unbounded rather than cheap.
//
// A call that may write one-hour cache entries (see writesOneHour) includes
// Rates.CacheWrite1h among the input rates; without that rate it has no
// worst case. When only PromptCache.StableTTL asks for one hour, only the
// estimated tokens of the tools and system prompt take that rate. A route
// that sends a 12-hour lifetime for either TTL, as OpenAI from GPT-5.6 does
// for the whole request, prices all input at Rates.CacheWrite12h; without
// that rate it has no worst case.
//
// The amount rounds up to the nano: Input and Output each round up, and
// Total rounds up the exact sum of both products once, so Total never exceeds
// Input+Output and rounding can never let a cap be breached.
func WorstCaseCost(request Request, pricing Pricing) (Cost, bool) {
	bound, ok := riskBound(request, pricing)
	if !ok {
		return Cost{}, false
	}
	var input, output, total exactSum
	bound.addInput(&input)
	output.add(bound.maxOutput, bound.outputRate)
	total.addSum(&input)
	total.addSum(&output)
	cost := Cost{
		Currency: pricing.Currency,
		Source:   CostSourceListPriceEstimate,
	}
	var inputOK, outputOK, totalOK bool
	cost.Input, inputOK = input.round(roundUp)
	cost.Output, outputOK = output.round(roundUp)
	cost.Total, totalOK = total.round(roundUp)
	if !inputOK || !outputOK || !totalOK {
		return Cost{}, false
	}
	return cost, cost.Validate() == nil
}

// CanBoundCost reports whether WorstCaseCost can bound, in currency, a call
// to this model that uses default settings under CapabilityAdjust (the
// default policy). It answers a readiness check from model knowledge alone,
// without preparing a request. It is true when the model has a valid price
// sheet in exactly currency and accepts an output limit, or does not say:
// preparation then sends DefaultMaxTokens, lowered to a known
// MaxOutputTokens, so the output side is finite, and the input side is
// estimated from the request.
//
// True says only that ordinary calls are bounded. A specific call can still
// have no bound:
//   - it offers a provider tool, whose call count is unknown before
//     dispatch;
//   - its prompt cache lifetime is above five minutes and a rate set it may
//     use lacks Rates.CacheWrite1h, or Rates.CacheWrite12h where the route
//     sends 12 hours;
//   - the client uses CapabilityStrict and the model does not say it
//     accepts an output limit, so preparation sends no default allowance.
//
// The amount is a worst case at list prices for an estimated input, not a
// quote: the call's spend is priced from reported usage once it finishes.
func (m ModelInfo) CanBoundCost(currency string) bool {
	if m.Pricing == nil ||
		m.Pricing.Currency != currency ||
		m.Pricing.Validate() != nil {
		return false
	}
	return m.Capabilities.acceptsDefaultMaxTokens(CapabilityAdjust)
}

// FitOutputTokens returns the largest output allowance whose WorstCaseCost
// total would fit in the given remaining amount, for the request's estimated
// input. It uses exact arithmetic, so the returned allowance fits even at
// the nano boundary.
func FitOutputTokens(
	request Request,
	pricing Pricing,
	remaining money.Amount,
) int {
	bound, ok := riskBound(request, pricing)
	if !ok || remaining < 0 {
		return 0
	}
	// A rounded-up total fits when the exact product sum is at most
	// remaining × tokensPerRate.
	var available, spent exactSum
	available.add(tokensPerRate, remaining)
	bound.addInput(&spent)
	room := new(big.Int).Sub(&available.value, &spent.value)
	if room.Sign() < 0 {
		return 0
	}
	if bound.outputRate == 0 {
		return bound.maxOutput
	}
	room.Quo(room, big.NewInt(bound.outputRate.Nanos()))
	if !room.IsInt64() || room.Int64() >= int64(bound.maxOutput) {
		return bound.maxOutput
	}
	return int(room.Int64())
}

// risk is the estimated input, the output allowance, and the highest rates
// that price a call's worst case.
type risk struct {
	input      int
	maxOutput  int
	inputRate  money.Amount
	outputRate money.Amount
	// stableInput is the part of input priced at stableRate, the higher of
	// inputRate and the one-hour write rate, when only the stable part may
	// be written for an hour.
	stableInput int
	stableRate  money.Amount
}

func riskBound(request Request, pricing Pricing) (risk, bool) {
	input := EstimatedInputTokens(request)
	maxOutput := request.Effective().MaxTokens
	if maxOutput <= 0 || pricing.Validate() != nil {
		return risk{}, false
	}
	for _, def := range request.Input().Tools {
		if def.Kind == tool.KindProviderTool {
			return risk{}, false
		}
	}
	rates := pricing.Base
	for _, tier := range pricing.Tiers {
		if input >= tier.MinInputTokens {
			rates = tier.Rates
		}
	}
	cache := request.Effective().PromptCache
	oneHour := writesOneHour(request, cache.TTL)
	// Only the stable part (tools and system prompt) may be written for an
	// hour when StableTTL alone asks for it, so only its tokens take the
	// one-hour rate.
	stableOneHour := !oneHour && writesOneHour(request, cache.StableLifetime())
	// OpenAI sends one lifetime per request, the longer of the two TTLs, so
	// a 12-hour lifetime covers every write.
	twelveHours := cacheLifetime(request, cache.StableLifetime()) == 12*time.Hour
	inputRate := max(rates.Input, rates.CacheRead, rates.CacheWrite)
	outputRate := rates.Output
	var oneHourRate money.Amount
	sets := append([]Rates{rates}, slices.Collect(maps.Values(pricing.Modality))...)
	for _, set := range sets {
		inputRate = max(inputRate, set.Input, set.CacheRead, set.CacheWrite)
		outputRate = max(outputRate, set.Output)
		if oneHour || stableOneHour {
			if set.CacheWrite1h == nil {
				return risk{}, false
			}
			oneHourRate = max(oneHourRate, *set.CacheWrite1h)
		}
		if twelveHours {
			if set.CacheWrite12h == nil {
				return risk{}, false
			}
			inputRate = max(inputRate, *set.CacheWrite12h)
		}
	}
	bound := risk{
		input:      input,
		maxOutput:  maxOutput,
		inputRate:  inputRate,
		outputRate: outputRate,
	}
	switch {
	case oneHour:
		bound.inputRate = max(inputRate, oneHourRate)
	case stableOneHour:
		bound.stableInput = min(stableTokens(request.Input()), input)
		bound.stableRate = max(inputRate, oneHourRate)
	}
	return bound, true
}

// stableTokens estimates the tokens of the stable part of input: the system
// prompt and the tool definitions as JSON, keys and all, plus an allowance
// for what the provider adds, such as a tool search tool and its tool-use
// instructions. Deferred tools count too, which can only raise the estimate.
func stableTokens(input Input) int {
	const providerAllowance = 4096 // bytes, about 1,000 tokens
	size := len(input.System)
	if len(input.Tools) > 0 {
		tools, _ := json.Marshal(input.Tools)
		size = addTokens(size, len(tools)+providerAllowance)
	}
	return estimatedTokens(size, nil)
}

// addInput adds the input side of a bound to sum: the stable part at its
// rate and the rest at the input rate.
func (r risk) addInput(sum *exactSum) {
	sum.add(r.input-r.stableInput, r.inputRate)
	sum.add(r.stableInput, r.stableRate)
}

// writesOneHour reports whether a prepared call may write one-hour cache
// entries for the lifetime ttl: ttl is above the 5-minute default and the
// model's known lifetimes do not show that the route sends another one, as
// OpenAI's 24 hours or 30 minutes. With no lifetimes known it assumes one
// hour, so a bound never falls below the charge.
func writesOneHour(request Request, ttl time.Duration) bool {
	if ttl <= 5*time.Minute {
		return false
	}
	lifetime := cacheLifetime(request, ttl)
	return lifetime == 0 || lifetime == time.Hour
}

// cacheLifetime returns the lifetime the route sends for ttl, or zero when
// ttl is zero or the model's lifetimes are unknown.
func cacheLifetime(request Request, ttl time.Duration) time.Duration {
	info := request.Snapshot().ModelInfo
	if ttl <= 0 || info == nil {
		return 0
	}
	return CacheLifetime(ttl, info.Capabilities.CacheTTLs)
}
