package embed

import "testing"

// The question that exposed the flaw: "wallet to wallet transfer" asked against a corpus
// that IS the wallet repo. Plain overlap scored almost everything 1.0, the ranking went
// flat and cross-border commits won on cosine noise alone.
func TestWalletToWalletBeatsCrossBorder(t *testing.T) {
	corpus := []string{
		"Wallet to wallet transfer between two customers of the same wallet",
		"Treasury NEW API integration in cross border transfer. (General, wallet)",
		"HBL: stop sending BeneficiaryID in transfer payload (General, wallet)",
		"Cross-border fee discount: apply to the product transfer fee (General, wallet)",
		"Enhance payout processing and validation in ExportToFileServiceImpl (General, wallet)",
	}
	w := Weights(corpus)
	q := "Tell me about wallet to wallet transfer"

	best, bestScore := -1, -1.0
	for i, d := range corpus {
		if s := LexicalW(q, d, w); s > bestScore {
			best, bestScore = i, s
		}
	}
	if best != 0 {
		t.Fatalf("ranked %q top, wanted the wallet-to-wallet doc", corpus[best])
	}

	// and the gap must be real, not a coin toss — the old scorer spread 0.989..1.067
	if gap := LexicalW(q, corpus[0], w) - LexicalW(q, corpus[1], w); gap < 0.2 {
		t.Fatalf("separation only %.3f; ranking is still effectively flat", gap)
	}
}

// "wallet" is in every document here, so it must not be allowed to decide anything.
func TestUbiquitousTokenIsWeightedOut(t *testing.T) {
	corpus := []string{"wallet alpha", "wallet beta", "wallet gamma", "wallet delta"}
	w := Weights(corpus)
	if w["wallet"] > 0.25 {
		t.Fatalf("ubiquitous token kept weight %.3f", w["wallet"])
	}
	if w["alpha"] <= w["wallet"] {
		t.Fatalf("a rare token (%.3f) must outweigh a ubiquitous one (%.3f)", w["alpha"], w["wallet"])
	}
}

// An identifier should match the prose about it.
func TestIdentifiersSplit(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"WalletToWallet", "wallet"},
		{"SEND_MONEY", "send"},
		{"handleTransactionStatus", "transaction"},
	} {
		toks := ContentTokens(c.in)
		found := false
		for _, tk := range toks {
			if tk == c.want {
				found = true
			}
		}
		if !found {
			t.Fatalf("ContentTokens(%q) = %v, missing %q", c.in, toks, c.want)
		}
	}
}

// Repetition carries meaning; the old unique-token set discarded it.
func TestPhraseOutranksLooseWords(t *testing.T) {
	corpus := []string{"wallet to wallet transfer", "wallet balance and bank transfer"}
	w := Weights(corpus)
	q := "wallet to wallet"
	if LexicalW(q, corpus[0], w) <= LexicalW(q, corpus[1], w) {
		t.Fatal("the phrase match must outrank the loose word match")
	}
}
