// Package toolsearch holds the provider-neutral parts of Dashi's tool
// search: the short description a deferred tool is listed by, and BM25
// ranking of tool definitions for a query. It knows no dashi types.
package toolsearch

import (
	"cmp"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/deepnoodle-ai/dashi/tool"
)

// ShortDescriptionLimit is the most bytes a short description holds.
const ShortDescriptionLimit = 120

// ShortDescription returns the first sentence of description: the text up
// to the first ". ", "!", "?", or newline, cut at a word boundary to
// ShortDescriptionLimit bytes.
func ShortDescription(description string) string {
	s := strings.TrimSpace(description)
	end := len(s)
	for _, stop := range []string{". ", "!", "?", "\n"} {
		if i := strings.Index(s, stop); i >= 0 && i < end {
			end = i
			if stop != "\n" {
				end += 1
			}
		}
	}
	s = strings.TrimSpace(s[:end])
	if len(s) <= ShortDescriptionLimit {
		return s
	}
	cut := ShortDescriptionLimit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if i := strings.LastIndexFunc(s[:cut], unicode.IsSpace); i > 0 {
		cut = i
	}
	return strings.TrimSpace(s[:cut])
}

// BM25 parameters, the usual defaults.
const (
	k1 = 1.2
	b  = 0.75
)

// Rank returns the names of up to limit definitions that match query
// strongly, best first. It scores each definition with BM25 over its name
// (split on "_", "-", and case changes), its description, and its argument
// names and descriptions, ignoring common English words such as "the" and
// "to". It returns only definitions whose score is at least half the top
// score, so a query with one clear match returns one name. Ties keep the
// order of defs.
func Rank(defs []tool.Definition, query string, limit int) []string {
	terms := unique(contentWords(Words(query)))
	if len(terms) == 0 || len(defs) == 0 || limit <= 0 {
		return nil
	}
	docs := make([]map[string]int, len(defs))
	lengths := make([]int, len(defs))
	total := 0
	df := map[string]int{}
	for i, d := range defs {
		words := contentWords(definitionWords(d))
		docs[i] = map[string]int{}
		for _, w := range words {
			docs[i][w]++
		}
		for w := range docs[i] {
			df[w]++
		}
		lengths[i] = len(words)
		total += len(words)
	}
	avg := max(float64(total)/float64(len(defs)), 1)
	n := float64(len(defs))
	type scored struct {
		index int
		score float64
	}
	var hits []scored
	for i, doc := range docs {
		score := 0.0
		for _, term := range terms {
			f := float64(doc[term])
			if f == 0 {
				continue
			}
			idf := math.Log(1 + (n-float64(df[term])+0.5)/(float64(df[term])+0.5))
			score += idf * f * (k1 + 1) /
				(f + k1*(1-b+b*float64(lengths[i])/avg))
		}
		if score > 0 {
			hits = append(hits, scored{i, score})
		}
	}
	slices.SortStableFunc(hits, func(x, y scored) int { return cmp.Compare(y.score, x.score) })
	var out []string
	for _, h := range hits[:min(limit, len(hits))] {
		if h.score < hits[0].score/2 {
			break
		}
		out = append(out, defs[h.index].Name)
	}
	return out
}

// stopWords are common English words that say nothing about which tool a
// query needs. "s" and "t" come from splitting "customer's" and "don't".
var stopWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a about after all also an and any are as at be
		been before but by can could did do does for from get had has have how i if
		in into is it its me my no not of on or our please s should so some t than
		that the their them then there these they this to up us use was we were what
		when where which who will with would you your`) {
		stopWords[w] = true
	}
}

// contentWords returns words without stop words.
func contentWords(words []string) []string {
	out := words[:0:0]
	for _, w := range words {
		if !stopWords[w] {
			out = append(out, w)
		}
	}
	return out
}

// definitionWords returns the searchable words of d.
func definitionWords(d tool.Definition) []string {
	words := Words(d.Name)
	words = append(words, Words(d.Description)...)
	var schema struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if json.Unmarshal(d.Schema, &schema) == nil {
		names := make([]string, 0, len(schema.Properties))
		for name := range schema.Properties {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			words = append(words, Words(name)...)
			words = append(words, Words(schema.Properties[name].Description)...)
		}
	}
	return words
}

// Words splits text into lowercase words at anything that is not a letter
// or digit, and at case changes, so "getCustomer_orders" gives "get",
// "customer", and "orders".
func Words(text string) []string {
	var out []string
	var word []rune
	flush := func() {
		if len(word) > 0 {
			out = append(out, strings.ToLower(string(word)))
			word = word[:0]
		}
	}
	runes := []rune(text)
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && len(word) > 0 {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || unicode.IsUpper(prev) && nextLower {
				flush()
			}
		}
		word = append(word, r)
	}
	flush()
	return out
}

func unique(words []string) []string {
	var out []string
	for _, w := range words {
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}
