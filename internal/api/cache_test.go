package api

import (
	"strings"
	"testing"

	"ace/internal/store"
)

// TestPromptCacheEngages is the only way to know caching works: a green build
// proves nothing, because the API silently ignores cache_control on a prefix
// under the model minimum. Two calls sharing a stable prefix — the first must
// WRITE the cache, the second must READ it back.
//
// Skipped without a key so `go test ./...` stays offline and free.
func TestPromptCacheEngages(t *testing.T) {
	key := anthropicKey()
	if key == "" {
		t.Skip("no ANTHROPIC_API_KEY — skipping live prompt-cache check")
	}
	// Comfortably over the 1024-token Sonnet minimum (~4 chars/token).
	stable := "Here is fixed background context about a payments platform.\n" +
		strings.Repeat("The wallet service settles cross-border transfers through partner banks "+
			"and records every leg in a ledger for reconciliation. ", 90)

	first, u1, err := claudeCall(key, "", "You are a terse assistant. Reply with one word.",
		[]cacheBlock{{Text: stable, Cache: true}, {Text: "Say: one"}}, 16)
	if err != nil {
		// A key with no credit, or a rejected key, says nothing about whether
		// prompt caching works — skip rather than report a false failure.
		m := err.Error()
		if strings.Contains(m, "credit balance") || strings.Contains(m, "authentication") {
			t.Skipf("key unusable (%s) — skipping the live prompt-cache check", store.Truncate(m, 80))
		}
		t.Fatalf("first call: %v", err)
	}
	if u1.Created == 0 && u1.Read == 0 {
		t.Fatalf("cache never engaged on the first call (prefix too short?) usage=%+v", u1)
	}

	_, u2, err := claudeCall(key, "", "You are a terse assistant. Reply with one word.",
		[]cacheBlock{{Text: stable, Cache: true}, {Text: "Say: two"}}, 16)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if u2.Read == 0 {
		t.Fatalf("second call did not read the cache: usage=%+v (first=%+v)", u2, u1)
	}
	t.Logf("reply=%q  write=%d tok  read-back=%d tok  fresh=%d tok",
		strings.TrimSpace(first), u1.Created, u2.Read, u2.Input)
}
