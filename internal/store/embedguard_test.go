package store

import (
	"path/filepath"
	"testing"

	"ace/internal/embed"
)

// countingEmbedder records how many times it was asked to embed, so the
// re-embed guard can be proven rather than assumed.
type countingEmbedder struct {
	n     int
	space string
}

func (c *countingEmbedder) Dim() int { return embed.Dim }
func (c *countingEmbedder) Embed(t string) []float32 {
	c.n++
	return embed.Local{}.Embed(t)
}
func (c *countingEmbedder) Space() string { return c.space }

func openTmp(t *testing.T, e embed.Embedder) *Embedded {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "t.db"), e)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// Ingest re-writes every doc on every poll. With a paid embedder that would
// re-bill the whole corpus each time, so unchanged text must not be re-embedded.
func TestPutDocSkipsUnchangedText(t *testing.T) {
	c := &countingEmbedder{space: "test-v1"}
	st := openTmp(t, c)

	if err := st.PutDoc("d1", "note", "r", "", "hello world", "t0"); err != nil {
		t.Fatal(err)
	}
	if c.n != 1 {
		t.Fatalf("first write should embed once, got %d", c.n)
	}
	// same text again — the poller's normal behaviour
	for i := 0; i < 5; i++ {
		st.PutDoc("d1", "note", "r", "", "hello world", "t0")
	}
	if c.n != 1 {
		t.Fatalf("unchanged text was re-embedded %d times", c.n)
	}
	// changed text must embed again
	st.PutDoc("d1", "note", "r", "", "hello different world", "t1")
	if c.n != 2 {
		t.Fatalf("changed text should re-embed; embeds=%d", c.n)
	}
}

// A vector from another embedder is not comparable even at the same dimension,
// so Search must ignore rows from a different space.
func TestSearchIsolatesVectorSpaces(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "t.db")

	a := &countingEmbedder{space: "space-A"}
	st, err := Open(path, a)
	if err != nil {
		t.Fatal(err)
	}
	st.PutDoc("d1", "note", "r", "", "wallet settlement ledger", "t0")
	if hits, _ := st.Search("wallet settlement", nil, 5); len(hits) != 1 {
		t.Fatalf("same space should find the doc, got %d hits", len(hits))
	}
	st.Close()

	// reopen with a DIFFERENT embedder: the stored vector is now meaningless
	b := &countingEmbedder{space: "space-B"}
	st2, err := Open(path, b)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	hits, _ := st2.Search("wallet settlement", nil, 5)
	if len(hits) != 0 {
		t.Fatalf("a foreign-space vector must not be searchable, got %d hits", len(hits))
	}
	// re-embedding in the new space makes it visible again
	st2.PutDoc("d1", "note", "r", "", "wallet settlement ledger", "t0")
	if hits, _ = st2.Search("wallet settlement", nil, 5); len(hits) != 1 {
		t.Fatalf("after re-embed it should be findable, got %d", len(hits))
	}
}
