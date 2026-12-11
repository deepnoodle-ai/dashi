package speech

import (
	"github.com/deepnoodle-ai/dashi/money"
	"github.com/deepnoodle-ai/dashi/speech"
)

// ElevenLabs' published API list prices
// (https://elevenlabs.io/pricing/api, read 2026-12-11). The page says dollar
// prices are the same on every plan; self-serve plans deduct credits at a
// plan-specific rate, so the character-cost response header counts credits,
// not billed characters, and is not used. Synthesis is priced per character
// of input text, transcription per hour of audio.
const (
	priceDate      = "2026-12-11"
	priceReference = "https://elevenlabs.io/pricing/api"
)

// synthesisPrices are per 1K characters, priced here per rune.
var synthesisPrices = map[string]speech.Pricing{
	"eleven_v4":              textPricing("0.00008"), // $0.08 / 1K characters
	"eleven_v3":              textPricing("0.00008"),
	"eleven_multilingual_v2": textPricing("0.00008"),
	"eleven_flash_v2_5":      textPricing("0.00004"), // $0.04 / 1K characters
	"eleven_turbo_v2_5":      textPricing("0.00004"),
}

// scribeHourPrice is batch Scribe v3 and v2: $0.20 per hour of audio.
// keytermHourPrice is the keyterm prompting add-on, charged per hour of
// audio when Vocabulary is sent.
var (
	scribeHourPrice  = money.MustParseAmount("0.20")
	keytermHourPrice = money.MustParseAmount("0.05")
)

func textPricing(perRune string) speech.Pricing {
	rate := money.MustParseAmount(perRune)
	return speech.Pricing{
		Currency: "USD", UpdatedAt: priceDate, Reference: priceReference,
		PerTextRune: &rate,
	}
}

// transcriptionPricing prices one Scribe call, with the keyterm add-on when
// keyterms were sent.
func transcriptionPricing(keyterms bool) speech.Pricing {
	rate := scribeHourPrice
	if keyterms {
		rate, _ = rate.Add(keytermHourPrice)
	}
	return speech.Pricing{
		Currency: "USD", UpdatedAt: priceDate, Reference: priceReference,
		PerAudioHour: &rate,
	}
}
