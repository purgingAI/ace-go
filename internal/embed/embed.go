// Package embed turns text into fixed-dimension vectors for semantic search.
//
// The default Embedder is fully local (no network, no API key): a hashed
// token/char-n-gram bag projected into Dim dimensions and L2-normalized. It is
// deterministic and good enough for GraphRAG re-ranking over our corpus (code
// summaries, module summaries, updates, chat messages), where graph traversal
// does the heavy relevance lifting. The Embedder interface lets a real model
// (Voyage/OpenAI) be dropped in later without touching callers.
package embed

import (
	"hash/fnv"
	"math"
	"strings"
	"unicode"
)

// Dim is the embedding dimensionality. 256 is plenty for our corpus size and
// keeps the BLOBs tiny (1KB float32 each).
const Dim = 256

// Embedder maps text to a Dim-length unit vector.
type Embedder interface {
	Embed(text string) []float32
	Dim() int
}

// Local is the default offline embedder.
type Local struct{}

func (Local) Dim() int { return Dim }

// STOP are common words that carry no topical signal; dropping them keeps a
// chatty query ("can you explain me about X in detail") from being dominated by
// filler and burying the real keywords.
var STOP = map[string]bool{
	"the": true, "a": true, "an": true, "and": true, "or": true, "of": true, "to": true,
	"in": true, "on": true, "for": true, "is": true, "are": true, "was": true, "be": true,
	"can": true, "you": true, "me": true, "i": true, "my": true, "we": true, "our": true,
	"explain": true, "tell": true, "give": true, "show": true, "about": true, "detail": true,
	"details": true, "please": true, "how": true, "what": true, "who": true, "which": true,
	"with": true, "this": true, "that": true, "it": true, "as": true, "at": true, "by": true,
	"from": true, "do": true, "does": true, "did": true, "will": true, "would": true, "so": true,
}

// ContentTokens returns lowercased, stopword-free word tokens (len>=2) — the
// topical keywords of a text. Used by both the embedder and the lexical scorer.
func ContentTokens(text string) []string {
	raw := strings.FieldsFunc(splitCase(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	out := raw[:0]
	for _, t := range raw {
		if len(t) >= 2 && !STOP[t] {
			out = append(out, t)
		}
	}
	return out
}

// splitCase inserts separators at camelCase and digit boundaries, then folds case,
// so an identifier matches the prose about it: WalletToWallet -> "wallet to wallet",
// SEND_MONEY -> "send money". Without this an identifier is one unseen token and only
// the vector half of the score can contribute.
func splitCase(text string) string {
	var b strings.Builder
	rs := []rune(text)
	for i, r := range rs {
		if i > 0 && unicode.IsUpper(r) {
			prev := rs[i-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				b.WriteRune(' ')
			}
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// Weights returns an IDF weight per token over the population being ranked.
//
// This is the fix for the question that started it: "wallet to wallet transfer" in a
// corpus that IS the wallet repo. Plain overlap gave almost every document the maximum
// lexical score, the ranking went flat (top-8 spread 0.989..1.067) and the winner was
// effectively arbitrary. A token carried by nearly every candidate says nothing about
// relevance, so it is weighted to nearly nothing; a token only a few documents carry
// decides the ordering.
//
// The population is the candidate set actually being scored rather than the whole
// corpus. That needs no extra storage or schema, and it is the right denominator: these
// are the documents we are choosing between.
func Weights(docs []string) map[string]float64 {
	df := map[string]int{}
	for _, d := range docs {
		seen := map[string]bool{}
		for _, t := range ContentTokens(d) {
			if !seen[t] {
				seen[t] = true
				df[t]++
			}
		}
		for _, bg := range bigrams(ContentTokens(d)) {
			if !seen[bg] {
				seen[bg] = true
				df[bg]++
			}
		}
	}
	n := float64(len(docs))
	w := make(map[string]float64, len(df))
	for t, c := range df {
		// standard smoothed IDF; floored so a ubiquitous term contributes ~0 rather
		// than going negative and actively penalising a document for containing it.
		v := math.Log((n + 1) / (float64(c) + 0.5))
		if v < 0 {
			v = 0
		}
		w[t] = v
	}
	return w
}

// bigrams returns adjacent token pairs, which is what makes "wallet to wallet"
// distinguishable from "wallet". Stopwords are already gone, so the pair here is
// literally "wallet wallet" — a phrase no cross-border commit carries.
func bigrams(toks []string) []string {
	if len(toks) < 2 {
		return nil
	}
	out := make([]string, 0, len(toks)-1)
	for i := 0; i+1 < len(toks); i++ {
		out = append(out, toks[i]+"\x00"+toks[i+1])
	}
	return out
}

// Embed hashes stopword-free word tokens (+ 3-char shingles for typo/identifier
// robustness) into the vector space with sublinear term weighting, then
// L2-normalizes. Two texts sharing topical vocabulary land close in cosine.
func (Local) Embed(text string) []float32 {
	v := make([]float32, Dim)

	add := func(tok string, w float32) {
		if tok == "" {
			return
		}
		h := fnv.New32a()
		h.Write([]byte(tok))
		idx := h.Sum32() % Dim
		sign := float32(1)
		if h.Sum32()&1 == 1 {
			sign = -1
		}
		v[idx] += sign * w
	}

	tokens := ContentTokens(text)
	seen := map[string]int{}
	for _, t := range tokens {
		seen[t]++
	}
	for t, c := range seen {
		add(t, float32(1+math.Log(float64(c)))) // sublinear tf
	}

	// char 3-shingles capture typos / identifiers / camelCase (low weight)
	clean := strings.Join(tokens, " ")
	for i := 0; i+3 <= len(clean); i++ {
		add(clean[i:i+3], 0.25)
	}

	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	if norm > 0 {
		inv := float32(1 / math.Sqrt(norm))
		for i := range v {
			v[i] *= inv
		}
	}
	return v
}

// Lexical is the fraction of the query's content keywords that appear in the
// doc text (0..1) — a cheap exact-keyword signal that complements the fuzzy
// vector, so "incentive engine" strongly prefers docs literally about it.
func Lexical(query, doc string) float64 { return LexicalW(query, doc, nil) }

// LexicalW scores query/document overlap with per-token weights. With nil weights it
// is the old uniform behaviour. Query term REPETITION is preserved: the repeat in
// "wallet to wallet" is the whole meaning of the phrase and the previous unique-token
// set threw it away.
func LexicalW(query, doc string, w map[string]float64) float64 {
	qt := ContentTokens(query)
	if len(qt) == 0 {
		return 0
	}
	terms := append(append([]string{}, qt...), bigrams(qt)...)

	have := map[string]bool{}
	dt := ContentTokens(doc)
	for _, t := range dt {
		have[t] = true
	}
	for _, bg := range bigrams(dt) {
		have[bg] = true
	}

	weight := func(t string) float64 {
		if w == nil {
			return 1
		}
		v, ok := w[t]
		if !ok || v <= 0 {
			return 0.01 // unseen or ubiquitous: present, but it must not decide anything
		}
		return v
	}

	var got, want float64
	seen := map[string]bool{}
	for _, t := range terms {
		if seen[t] {
			continue
		}
		seen[t] = true
		x := weight(t)
		if strings.Contains(t, "\x00") {
			x *= 1.5 // a matched phrase is worth more than the words apart
		}
		want += x
		if have[t] {
			got += x
		}
	}
	if want == 0 {
		return 0
	}
	return got / want
}

func Hybrid(qv []float32, qText string, dv []float32, dText string) float64 {
	return HybridW(qv, qText, dv, dText, nil)
}

// HybridW is Hybrid with IDF weights over the candidate population. Callers that can
// see the whole candidate set should build them with Weights() and use this.
func HybridW(qv []float32, qText string, dv []float32, dText string, w map[string]float64) float64 {
	return Cosine(qv, dv) + 0.6*LexicalW(qText, dText, w)
}

// Cosine similarity of two equal-length vectors (already unit vectors → dot).
func Cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot
}
