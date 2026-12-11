package speech

import (
	"bytes"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/deepnoodle-ai/dashi/llm"
	"github.com/deepnoodle-ai/dashi/money"
	"github.com/deepnoodle-ai/dashi/speech"
)

func TestPricesCoverEveryQualifiedModel(t *testing.T) {
	for name := range synthesisModels {
		pricing, ok := synthesisPrices[name]
		if !ok {
			t.Errorf("%s has no price", name)
			continue
		}
		if err := pricing.Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, keyterms := range []bool{false, true} {
		if err := transcriptionPricing(keyterms).Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSynthesisUsageAndCost(t *testing.T) {
	for _, tc := range []struct {
		model, text string
		runes       int
		total       string
	}{
		// 39 runes at $0.08 per 1K = $0.00312.
		{"eleven_multilingual_v2", "Hello from the Dashi live speech probe.", 39, "0.00312"},
		{"eleven_v4", "Hello from the Dashi live speech probe.", 39, "0.00312"},
		// Runes, not bytes: 5 runes at $0.04 per 1K.
		{"eleven_flash_v2_5", "héllo", 5, "0.0002"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			c := testClient(t, func(*http.Request) (*http.Response, error) {
				resp := response(200, "audio/mpeg", bytes.NewReader(fixtureFrameMP3))
				// character-cost counts credits; it must not be used.
				resp.Header.Set("character-cost", "7")
				return resp, nil
			})
			request, err := c.PrepareSynthesis(t.Context(),
				speech.SynthesizeInput{Model: tc.model, Text: tc.text})
			if err != nil {
				t.Fatal(err)
			}
			result, err := c.SendSynthesis(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			if result.Usage == nil || result.Usage.TextRunes != tc.runes {
				t.Fatalf("usage = %+v", result.Usage)
			}
			want := llm.Cost{Total: money.MustParseAmount(tc.total), Currency: "USD",
				Source: llm.CostSourceListPriceEstimate, BreakdownUnavailable: true}
			if result.Cost == nil || !reflect.DeepEqual(*result.Cost, want) {
				t.Fatalf("cost = %+v, want %+v", result.Cost, want)
			}
			clone := result.Clone()
			if clone.Usage == result.Usage || clone.Cost == result.Cost {
				t.Fatal("clone shares usage or cost")
			}
		})
	}
}

func TestUnpricedSynthesisModelHasUsageButNoCost(t *testing.T) {
	saved := synthesisPrices["eleven_v3"]
	delete(synthesisPrices, "eleven_v3")
	t.Cleanup(func() { synthesisPrices["eleven_v3"] = saved })
	c := testClient(t, func(*http.Request) (*http.Response, error) {
		return response(200, "audio/mpeg", bytes.NewReader(fixtureFrameMP3)), nil
	})
	request, err := c.PrepareSynthesis(t.Context(),
		speech.SynthesizeInput{Model: "eleven_v3", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.SendSynthesis(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Usage == nil || result.Usage.TextRunes != 5 || result.Cost != nil {
		t.Fatalf("usage %+v, cost %+v", result.Usage, result.Cost)
	}
}

func TestTranscriptionUsageAndCost(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		vocabulary []string
		seconds    float64
		total      string // empty: no cost
	}{
		// 2.8 s at $0.20 / h = 0.000155555… → 0.000155556.
		{"duration", `{"text":"hi","audio_duration_secs":2.8}`, nil, 2.8, "0.000155556"},
		// With keyterms, $0.25 / h: 0.000194444….
		{"keyterms", `{"text":"hi","audio_duration_secs":2.8}`, []string{"Dashi"}, 2.8, "0.000194444"},
		{"one hour", `{"text":"hi","audio_duration_secs":3600}`, nil, 3600, "0.2"},
		{"absent", `{"text":"hi"}`, nil, 0, ""},
		{"negative", `{"text":"hi","audio_duration_secs":-1}`, nil, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(*http.Request) (*http.Response, error) {
				return response(200, "application/json", strings.NewReader(tc.body)), nil
			})
			in := audioInput(fixtureFrameMP3, "audio/mpeg")
			in.Vocabulary = tc.vocabulary
			result, err := send(t, c, in)
			if err != nil {
				t.Fatal(err)
			}
			if tc.total == "" {
				if result.Usage != nil || result.Cost != nil {
					t.Fatalf("usage %+v, cost %+v", result.Usage, result.Cost)
				}
				return
			}
			if result.Usage == nil || result.Usage.ProviderAudioSeconds != tc.seconds {
				t.Fatalf("usage = %+v", result.Usage)
			}
			if result.Cost == nil || result.Cost.Total != money.MustParseAmount(tc.total) ||
				!result.Cost.BreakdownUnavailable {
				t.Fatalf("cost = %+v", result.Cost)
			}
		})
	}
}
