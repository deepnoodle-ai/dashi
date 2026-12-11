package speech

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/money"
)

// Usage measures one speech call in the units speech APIs bill by: text
// length, audio duration, and tokens. A nil *Usage means nothing was
// measured. A zero count means the call used none of that unit: an adapter
// that cannot measure the unit a model is billed by leaves Usage nil, or
// leaves Cost nil, so an unknown amount is never priced as free. Each
// adapter documents which units it fills.
type Usage struct {
	// TextRunes is the text sent for synthesis in Unicode code points,
	// counted by Dashi as SynthesisSummary.TextRunes counts it. Providers
	// that bill "characters" may count some text, such as emoji,
	// differently.
	TextRunes int `json:"text_runes,omitempty"`
	// ProviderAudioSeconds is the audio duration the provider reported, for
	// models priced by duration.
	ProviderAudioSeconds float64 `json:"provider_audio_seconds,omitempty"`
	// ProviderTokens is the token usage the provider reported, or nil when it
	// reported none.
	ProviderTokens *llm.Usage `json:"provider_tokens,omitempty"`
}

// maxAudioSeconds bounds a reported duration (about 115 days) so a cost
// stays well inside the nano range.
const maxAudioSeconds = 1e7

// Validate rejects counts that cannot be priced.
func (u Usage) Validate() error {
	if u.TextRunes < 0 {
		return errors.New("speech: usage text runes cannot be negative")
	}
	if math.IsNaN(u.ProviderAudioSeconds) || u.ProviderAudioSeconds < 0 ||
		u.ProviderAudioSeconds > maxAudioSeconds {
		return errors.New("speech: usage audio seconds out of range")
	}
	if u.ProviderTokens != nil {
		return u.ProviderTokens.Validate()
	}
	return nil
}

// Clone returns usage whose token usage is independently owned.
func (u *Usage) Clone() *Usage {
	if u == nil {
		return nil
	}
	cp := *u
	if u.ProviderTokens != nil {
		cp.ProviderTokens = u.ProviderTokens.Clone()
	}
	return &cp
}

// Pricing is one price sheet for speech billed by text length or audio
// duration rather than tokens. Its caller qualifies the model, endpoint, and
// options (such as a vocabulary surcharge) to which it applies. Token-billed
// speech uses llm.Pricing on Usage.ProviderTokens instead.
//
// A nil rate means unknown, never free; a zero rate means free.
type Pricing struct {
	// Currency identifies the unit of every rate and estimated amount.
	Currency string `json:"currency"`
	// UpdatedAt dates the sheet (YYYY-MM-DD) without implying that prices
	// remain current.
	UpdatedAt string `json:"updated_at"`
	// Reference names the price page or catalog version used for these rates.
	Reference string `json:"reference,omitempty"`
	// PerTextRune prices one rune of Usage.TextRunes, so "$0.08 per 1K
	// characters" is money.MustParseAmount("0.00008").
	PerTextRune *money.Amount `json:"per_text_rune,omitempty"`
	// PerAudioHour prices one hour of Usage.ProviderAudioSeconds, prorated
	// to the reported duration. Providers quote per hour or per minute,
	// which a per-hour rate holds exactly and a per-second rate often
	// cannot.
	PerAudioHour *money.Amount `json:"per_audio_hour,omitempty"`
}

// Validate rejects incomplete sheets: a currency, a date, and at least one
// nonnegative rate are required.
func (p Pricing) Validate() error {
	if strings.TrimSpace(p.Currency) == "" ||
		strings.TrimSpace(p.Currency) != p.Currency {
		return errors.New("speech: pricing requires currency")
	}
	date, err := time.Parse("2006-01-02", p.UpdatedAt)
	if err != nil || date.Format("2006-01-02") != p.UpdatedAt {
		return errors.New("speech: pricing requires an updated_at date")
	}
	if p.PerTextRune == nil && p.PerAudioHour == nil {
		return errors.New("speech: pricing requires at least one rate")
	}
	for _, rate := range []*money.Amount{p.PerTextRune, p.PerAudioHour} {
		if rate != nil && *rate < 0 {
			return errors.New("speech: pricing requires nonnegative rates")
		}
	}
	return nil
}

// Clone returns a sheet that shares no rate with p.
func (p Pricing) Clone() Pricing {
	for _, rate := range []**money.Amount{&p.PerTextRune, &p.PerAudioHour} {
		if *rate != nil {
			value := **rate
			*rate = &value
		}
	}
	return p
}

// UnmarshalJSON refuses unknown fields and invalid sheets, so a malformed
// price record cannot silently become a free one.
func (p *Pricing) UnmarshalJSON(data []byte) error {
	type alias Pricing
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var decoded alias
	if err := decoder.Decode(&decoded); err != nil {
		return fmt.Errorf("speech: decode pricing: %w", err)
	}
	value := Pricing(decoded)
	if err := value.Validate(); err != nil {
		return err
	}
	*p = value
	return nil
}

// Estimate calculates a list-price cost from a sheet already qualified for
// the call. It returns false for nil or invalid usage, for a unit the usage
// has but the sheet does not price, and for any reported tokens, which this
// sheet cannot price.
//
// Token categories do not apply, so the cost has only Total, with
// BreakdownUnavailable set. Total is the exact sum of runes times
// PerTextRune and hours times PerAudioHour, rounded half to even at the
// nano once, as Dashi rounds every final cost.
func (p Pricing) Estimate(u *Usage) (llm.Cost, bool) {
	if u == nil || p.Validate() != nil || u.Validate() != nil {
		return llm.Cost{}, false
	}
	if u.ProviderTokens != nil &&
		(u.ProviderTokens.TotalInputTokens() > 0 || u.ProviderTokens.OutputTokens > 0) {
		return llm.Cost{}, false
	}
	total := new(big.Rat)
	if u.TextRunes > 0 {
		if p.PerTextRune == nil {
			return llm.Cost{}, false
		}
		total.Add(total, new(big.Rat).Mul(
			new(big.Rat).SetInt64(int64(u.TextRunes)),
			new(big.Rat).SetInt64(p.PerTextRune.Nanos())))
	}
	if u.ProviderAudioSeconds > 0 {
		if p.PerAudioHour == nil {
			return llm.Cost{}, false
		}
		// The shortest decimal form keeps a reported "2.8" exact rather
		// than its binary approximation.
		seconds, ok := new(big.Rat).SetString(
			strconv.FormatFloat(u.ProviderAudioSeconds, 'g', -1, 64))
		if !ok {
			return llm.Cost{}, false
		}
		amount := new(big.Rat).Mul(seconds,
			new(big.Rat).SetFrac64(p.PerAudioHour.Nanos(), 3600))
		total.Add(total, amount)
	}
	nanos, ok := roundHalfEven(total)
	if !ok {
		return llm.Cost{}, false
	}
	cost := llm.Cost{
		Total:                money.AmountFromNanos(nanos),
		Currency:             p.Currency,
		Source:               llm.CostSourceListPriceEstimate,
		BreakdownUnavailable: true,
	}
	if cost.Validate() != nil {
		return llm.Cost{}, false
	}
	return cost, true
}

// roundHalfEven rounds a nonnegative nano count to an integer, ties to even.
// It returns false when the result does not fit in int64.
func roundHalfEven(r *big.Rat) (int64, bool) {
	var quotient, remainder big.Int
	denominator := r.Denom()
	quotient.DivMod(r.Num(), denominator, &remainder)
	remainder.Lsh(&remainder, 1)
	switch remainder.Cmp(denominator) {
	case 1:
		quotient.Add(&quotient, big.NewInt(1))
	case 0:
		if quotient.Bit(0) == 1 {
			quotient.Add(&quotient, big.NewInt(1))
		}
	}
	if !quotient.IsInt64() {
		return 0, false
	}
	return quotient.Int64(), true
}
